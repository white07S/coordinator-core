package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/splits"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// The runner's API: one call, POST /runner/v1/sync. The runner reports what it did with the
// actions it took (done) and what it sees of the sessions it runs (sessions); the coordinator
// records both and answers with the actions to take now, and the sessions to stop that it no
// longer knows (orphans). Only the leader answers.

// SyncRequest is the runner's report.
type SyncRequest struct {
	Sessions []SessionReport `json:"sessions"`
	Done     []DoneReport    `json:"done"`
	// WorkerToken is the runner's last look at the workers' GitHub token, sent now and then (the
	// coordinator keeps the last one and warns ahead of the expiry); absent: no news.
	WorkerToken *WorkerTokenReport `json:"worker_token,omitempty"`
	// Reproduced are the outcomes of reproducers the runner ran.
	Reproduced []ReproResult `json:"reproduced,omitempty"`
	// Proposals are the split drafts the runner made; Drafts says it can make them (it has a
	// proposer and is not busy with one).
	Proposals []splits.Report `json:"proposals,omitempty"`
	Drafts    bool            `json:"drafts,omitempty"`
}

// Reproduction is a reviewer's reproducer to run on a pull request's head, in a fresh
// read-only worktree, with no shell: Args as reviews.ReproducerArgs split them.
type Reproduction struct {
	ID   string   `json:"id"`
	Repo string   `json:"repo"`
	Pull int      `json:"pull"`
	Head string   `json:"head"`
	Args []string `json:"args"`
}

// ReproResult is how a reproduction went: its exit code and the end of its output, or Error when
// it could not run at all (then the finding goes to the arbiter).
type ReproResult struct {
	ID     string `json:"id"`
	Exit   int    `json:"exit"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// WorkerTokenReport says when the workers' GitHub token expires; Expires nil: it does not.
type WorkerTokenReport struct {
	Expires *time.Time `json:"expires"`
}

// SessionReport is one session as the runner sees it. Alive false is the positive end signal:
// the session's process (Claude's tmux pane) or thread (Codex) is gone; Reason says why when it
// is known (Claude's SessionEnd hook).
type SessionReport struct {
	SessionID string `json:"session_id"`
	Alive     bool   `json:"alive"`
	Activity  string `json:"activity,omitempty"` // busy, idle or waiting (turn ended, background work left)
	Reason    string `json:"reason,omitempty"`
	Dialog    string `json:"dialog,omitempty"` // a Claude Code dialog its pane is held at
	// DialogUnknown: the pane could not be read this round; the dialog last seen stands.
	DialogUnknown bool `json:"dialog_unknown,omitempty"`
}

// DialogPrefix starts the error of a start that met a Claude Code dialog: the session
// keeps the dialog's title, and the owner is told.
const DialogPrefix = "Claude Code is waiting at a dialog: "

// DoneReport is the outcome of an action. Retry asks for it again later (a branch not yet on
// GitHub); otherwise a failure is final.
type DoneReport struct {
	ID     int64             `json:"id"`
	OK     bool              `json:"ok"`
	Retry  bool              `json:"retry,omitempty"`
	Error  string            `json:"error,omitempty"`
	Result map[string]string `json:"result,omitempty"` // tmux, thread_id, transcript, pid
}

// Action is one thing for the runner to do.
type Action struct {
	ID        int64   `json:"id"`
	Kind      string  `json:"kind"` // start, end, cleanup
	SessionID string  `json:"session_id"`
	Payload   Payload `json:"payload"`
}

// SyncResponse is the coordinator's answer.
type SyncResponse struct {
	Actions       []Action       `json:"actions"`
	Orphans       []string       `json:"orphans,omitempty"`       // sessions to stop: no row, or already ended
	Reproductions []Reproduction `json:"reproductions,omitempty"` // reproducers to run
	// Proposals are split drafts to make: a text-only model call by the runner, as the drafter's own Unix user.
	Proposals []splits.Job `json:"proposals,omitempty"`
}

// API serves the runner.
type API struct {
	Store       *store.Store
	Claims      *claims.Service
	Lease       *leader.Lease
	RunnerAgent string // the only agent whose token may call it
	// Enabled is the configuration's dispatcher.enabled: with it and the owner's switch on,
	// starts are handed out; otherwise they wait (a start queued before a pause is never run
	// after it: its claim's lease runs out and the start is cancelled).
	Enabled     bool
	AgentOf     func(ctx context.Context, token string) (string, error)
	MaxAttempts int // a start or cleanup tried this often fails for good (default 10)
	Log         *slog.Logger
}

// retake: an action taken but not reported for this long is handed out again (the runner may
// have died with it); the runner's actions are idempotent.
const retake = 5 * time.Minute

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "no bearer token", http.StatusUnauthorized)
		return
	}
	agent, err := a.AgentOf(r.Context(), token)
	if err != nil || agent != a.RunnerAgent || a.RunnerAgent == "" {
		http.Error(w, "not the runner", http.StatusForbidden)
		return
	}
	if a.Lease.Fence() == 0 {
		http.Error(w, "not the leader", http.StatusServiceUnavailable)
		return
	}
	var req SyncRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	resp, err := a.Sync(r.Context(), req)
	if errors.Is(err, leader.ErrNotLeader) {
		http.Error(w, "not the leader", http.StatusServiceUnavailable)
		return
	}
	if err != nil {
		a.log().Error("runner sync failed", "err", err)
		http.Error(w, "the coordinator could not record the report", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// Sync records the report and hands out the actions due, in one transaction guarded by the
// leader lease: a report is recorded wholly or not at all, and the runner sends it again.
func (a *API) Sync(ctx context.Context, req SyncRequest) (SyncResponse, error) {
	var resp SyncResponse
	err := a.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		resp = SyncResponse{}
		if err := a.Lease.Guard(ctx, tx); err != nil {
			return err
		}
		for _, d := range req.Done {
			if err := a.done(ctx, tx, d); err != nil {
				return fmt.Errorf("action %d: %w", d.ID, err)
			}
		}
		for _, r := range req.Reproduced {
			if err := reviews.Reproduced(ctx, tx, r.ID, r.Exit, r.Output, r.Error); err != nil {
				return fmt.Errorf("reproduction %s: %w", r.ID, err)
			}
		}
		for _, s := range req.Sessions {
			orphan, err := a.seen(ctx, tx, s)
			if err != nil {
				return fmt.Errorf("session %s: %w", s.SessionID, err)
			}
			if orphan {
				resp.Orphans = append(resp.Orphans, s.SessionID)
			}
		}
		// Each draft in a savepoint of its own: one the database refuses is dropped (logged), never
		// failing the sync that reports the sessions (the runner would send it again for ever).
		for _, p := range req.Proposals {
			sp, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			if err := splits.Record(ctx, sp, a.Claims.BoardKey(), p, a.Claims.IsPublic); err != nil {
				_ = sp.Rollback(ctx)
				a.log().Error("runner: a split draft could not be recorded; dropped", "repo", p.Repo, "issue", p.Issue, "err", err)
				continue
			}
			if err := sp.Commit(ctx); err != nil {
				return err
			}
		}
		var expires *time.Time
		if req.WorkerToken != nil {
			expires = req.WorkerToken.Expires
		}
		if _, err := tx.Exec(ctx, `insert into runner_syncs (runner, at, worker_token_expires) values ($1, now(), $2)
			on conflict (runner) do update set at = now(),
			  worker_token_expires = case when $3 then excluded.worker_token_expires else runner_syncs.worker_token_expires end`,
			a.RunnerAgent, expires, req.WorkerToken != nil); err != nil {
			return err
		}
		// A start whose session no longer waits for it, or whose claim has closed meanwhile (it
		// expired while the runner was away, the owner took the issue back), is never handed out:
		// it would start work on an issue that is no longer this session's. A review session's
		// start waits while its review is still this session's to do.
		if _, err := tx.Exec(ctx, `
			with stale as (
				update dispatches d set state = 'failed', done_at = now(), error = 'cancelled: the session or its claim ended',
				       payload = payload #- '{review,token}'
				 where d.kind = 'start' and d.state in ('pending', 'taken')
				   and not exists (select 1 from sessions s join claims c on c.session_id = s.id and c.closed_at is null
				                    where s.id = d.session_id and s.state = 'starting')
				   and not exists (select 1 from sessions s join reviews r on r.id = s.review_id and r.session_id = s.id
				                    and r.state = 'running' where s.id = d.session_id and s.state = 'starting')
				returning d.session_id)
			update sessions set state = case when state = 'starting' then 'failed' else state end,
			       ended_at = coalesce(ended_at, now()), end_reason = coalesce(end_reason, 'its start was cancelled'),
			       gone_at = coalesce(gone_at, now())
			 where id in (select session_id from stale)`); err != nil {
			return err
		}
		// Pinned: a hold or pause thrown meanwhile waits for this sync, so what its command then
		// shows includes every start handed out here.
		if err := switches.Pin(ctx, tx); err != nil {
			return err
		}
		var on, held bool
		if err := tx.QueryRow(ctx, `select coalesce((select is_on from switches where name = $1), false),
			coalesce((select is_on from switches where name = $2), false)`,
			switches.Dispatcher, switches.DeployHold).Scan(&on, &held); err != nil {
			return err
		}
		on = on && !held
		// A start is handed out while the dispatcher is enabled and its switch on; a review
		// session's, enabled whatever the switch (reviews run with work held). The deploy hold
		// keeps both back, a start queued before it too.
		rows, err := tx.Query(ctx, `
			update dispatches set state = 'taken', taken_at = now(), attempts = attempts + 1
			 where id in (select d.id from dispatches d
			               where ((d.state = 'pending' and d.next_at <= now())
			                  or (d.state = 'taken' and d.taken_at < now() - make_interval(secs => $1)))
			                 and (d.kind <> 'start' or $2
			                      or ($3 and exists (select 1 from sessions s where s.id = d.session_id and s.review_id is not null)))
			               order by d.id for update of d skip locked)
			returning id, kind, session_id::text, payload`, retake.Seconds(), a.Enabled && on, a.Enabled && !held)
		if err != nil {
			return err
		}
		resp.Actions, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Action, error) {
			var x Action
			return x, r.Scan(&x.ID, &x.Kind, &x.SessionID, &x.Payload)
		})
		if err != nil || !a.Enabled {
			return err
		}
		// A split draft is a model run on Claude (text only): only while the dispatcher is on and
		// not held, for a runner that can make one, when one is due, while Claude's budget takes routine work
		// (asked only then: its lock is not taken on every sync).
		if req.Drafts && on {
			due, err := splits.Due(ctx, tx)
			if err != nil {
				return err
			}
			if due && a.Claims.Budget != nil {
				dec, err := a.Claims.Budget.Decide(ctx, tx, "claude")
				if err != nil {
					return err
				}
				due = dec.Routine
			}
			if due {
				if resp.Proposals, err = splits.Take(ctx, tx, a.Claims.BoardKey()); err != nil {
					return err
				}
			}
		}
		// Reproducers to run (they settle a review's disputes, so the switch off too): handed out
		// again after an hour without an outcome.
		repros, err := tx.Query(ctx, `update reproductions set state = 'taken', taken_at = now()
			 where state = 'pending' or (state = 'taken' and taken_at < now() - interval '1 hour')
			returning id::text, repo, pull, head_sha, command`)
		if err != nil {
			return err
		}
		type taken struct {
			Reproduction
			command string
		}
		list, err := pgx.CollectRows(repros, func(r pgx.CollectableRow) (taken, error) {
			var x taken
			return x, r.Scan(&x.ID, &x.Repo, &x.Pull, &x.Head, &x.command)
		})
		if err != nil {
			return err
		}
		for _, t := range list {
			x := t.Reproduction
			args, aerr := reviews.ReproducerArgs(t.command)
			if aerr != nil { // not runnable after all: the arbiter decides
				if err := reviews.Reproduced(ctx, tx, x.ID, 0, "", aerr.Error()); err != nil {
					return err
				}
				continue
			}
			x.Args = args
			resp.Reproductions = append(resp.Reproductions, x)
		}
		return nil
	})
	return resp, err
}

// done records an action's outcome.
func (a *API) done(ctx context.Context, tx pgx.Tx, d DoneReport) error {
	var kind, sid string
	var attempts int
	var payload Payload
	err := tx.QueryRow(ctx, `select kind, session_id::text, attempts, payload from dispatches where id = $1 and state = 'taken' for update`, d.ID).
		Scan(&kind, &sid, &attempts, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // already recorded (a report sent twice)
	}
	if err != nil {
		return err
	}
	max := a.MaxAttempts
	if max <= 0 {
		max = 10
	}
	switch {
	case d.OK:
		// A review start's token is the runner's now: it is not kept here.
		if _, err := tx.Exec(ctx, `update dispatches set state = 'done', done_at = now(), error = null,
			payload = payload #- '{review,token}' where id = $1`, d.ID); err != nil {
			return err
		}
		if kind == "start" {
			_, err := tx.Exec(ctx, `update sessions set state = 'running', last_seen_at = now(),
				tmux_name = coalesce(nullif($2, ''), tmux_name), thread_id = coalesce(nullif($3, ''), thread_id),
				transcript_path = coalesce(nullif($4, ''), transcript_path)
				 where id = $1::uuid and state = 'starting'`, sid, d.Result["tmux"], d.Result["thread_id"], d.Result["transcript"])
			if err != nil {
				return err
			}
			if payload.AmendmentCount > 0 {
				return reviews.RecordAmendmentDelivery(ctx, tx, payload.Repo, payload.FixPull, sid, payload.AmendmentCount, "prompt")
			}
		}
		return nil
	case d.Retry && attempts < max:
		backoff := time.Duration(min(attempts, 10)) * time.Minute
		_, err := tx.Exec(ctx, `update dispatches set state = 'pending', taken_at = null, error = $2,
			next_at = now() + make_interval(secs => $3) where id = $1`, d.ID, clip(d.Error), backoff.Seconds())
		return err
	}
	if _, err := tx.Exec(ctx, `update dispatches set state = 'failed', done_at = now(), error = $2,
		payload = payload #- '{review,token}' where id = $1`, d.ID, clip(d.Error)); err != nil {
		return err
	}
	a.log().Warn("runner: action failed", "kind", kind, "session", sid, "err", d.Error)
	if kind != "start" {
		return nil
	}
	// A session that could not start: its claim goes back (no work was done), then the session
	// fails, gone (nothing runs). The claim first: the lock order is claim, then session.
	var claim, repo string
	err = tx.QueryRow(ctx, `select id::text, repo from claims where session_id = $1::uuid and closed_at is null and state = 'working'`, sid).Scan(&claim, &repo)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if claim != "" {
		detail := " (" + clip(d.Error) + ")"
		if a.Claims.IsPublic(repo) {
			detail = "" // the runner's error names its machine; it stays in the coordinator's log
		}
		if err := a.Claims.CloseForEvent(ctx, tx, claim, "released",
			"The coordinator could not start a worker session for this issue"+detail+". The issue is back in Todo.", false); err != nil {
			return err
		}
	}
	var dialog *string
	if t, ok := strings.CutPrefix(d.Error, DialogPrefix); ok {
		dialog = &t
	}
	_, err = tx.Exec(ctx, `update sessions set state = 'failed', ended_at = coalesce(ended_at, now()),
		end_reason = coalesce(end_reason, $2), gone_at = coalesce(gone_at, now()), dialog = coalesce($3, dialog)
		 where id = $1::uuid`, sid, clip("could not start: "+d.Error), dialog)
	return err
}

// seen records what the runner sees of a session: alive, its activity, and its claim's lease
// renewed (a live session keeps its work through an outage, DESIGN §6); or gone (the positive
// end signal), and the session is ended and marked gone. A session with no row, or one ended
// (a sweep, the ceiling, a release) whose process still runs, is an orphan for the runner to
// stop. Locks the claim, then the session (heartbeat's order).
func (a *API) seen(ctx context.Context, tx pgx.Tx, s SessionReport) (bool, error) {
	var state string
	var gone bool
	err := tx.QueryRow(ctx, `select state, gone_at is not null from sessions where id::text = $1 and started_by = 'dispatcher'`,
		s.SessionID).Scan(&state, &gone)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.Alive, nil
	}
	if err != nil {
		return false, err
	}
	ended := state == "ended" || state == "failed" || state == "dead"
	if !s.Alive {
		if gone {
			return false, nil
		}
		reason := s.Reason
		if reason == "" {
			reason = "its process is gone"
		}
		_, err := tx.Exec(ctx, `update sessions set state = case when state in ('starting', 'running') then 'ended' else state end,
			ended_at = coalesce(ended_at, now()), end_reason = coalesce(end_reason, $2), activity = null, gone_at = now()
			 where id = $1::uuid`, s.SessionID, clip(reason))
		return false, err
	}
	if ended {
		return true, nil
	}
	activity := s.Activity
	if activity != "busy" && activity != "idle" && activity != "waiting" {
		activity = ""
	}
	if _, err := tx.Exec(ctx, `update claims set lease_until = greatest(lease_until, now() + make_interval(secs => $2))
		 where session_id = $1::uuid and closed_at is null and state = 'working'`, s.SessionID, a.Claims.LeaseDuration().Seconds()); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, `update sessions set last_seen_at = now(),
		activity_at = case when coalesce(activity, '') is distinct from $2 then now() else activity_at end,
		activity = nullif($2, ''), dialog = case when $4 then dialog else nullif($3, '') end
		 where id = $1::uuid`, s.SessionID, activity, clip(s.Dialog), s.DialogUnknown)
	return false, err
}

func clip(s string) string {
	if len(s) > 500 {
		return strings.ToValidUTF8(s[:500], "") // never half a character: Postgres refuses it
	}
	return s
}

func (a *API) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}
