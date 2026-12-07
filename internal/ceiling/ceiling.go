// Package ceiling keeps one runaway session from eating the routine share
// (DESIGN §8): a claim's sessions have a token ceiling by the issue's size. At the ceiling the
// session is told to wrap up (a comment on the issue, and `wrap_up` in its heartbeat); after a
// grace, or well past the ceiling, the claim is stopped: released with a comment, its session
// ended (the dispatcher stops the process; a session started by hand stops when its
// heartbeat is refused).
//
// The counts are made outside the coordinator, as the owner (a timer of the deployment),
// from the sessions' own transcripts, and published as numbers only in sessions/*.json of the
// usage folder. Source is the boundary; Dir the one implementation.
package ceiling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// Session is one tool session's token counts (its whole life) and what it spent in each worktree.
type Session struct {
	Provider, SessionID, Cwd             string
	Input, Output, CacheWrite, CacheRead int64
	Worktrees                            map[string]Counts // by <repo name>-<issue>
	UpdatedAt                            time.Time
}

// Counts is what a session spent in one worktree, and when it first did.
type Counts struct {
	Input, Output, CacheWrite, CacheRead int64
	FirstAt                              time.Time
}

// Tokens weighs the counts as Session.Tokens does.
func (c Counts) Tokens() int64 { return c.Input + c.Output + c.CacheWrite + c.CacheRead/10 }

// Key names the session across rounds.
func (s Session) Key() string { return s.Provider + "-" + s.SessionID }

// Tokens is what counts toward the ceiling: everything the session sent and received, with
// cache reads at a tenth (they are a tenth of the price, and a long session re-reads its whole
// context on every turn).
func (s Session) Tokens() int64 { return s.Input + s.Output + s.CacheWrite + s.CacheRead/10 }

// Source gives the sessions' latest counts.
type Source interface {
	Sessions(ctx context.Context) ([]Session, error)
}

// Dir reads <Path>/sessions/<tool>-<session id>.json.
type Dir struct {
	Path string
	Log  *slog.Logger
}

// Sessions reads every file; a bad one is logged and skipped.
func (d Dir) Sessions(context.Context) ([]Session, error) {
	if _, err := os.Stat(d.Path); err != nil {
		return nil, fmt.Errorf("ceiling: %w", err)
	}
	paths, err := filepath.Glob(filepath.Join(d.Path, "sessions", "*.json"))
	if err != nil {
		return nil, err
	}
	var out []Session
	for _, p := range paths {
		s, err := read(p)
		if err != nil {
			d.log().Warn("ceiling: session file ignored", "file", filepath.Base(p), "err", err)
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

func read(path string) (Session, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Session{}, err
	}
	var f struct {
		SchemaVersion int              `json:"schema_version"`
		Tool          string           `json:"tool"`
		SessionID     string           `json:"session_id"`
		Cwd           string           `json:"cwd"`
		UpdatedAt     int64            `json:"updated_at"`
		T             map[string]int64 `json:"tokens"`
		Worktrees     map[string]struct {
			Input      int64  `json:"input"`
			Output     int64  `json:"output"`
			CacheWrite int64  `json:"cache_write"`
			CacheRead  int64  `json:"cache_read"`
			FirstAt    *int64 `json:"first_at"`
		} `json:"worktrees"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return Session{}, err
	}
	if f.SchemaVersion != 1 || (f.Tool != "claude" && f.Tool != "codex") || f.SessionID == "" || f.Cwd == "" || f.UpdatedAt <= 0 {
		return Session{}, errors.New("not a version 1 session file")
	}
	for _, v := range f.T {
		if v < 0 {
			return Session{}, errors.New("a negative count")
		}
	}
	s := Session{Provider: f.Tool, SessionID: f.SessionID, Cwd: filepath.Clean(f.Cwd),
		Input: f.T["input"], Output: f.T["output"], CacheWrite: f.T["cache_write"], CacheRead: f.T["cache_read"],
		Worktrees: map[string]Counts{}, UpdatedAt: time.Unix(f.UpdatedAt, 0)}
	for tree, c := range f.Worktrees {
		if c.Input < 0 || c.Output < 0 || c.CacheWrite < 0 || c.CacheRead < 0 {
			return Session{}, errors.New("a negative count")
		}
		x := Counts{Input: c.Input, Output: c.Output, CacheWrite: c.CacheWrite, CacheRead: c.CacheRead}
		if c.FirstAt != nil {
			x.FirstAt = time.Unix(*c.FirstAt, 0)
		}
		s.Worktrees[tree] = x
	}
	return s, nil
}

func (d Dir) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

// Limits are the ceilings, in Tokens, by the issue's Size (S, M, L), and how a session is stopped.
type Limits struct {
	BySize  map[string]int64
	Default int64         // an issue without a size
	Grace   time.Duration // from the wrap-up to the stop
	Hard    float64       // stop at once at this multiple of the ceiling (e.g. 1.5)
}

// Sizes are the issue form's sizes (intake).
var Sizes = []string{"S", "M", "L"}

// Check says what is wrong with the limits.
func (l Limits) Check() error {
	var errs []error
	for size, v := range l.BySize {
		if !slices.Contains(Sizes, size) {
			errs = append(errs, fmt.Errorf("size %q is not one of S, M, L", size))
		}
		if v <= 0 {
			errs = append(errs, fmt.Errorf("size %s: the ceiling must be positive", size))
		}
	}
	if l.Default <= 0 || l.Grace <= 0 || l.Hard < 1 {
		errs = append(errs, errors.New("default and grace are required, and hard at least 1"))
	}
	return errors.Join(errs...)
}

// Watch is a leader part: each round it counts every working claim's tokens, tells a session at
// its ceiling to wrap up, and stops one past its grace or its hard limit (DESIGN §8).
type Watch struct {
	Store    *store.Store
	Claims   *claims.Service
	Lease    *leader.Lease // every deciding transaction is guarded: an old leader decides nothing
	GitHub   PullFinder    // asked before a stop: a PR the mirror does not show yet saves the claim
	Source   Source
	Limits   Limits
	Interval time.Duration
	Log      *slog.Logger
}

// PullFinder finds the open pull requests from a branch (github.Client).
type PullFinder interface {
	OpenPullsFromBranch(ctx context.Context, repo github.Repo, branch string) ([]github.Pull, error)
}

// Run counts every Interval (default one minute) until ctx ends.
func (w *Watch) Run(ctx context.Context) error {
	if w.Store == nil || w.Claims == nil || w.Lease == nil || w.GitHub == nil || w.Source == nil {
		return errors.New("ceiling: store, claims, lease, GitHub and source are required")
	}
	interval := w.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := w.Round(ctx); err != nil && ctx.Err() == nil {
			w.log().Warn("ceiling: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// claim is a working claim as a round sees it.
type claim struct {
	id, repo, provider, size, session, branch string
	issue                                     int
	opened                                    time.Time
	fix                                       bool  // in review with a fix under way
	fixFrom                                   int64 // the claim's tokens when the fix began
}

// Round counts and acts once. Each claim is decided in its own transaction, guarded by the
// leader lease, locking its session and then the claim (the order end_session uses). A claim is
// charged only what its sessions used since it first saw them (claim_session_tokens), so work a
// session did before, or for an earlier claim of the issue, does not count. Deadlines are kept
// from the stored state even when no readings come.
func (w *Watch) Round(ctx context.Context) error {
	sessions, err := w.Source.Sessions(ctx)
	if err != nil {
		w.log().Warn("ceiling: no session counts read; deadlines are still kept", "err", err)
	}
	var open []claim
	if err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.id::text, c.repo, c.issue, a.provider, coalesce(b.fields->'Size'->>'Name', ''),
			       coalesce(c.session_id::text, ''), coalesce(c.branch, ''), c.opened_at,
			       c.state = 'review', coalesce(c.fix_tokens_from, 0)
			  from claims c
			  join agents a on a.name = c.agent
			  left join board_items b on b.board = $1 and b.repo = c.repo and b.number = c.issue
			 where c.closed_at is null and `+atWork, w.Claims.BoardKey())
		if err != nil {
			return err
		}
		open, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (claim, error) {
			var c claim
			return c, r.Scan(&c.id, &c.repo, &c.issue, &c.provider, &c.size, &c.session, &c.branch, &c.opened, &c.fix, &c.fixFrom)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, c := range open {
		if err := w.decide(ctx, c, sessions); err != nil && !errors.Is(err, claims.ErrReleased) {
			errs = append(errs, fmt.Errorf("%s#%d: %w", c.repo, c.issue, err))
		}
	}
	return errors.Join(append(errs, w.reviews(ctx, sessions))...)
}

// reviews stops a review session at the ceiling of size S, whatever the issue's size: a
// review reads and judges, it does not build. Its review fails (the owner hears; a new push
// queues another), and the dispatcher ends the session. Its worktree is its own, so what it
// spent is what was spent there.
func (w *Watch) reviews(ctx context.Context, sessions []Session) error {
	type running struct{ id, provider, worktree, kind, finding string }
	var list []running
	if err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select r.id::text, s.provider, coalesce(s.worktree, ''), r.kind, coalesce(r.finding_id::text, '')
			  from reviews r join sessions s on s.id = r.session_id where r.state = 'running'`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (running, error) {
			var x running
			return x, r.Scan(&x.id, &x.provider, &x.worktree, &x.kind, &x.finding)
		})
		return err
	}); err != nil {
		return err
	}
	limit := w.limit("S")
	var errs []error
	for _, r := range list {
		var tokens int64
		for _, s := range sessions {
			if x, ok := s.Worktrees[r.worktree]; ok && r.worktree != "" && s.Provider == r.provider {
				tokens += x.Tokens()
			}
		}
		if tokens < limit {
			continue
		}
		w.log().Warn("ceiling: review stopped", "review", r.id, "tokens", tokens, "limit", limit)
		errs = append(errs, w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := w.Lease.Guard(ctx, tx); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `update reviews set state = 'failed', token_hash = null,
				failed_reason = 'it reached the token ceiling of size S (' || $2 || ')'
				 where id = $1::uuid and state = 'running'`, r.id, millions(limit))
			if err == nil && tag.RowsAffected() > 0 && r.kind == "verify" {
				return reviews.VerificationFailed(ctx, tx, r.id)
			}
			if err != nil || tag.RowsAffected() == 0 || r.kind != "arbiter" {
				return err
			}
			return reviews.ArbiterFailed(ctx, tx, r.finding) // its finding goes to the owner
		}))
	}
	return errors.Join(errs...)
}

// spent is what one session of the claim's provider spent in its worktree.
type spent struct {
	key    string
	counts Counts
}

// ofClaim is what the sessions of the claim's provider spent in its worktree.
func ofClaim(c claim, sessions []Session) []spent {
	tree := fmt.Sprintf("%s-%d", c.repo[strings.LastIndex(c.repo, "/")+1:], c.issue)
	var out []spent
	for _, s := range sessions {
		if x, ok := s.Worktrees[tree]; ok && s.Provider == c.provider {
			out = append(out, spent{s.Key(), x})
		}
	}
	return out
}

func (w *Watch) limit(size string) int64 {
	if l, ok := w.Limits.BySize[size]; ok {
		return l
	}
	return w.Limits.Default
}

// lock takes the claim's session and then the claim, after the lease guard; ok is false when
// the claim is no longer working.
func (w *Watch) lock(ctx context.Context, tx pgx.Tx, c claim) (wrapUp *time.Time, now time.Time, ok bool, err error) {
	if err := w.Lease.Guard(ctx, tx); err != nil {
		return nil, now, false, err
	}
	if c.session != "" {
		if _, err := tx.Exec(ctx, `select 1 from sessions where id = $1::uuid for update`, c.session); err != nil {
			return nil, now, false, err
		}
	}
	err = tx.QueryRow(ctx, `select wrap_up_at, now() from claims c
		 where id = $1::uuid and closed_at is null and `+atWork+` for update`, c.id).Scan(&wrapUp, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, now, false, nil
	}
	return wrapUp, now, err == nil, err
}

// atWork: a claim with a session at work on it: working, or in review with a fix under way.
const atWork = `((c.state = 'working' and c.paused_at is null) or (c.state = 'review' and c.fix_base_sha is not null))`

// due says whether the claim is to be stopped: past the hard limit, or past the grace after its
// wrap-up.
func (w *Watch) due(tokens, limit int64, wrapUp *time.Time, now time.Time) bool {
	return float64(tokens) >= w.Limits.Hard*float64(limit) || (wrapUp != nil && now.Sub(*wrapUp) >= w.Limits.Grace)
}

// decide counts one claim and wraps it up or stops it.
func (w *Watch) decide(ctx context.Context, c claim, sessions []Session) error {
	limit := w.limit(c.size)
	var stop bool
	var tokens int64
	err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		stop = false
		wrapUp, now, ok, err := w.lock(ctx, tx, c)
		if err != nil || !ok {
			return err
		}
		for _, s := range ofClaim(c, sessions) {
			// First sight: the baseline is what the session had spent in the worktree before the
			// claim: nothing when it began there after the claim opened (however late the
			// coordinator first sees it), else its count now. Counts only grow: a lower one
			// (a file read half-written) changes nothing.
			baseline := s.counts.Tokens()
			// The meter's times are whole seconds: compare at that precision.
			if !s.counts.FirstAt.IsZero() && !s.counts.FirstAt.Before(c.opened.Truncate(time.Second)) {
				baseline = 0
			}
			if _, err := tx.Exec(ctx, `
				insert into claim_session_tokens (claim_id, session, baseline, latest) values ($1::uuid, $2, $3, $4)
				on conflict (claim_id, session) do update set latest = greatest(claim_session_tokens.latest, excluded.latest)`,
				c.id, s.key, baseline, s.counts.Tokens()); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `select coalesce(sum(latest - baseline), 0) from claim_session_tokens where claim_id = $1::uuid`,
			c.id).Scan(&tokens); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update claims set tokens = $2, tokens_at = now() where id = $1::uuid`, c.id, tokens); err != nil {
			return err
		}
		if c.fix {
			return w.fixCeiling(ctx, tx, c, tokens-c.fixFrom, limit)
		}
		switch {
		case w.due(tokens, limit, wrapUp, now):
			stop = true // after the pull request check, outside this transaction
		case wrapUp == nil && tokens >= limit:
			if _, err := tx.Exec(ctx, `update claims set wrap_up_at = now() where id = $1::uuid`, c.id); err != nil {
				return err
			}
			w.log().Info("ceiling: wrap up", "repo", c.repo, "issue", c.issue, "tokens", tokens, "limit", limit)
			return outbox.Enqueue(ctx, tx, outbox.Write{Repo: c.repo, Issue: c.issue, Key: "claim:" + c.id + ":wrap-up",
				Payload: outbox.Comment{Body: w.wrapUpComment(c, tokens, limit)}})
		}
		return nil
	})
	if err != nil || !stop {
		return err
	}
	// A pull request already open (the mirror may not show it yet) moves the claim to review:
	// the session did what it was told. Asked outside any transaction; any doubt keeps the claim
	// for the next round.
	if c.branch != "" {
		pulls, err := w.GitHub.OpenPullsFromBranch(ctx, github.Repo(c.repo), c.branch)
		if err != nil {
			return fmt.Errorf("checking for its pull request: %w", err)
		}
		// Only a pull request that closes the issue moves the claim to review (the PR flow); one
		// that does not would keep the claim working, and so unstoppable, for ever.
		for _, p := range pulls {
			if slices.Contains(prflow.ClosingIssues(c.repo, p.Body), c.issue) {
				w.log().Info("ceiling: past its ceiling, but its pull request is open: left to the PR flow",
					"repo", c.repo, "issue", c.issue, "pull", p.Number)
				return nil
			}
		}
	}
	return w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		wrapUp, now, ok, err := w.lock(ctx, tx, c) // again: it may have moved meanwhile
		if err != nil || !ok || !w.due(tokens, limit, wrapUp, now) {
			return err
		}
		branch := ""
		if c.branch != "" {
			branch = " on the branch `" + c.branch + "`"
		}
		comment := w.stoppedComment(c, tokens, limit, branch)
		w.log().Warn("ceiling: claim stopped", "repo", c.repo, "issue", c.issue, "tokens", tokens, "limit", limit)
		return w.Claims.CloseForEvent(ctx, tx, c.id, "token ceiling", comment, true)
	})
}

// millions writes a count as "12.4M".
func millions(n int64) string { return strconv.FormatFloat(float64(n)/1e6, 'f', -1, 64) + "M" }

// minutes writes a duration as "20 minutes".
func minutes(d time.Duration) string {
	return fmt.Sprintf("%d minutes", int(d.Round(time.Minute).Minutes()))
}

func sizeName(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func (w *Watch) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// The ceiling's comments: with the numbers (usage, the configured limit, the grace) outside a
// public repository, where they are the deployment's.

// wrapUpComment says the ceiling was reached and the session is told to wrap up.
func (w *Watch) wrapUpComment(c claim, tokens, limit int64) string {
	if w.Claims.IsPublic(c.repo) {
		return "Token ceiling reached. The working session is told to wrap up: push what it has and open the pull " +
			"request, or release the issue. Without a pull request it is stopped soon."
	}
	return fmt.Sprintf("Token ceiling reached: this claim's sessions used %s of the %s "+
		"weighted tokens for size %s (cache reads count a tenth). The working session is told to wrap up: push "+
		"what it has and open the pull request, or release the issue. Without a pull request it is stopped in %s.",
		millions(tokens), millions(limit), sizeName(c.size), minutes(w.Limits.Grace))
}

// stoppedComment says a claim was stopped at the ceiling without a pull request; branch is
// " on the branch `x`" or empty.
func (w *Watch) stoppedComment(c claim, tokens, limit int64, branch string) string {
	if w.Claims.IsPublic(c.repo) {
		return "Stopped at the token ceiling, without a pull request. The issue is back in Todo; what was pushed stays" + branch + "."
	}
	return fmt.Sprintf("Stopped at the token ceiling: this claim's sessions used %s of the %s weighted tokens for "+
		"size %s, without a pull request. The issue is back in Todo; what was pushed stays%s.",
		millions(tokens), millions(limit), sizeName(c.size), branch)
}

// fixCeilingComment says a fix round stopped at the ceiling.
func (w *Watch) fixCeilingComment(c claim, used, limit int64) string {
	usage := fmt.Sprintf(": it used %s of the %s weighted tokens for size %s", millions(used), millions(limit), sizeName(c.size))
	if w.Claims.IsPublic(c.repo) {
		usage = ""
	}
	return "The fix round for the requested changes stopped at the token ceiling" + usage + ". What it pushed stays on " +
		"the branch; `changes-requested` stays, and the coordinator does not start it again."
}

// fixCeiling: a fix round has the size's ceiling of its own, counted from the claim's
// tokens when it began. At it, the fix session is ended (the runner stops it as an orphan) and
// the claim stays in review with `changes-requested`, for the owner: there is no pull request
// to wait for, and no heartbeat to tell it to wrap up.
func (w *Watch) fixCeiling(ctx context.Context, tx pgx.Tx, c claim, used, limit int64) error {
	if used < limit || c.session == "" {
		return nil
	}
	tag, err := tx.Exec(ctx, `update sessions set state = 'ended', ended_at = now(), end_reason = 'token ceiling (a fix round)'
		 where id = $1::uuid and state in ('starting', 'running')`, c.session)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	w.log().Warn("ceiling: fix round stopped", "repo", c.repo, "issue", c.issue, "tokens", used, "limit", limit)
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: c.repo, Issue: c.issue, Key: "claim:" + c.id + ":fix-ceiling:" + c.session,
		Payload: outbox.Comment{Body: w.fixCeilingComment(c, used, limit)}})
}
