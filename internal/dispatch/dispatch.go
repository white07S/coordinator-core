// Package dispatch starts and ends worker sessions (DESIGN §9): the coordinator's
// half. It decides; the runner (internal/runner), which runs as the owner on the machine where the
// logins, the tmux sessions and the Codex daemon are, does. The two meet at the runner's API
// (api.go): the coordinator queues actions in `dispatches`, the runner takes them, reports what
// it did and what still runs.
package dispatch

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/models"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/switches"
)

// Worker is one provider's worker agent: the agent its sessions claim as (their MCP token is
// the runner's to hand them). How many run at once is the dispatcher's Places.
type Worker struct {
	Agent string
}

// Payload is what the runner needs to start a session (kind start), or to find it (end,
// cleanup).
type Payload struct {
	Provider string `json:"provider"`
	Agent    string `json:"agent"`
	Repo     string `json:"repo"`
	Issue    int    `json:"issue"`
	Title    string `json:"title,omitempty"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"` // <repo name>-<issue>, under the runner's worktrees folder
	Remote   string `json:"remote"`   // the remote-control name: <repo>#<issue>
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	ClaimID  string `json:"claim_id,omitempty"`
	Fence    int64  `json:"fence,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
	// Public: the repository is public; its commits are by this identity, with no tool's
	// attribution.
	Public *Identity `json:"public,omitempty"`
	// Review: a review session in a detached worktree of the pull request's head, with
	// no claim and no branch.
	Review *ReviewSpec `json:"review,omitempty"`
	// AmendmentCount is the number included in this start's prompt, recorded only on success.
	AmendmentCount int `json:"amendment_count,omitempty"`
	FixPull        int `json:"fix_pull,omitempty"`
}

// Identity is a git author.
type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// publicIdentity is the identity a session in repo commits as, nil outside a public repository.
func (d *Dispatcher) publicIdentity(repo string) *Identity {
	if d.PublicIdentity == nil || !d.Claims.IsPublic(repo) {
		return nil
	}
	return d.PublicIdentity
}

// rules are the rules named in a worker's prompt for repo.
func (d *Dispatcher) rules(repo string) Rules {
	r := Rules{Work: d.WorkRules}
	if d.publicIdentity(repo) != nil {
		r.Public = d.PublicRules
	}
	return r
}

// GitHubReads is what the dispatcher reads from GitHub (github.Client): the open pull requests
// from a branch, a branch's head, a pull request's review, and when a label last changed; for the
// review stage a pull request, a commit's checks and an issue's comments.
type GitHubReads interface {
	GetPull(ctx context.Context, repo github.Repo, number int) (github.Pull, error)
	Compare(ctx context.Context, repo github.Repo, base, head string) (github.Comparison, error)
	CompareFiles(ctx context.Context, repo github.Repo, base, head string) ([]string, error)
	PullFiles(ctx context.Context, repo github.Repo, pr int) ([]string, error)
	CheckState(ctx context.Context, repo github.Repo, sha string) (github.Checks, error)
	CheckRuns(ctx context.Context, repo github.Repo, sha string) ([]github.CheckRun, error)
	CheckFailures(ctx context.Context, repo github.Repo, sha string) ([]github.CheckFailure, error)
	CheckSuiteStatus(ctx context.Context, repo github.Repo, id int64) (string, error)
	ListIssueComments(ctx context.Context, repo github.Repo, number int, since time.Time) ([]github.Comment, error)
	OpenPullsFromBranch(ctx context.Context, repo github.Repo, branch string) ([]github.Pull, error)
	BranchHead(ctx context.Context, repo github.Repo, branch string) (github.BranchTip, error)
	PullFeedback(ctx context.Context, repo github.Repo, pr int) ([]github.Feedback, error)
	LastLabelChange(ctx context.Context, repo github.Repo, number int, label string) (time.Time, error)
	PullMergeState(ctx context.Context, repo github.Repo, pr int) (github.MergeState, github.Pull, error)
}

// Dispatcher is the leader part that decides. It always runs: disabled (Enabled false) it starts
// nothing new, with the owner's switch off no new worker session (reviews still start), and under
// the deploy hold no new session at all; in each case it still ends, cleans up after and gives back the sessions already running.
type Dispatcher struct {
	Enabled bool
	Runner  string // the runner's agent (its last sync tells whether it is up)
	Store   *store.Store
	Claims  *claims.Service
	Lease   *leader.Lease
	GitHub  GitHubReads
	Models  models.Policy
	// ReviewModels: what reviews and arbitrations run on, whatever the issue; empty: Models.
	ReviewModels models.Policy
	// WorkRules and ReviewRules: the rules named in the prompts besides AGENTS.md (config Rules);
	// PublicRules too, in a public repository's sessions.
	WorkRules   string
	ReviewRules []string
	PublicRules string
	// PublicIdentity is who commits in a public repository (Claims.IsPublic says which are).
	PublicIdentity *Identity
	Workers        map[string]Worker // by provider
	Places         Places            // how many sessions run at once, per repository and on the machine
	MergeBase      map[string]bool   // update clean reviewed heads, by lower-case repository name
	// IdleNotice: a working session idle this long without a pull request is a notice to the
	// owner (it may be waiting for an answer). EndAfter: a session whose pull request is open,
	// idle this long, is ended.
	IdleNotice, EndAfter time.Duration
	Interval             time.Duration
	Incidents            *notify.Incidents // nil: no notices
	OwnerTokenExpires    time.Time         // the owner's token that manages the repositories (zero: unknown)
	Route                string
	Log                  *slog.Logger
	// The review stage: WorkerLogin is the machine user (only its pull requests are
	// reviewed; empty: none); ReviewURL is the review endpoint reviewer sessions reach.
	WorkerLogin, ReviewURL string

	// Admission state belongs to the single Round goroutine. Each attempt is restricted
	// to one repository; an unsuccessful repository lends its share for this round.
	placeSkipped map[string]bool
	placeWaiting map[string]time.Time
	placeCredit  map[string]float64
	placeShare   map[string]float64

	reviewChecked map[string]time.Time     // claim -> when its pull request was last asked (one goroutine)
	stalled       map[string]stalledChecks // claim -> its head's checks that only look pending (same goroutine)
}

// Run decides every Interval (default 30 s) until ctx ends.
func (d *Dispatcher) Run(ctx context.Context) error {
	if d.Store == nil || d.Claims == nil || d.Lease == nil || d.GitHub == nil {
		return errors.New("dispatch: store, claims, lease and GitHub are required")
	}
	interval := d.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := d.Round(ctx); err != nil && ctx.Err() == nil {
			d.log().Warn("dispatch: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Round does one pass: give back the work of sessions that ended without a pull request; end
// sessions whose work is done or gone; clean up after them; start sessions where there is work,
// budget and room; tell the owner about sessions idle too long, providers paused, the runner down.
// Reviews start whenever the dispatcher is enabled, the run-time switch off too: a review only
// reads, and a repository held from new work still has its pull requests reviewed. The deploy
// hold stops them as well.
func (d *Dispatcher) Round(ctx context.Context) error {
	errs := []error{d.releaseEnded(ctx), d.fixesPushed(ctx), d.handoffsPushed(ctx), d.releaseAnswered(ctx), d.checkConflicts(ctx), d.checkChecks(ctx), d.checkGates(ctx), d.renewPaused(ctx), d.reviewsEnded(ctx),
		d.queueEnds(ctx), d.queueReviewEnds(ctx), d.queueCleanups(ctx), d.queueReviewCleanups(ctx)}
	var paused []string
	starting, reviewing, err := d.starting(ctx)
	errs = append(errs, err)
	if d.Enabled {
		errs = append(errs, d.settleDisputes(ctx), d.queueReviews(ctx))
	}
	if starting { // off, a start a crash left out is not queued either: its claim's lease runs out
		errs = append(errs, d.repairStarts(ctx))
	}
	if reviewing {
		paused, err = d.startAll(ctx, starting)
		errs = append(errs, err)
	}
	return errors.Join(append(errs, d.notices(ctx, starting, paused))...)
}

// starting says which new sessions may start. reviews: the configuration allows it (Enabled) and
// there is no deploy hold. work (worker sessions): reviews, and the owner's run-time switch is on
// (`coordinator go-live on` throws it, `coordinator dispatcher off` at once undoes it). Neither on
// an error.
func (d *Dispatcher) starting(ctx context.Context) (work, reviews bool, err error) {
	if !d.Enabled {
		return false, false, nil
	}
	hold, err := switches.Get(ctx, d.Store, switches.DeployHold)
	if err != nil || hold.On {
		return false, false, err
	}
	st, err := switches.Get(ctx, d.Store, switches.Dispatcher)
	if err != nil {
		return false, false, err
	}
	return st.On, true, nil
}

// pauseFor is how long a provider gets no new session after one failed to start, or died within
// quickDeath of starting without being asked to end: a broken tool, token or login would otherwise claim, fail and give back
// one issue after another.
const pauseFor, quickDeath = 30 * time.Minute, 2 * time.Minute

// guarded runs fn in a transaction guarded by the leader lease.
func (d *Dispatcher) guarded(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := d.Lease.Guard(ctx, tx); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

type ended struct {
	session, claim, repo, branch string
	issue                        int
	reason                       string
}

// releaseEnded gives back the issue of a dispatcher session that ended while its claim was
// still working: unless a pull request that closes the issue is open (GitHub is asked; the PR
// flow then moves the claim to review), the claim is released with a comment.
func (d *Dispatcher) releaseEnded(ctx context.Context) error {
	var list []ended
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select s.id::text, c.id::text, c.repo, coalesce(c.branch, ''), c.issue, coalesce(s.end_reason, '')
			  from sessions s join claims c on c.session_id = s.id
			 where s.started_by = 'dispatcher' and s.gone_at is not null
			   and c.closed_at is null and c.state = 'working' and c.paused_at is null`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ended, error) {
			var e ended
			return e, r.Scan(&e.session, &e.claim, &e.repo, &e.branch, &e.issue, &e.reason)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, e := range list {
		if open, err := d.closingPull(ctx, e.repo, e.branch, e.issue); err != nil || open {
			errs = append(errs, err)
			continue
		}
		err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			comment := "The worker session ended without a pull request"
			if e.reason != "" && !d.Claims.IsPublic(e.repo) {
				comment += " (" + e.reason + ")"
			}
			comment += ". The issue is back in Todo"
			if e.branch != "" {
				comment += "; what was pushed stays on the branch `" + e.branch + "`"
			}
			return d.Claims.CloseForEvent(ctx, tx, e.claim, "released", comment+".", false)
		})
		if err != nil && !errors.Is(err, claims.ErrReleased) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// closingPull says whether an open pull request from the branch closes the issue.
func (d *Dispatcher) closingPull(ctx context.Context, repo, branch string, issue int) (bool, error) {
	if branch == "" {
		return false, nil
	}
	pulls, err := d.GitHub.OpenPullsFromBranch(ctx, github.Repo(repo), branch)
	if err != nil {
		return false, fmt.Errorf("dispatch: %s#%d: checking for its pull request: %w", repo, issue, err)
	}
	for _, p := range pulls {
		if slices.Contains(prflow.ClosingIssues(repo, p.Body), issue) {
			return true, nil
		}
	}
	return false, nil
}

// queueEnds asks the runner to end each dispatcher session still running (not confirmed gone,
// whatever its state: a sweep may have ended it) whose work is done or gone: its claim closed
// (merged, released, expired, taken back, stopped at the ceiling), or its pull request open and
// the session idle for EndAfter.
func (d *Dispatcher) queueEnds(ctx context.Context) error {
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			insert into dispatches (session_id, kind, payload)
			select s.id, 'end', jsonb_build_object('provider', s.provider, 'agent', s.agent,
			       'remote', coalesce(s.remote_name, ''), 'worktree', coalesce(s.worktree, ''))
			  from sessions s
			 where s.started_by = 'dispatcher' and s.gone_at is null and s.review_id is null
			   and exists (select 1 from dispatches x where x.session_id = s.id and x.kind = 'start' and x.state = 'done')
			   and (not exists (select 1 from claims c where c.session_id = s.id and c.closed_at is null)
			        or exists (select 1 from claims c where c.session_id = s.id and c.closed_at is null and c.state = 'review'
			                     and s.activity = 'idle' and s.activity_at < now() - make_interval(secs => $1)))
			on conflict (session_id, kind) do nothing`, d.endAfter().Seconds())
		return err
	})
}

// endAfter is EndAfter, or its default.
func (d *Dispatcher) endAfter() time.Duration { return or(d.EndAfter, 5*time.Minute) }

// queueCleanups asks the runner to remove the worktree of a dispatcher session confirmed gone
// whose claim is closed. A claim in review keeps it (changes may be requested); the runner
// removes it only while it is on the claim's branch (a later claim of the issue reuses the path).
func (d *Dispatcher) queueCleanups(ctx context.Context) error {
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			insert into dispatches (session_id, kind, payload)
			select s.id, 'cleanup', jsonb_build_object('provider', s.provider, 'repo', c.repo, 'issue', c.issue,
			       'worktree', s.worktree, 'branch', coalesce(c.branch, ''))
			  from sessions s join claims c on c.session_id = s.id
			 where s.started_by = 'dispatcher' and s.gone_at is not null
			   and coalesce(s.worktree, '') <> '' and c.closed_at is not null
			   and not exists (select 1 from claims o where o.repo = c.repo and o.issue = c.issue and o.closed_at is null
			                     and o.session_id <> s.id and o.branch = c.branch)
			on conflict (session_id, kind) do nothing`)
		return err
	})
}

// repairStarts queues the start a crash left out: a dispatcher session holding a claim with no
// start queued (the claim was committed, the queueing was not).
func (d *Dispatcher) repairStarts(ctx context.Context) error {
	type left struct {
		id, repo string
		pull     *int // a claim in review: the session fixes its pull request
	}
	var todo []left
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select s.id::text, c.repo, case when c.state = 'review' then c.pull_number end
			  from sessions s join claims c on c.session_id = s.id and c.closed_at is null
			 where s.started_by = 'dispatcher' and s.state = 'starting'
			   and not exists (select 1 from dispatches x where x.session_id = s.id and x.kind = 'start')`)
		if err != nil {
			return err
		}
		todo, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (left, error) {
			var l left
			return l, r.Scan(&l.id, &l.repo, &l.pull)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, l := range todo {
		var review []github.Feedback
		if l.pull != nil {
			var err error
			if review, err = d.GitHub.PullFeedback(ctx, github.Repo(l.repo), *l.pull); err != nil {
				errs = append(errs, err)
				continue
			}
			review = d.ownersOnly(review)
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error { return d.queueStart(ctx, tx, l.id, review) }))
	}
	// A crash between committing a session and claiming for it leaves a row with no claim that
	// would hold a place for ever: removed after a few minutes (a claim takes milliseconds).
	errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `delete from requests r using sessions s where r.session_id = s.id
			and s.started_by = 'dispatcher' and s.state = 'starting' and s.created_at < now() - interval '3 minutes'
			and s.review_id is null and not exists (select 1 from claims c where c.session_id = s.id)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `delete from sessions s where s.started_by = 'dispatcher' and s.state = 'starting'
			and s.review_id is null
			and s.created_at < now() - interval '3 minutes' and not exists (select 1 from claims c where c.session_id = s.id)
			and not exists (select 1 from dispatches x where x.session_id = s.id)`)
		return err
	}))
	return errors.Join(errs...)
}

// startAll admits one session at a time in repository share order (work: worker
// sessions too, else only reviews). Failed providers are held back for this round.
func (d *Dispatcher) startAll(ctx context.Context, work bool) (paused []string, err error) {
	providers := make([]string, 0, len(d.Workers))
	for p := range d.Workers {
		providers = append(providers, p)
	}
	slices.Sort(providers)
	var errs []error
	for _, p := range providers {
		w := d.Workers[p]
		var failing bool
		if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
			failing, err = pausedAfterFailure(ctx, tx, w.Agent)
			return err
		}); err != nil {
			errs = append(errs, err)
			paused = append(paused, p)
			continue
		}
		if failing {
			paused = append(paused, p)
			continue
		}
	}
	// Prepare urgent work once per provider, even when the machine is full: a pause
	// can free the place it needs. Admission below still follows repository shares.
	urgent := map[string]bool{}
	for _, p := range providers {
		if slices.Contains(paused, p) || !work {
			continue
		}
		w := d.Workers[p]
		var waiting bool
		err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) (err error) {
			waiting, err = d.Claims.UrgentWaiting(ctx, tx, w.Agent)
			return err
		})
		if err == nil && waiting {
			waiting, err = d.pauseForUrgent(ctx, p, w)
		}
		if err != nil {
			errs = append(errs, err)
			paused = append(paused, p)
			continue
		}
		urgent[p] = waiting
	}
	d.placeSkipped = map[string]bool{}
	defer func() { d.placeSkipped = nil }()
	if d.placeWaiting == nil {
		d.placeWaiting = map[string]time.Time{}
	}
	if d.placeCredit == nil {
		d.placeCredit = map[string]float64{}
	}
	for {
		var repos []string
		err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) (err error) {
			repos, err = d.room(ctx, tx, "", "", false)
			return err
		})
		if err != nil || len(repos) == 0 {
			errs = append(errs, err)
			break
		}
		repo := repos[0]
		started := false
		for _, p := range providers {
			if slices.Contains(paused, p) {
				continue
			}
			started, err = d.startInRepository(ctx, p, d.Workers[p], repo, work, urgent[p])
			if err != nil {
				errs = append(errs, err)
			}
			if started {
				break
			}
		}
		if started {
			d.placeWaiting[repo] = time.Now()
			// Carry unserved fractions forward so whole-place rounding does not
			// repeatedly favor the same repository.
			for repo, share := range d.placeShare {
				d.placeCredit[repo] += share
			}
			if len(d.placeShare) > 0 {
				d.placeCredit[repo]--
			}
		} else {
			d.placeSkipped[repo] = true
			delete(d.placeWaiting, repo)
			delete(d.placeCredit, repo)
		}
	}
	return paused, errors.Join(errs...)
}

// pausedAfterFailure says whether the agent gets no new session for now: one failed to start, or
// died at once, within pauseFor.
func pausedAfterFailure(ctx context.Context, tx pgx.Tx, agent string) (paused bool, err error) {
	err = tx.QueryRow(ctx, `select exists (select 1 from sessions s join dispatches x on x.session_id = s.id and x.kind = 'start'
		 where s.agent = $1 and s.started_by = 'dispatcher'
		   and ((x.state = 'failed' and x.error not like 'cancelled%' and x.done_at > now() - make_interval(secs => $2))
		     or (x.state = 'done' and s.gone_at is not null and s.gone_at < x.done_at + make_interval(secs => $3)
		         and s.gone_at > now() - make_interval(secs => $2)
		         and not exists (select 1 from dispatches e where e.session_id = s.id and e.kind = 'end'))))`,
		agent, pauseFor.Seconds(), quickDeath.Seconds()).Scan(&paused)
	return paused, err
}

// startInRepository tries the existing work priorities for one admission. All paths
// are restricted to repo, the one the place policy selected.
func (d *Dispatcher) startInRepository(ctx context.Context, provider string, w Worker, repo string, work, urgent bool) (bool, error) {
	var attempts []func(context.Context, string, Worker, string) (bool, error)
	if !urgent {
		if work {
			attempts = append(attempts, d.resumePaused, d.resumeOne)
		}
		attempts = append(attempts, d.startReview)
	}
	if work {
		attempts = append(attempts, d.startOne)
	}
	var errs []error
	for _, attempt := range attempts {
		started, err := attempt(ctx, provider, w, repo)
		errs = append(errs, err)
		if started {
			return true, errors.Join(errs...)
		}
	}
	return false, errors.Join(errs...)
}

// startOne starts one session of the provider if it has room and claim_next gives it work:
// the session row first (intent before effect, DESIGN §6), then the claim, then the start for
// the runner. The claim goes through claim_next, so the budget, the logins, the write scope and
// the assignment rules decide as for any agent.
func (d *Dispatcher) startOne(ctx context.Context, provider string, w Worker, repo string) (bool, error) {
	var sid string
	var within *claims.Within
	err := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// The repositories with a place for it, counted before its own row exists.
		var err error
		if within, err = d.within(ctx, tx, provider, repo); err != nil || len(within.Repos) == 0 {
			return err
		}
		return tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state, last_seen_at)
			select name, provider, 'dispatcher', 'starting', now() from agents where name = $1 and provider = $2
			returning id::text`, w.Agent, provider).Scan(&sid)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("no agent %q of provider %s", w.Agent, provider)
	}
	if err != nil || sid == "" {
		return false, err
	}
	req := uuid()
	next, err := d.Claims.ClaimNextWithin(ctx, w.Agent, sid, req, within)
	if err != nil || next.Claim == nil {
		// Nothing to do (or a failure): the session never ran. Its row goes, with the record of
		// this call's request (never retried); a row left `starting` would hold a place.
		if derr := d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `delete from requests where request_id::text = $1`, req); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `delete from sessions s where id = $1::uuid and state = 'starting'
				and not exists (select 1 from claims c where c.session_id = s.id)`, sid)
			return err
		}); derr != nil {
			d.log().Warn("dispatch: an unused session row stays", "session", sid, "err", derr)
		}
		if err == nil {
			d.log().Debug("dispatch: nothing to start", "provider", provider, "why", next.Reason)
		}
		return false, err
	}
	return true, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error { return d.queueStart(ctx, tx, sid, nil) })
}

// queueStart chooses the model and queues the start for the session's open claim: to work on
// the issue, or, for a claim in review, to fix its pull request after the review.
func (d *Dispatcher) queueStart(ctx context.Context, tx pgx.Tx, sid string, review []github.Feedback) error {
	var p Payload
	var body, size, state, reason string
	var pull *int
	var paused bool
	var failures []github.CheckFailure
	err := tx.QueryRow(ctx, `
		select s.provider, s.agent, c.id::text, c.fence, c.repo, c.issue, coalesce(c.branch, ''), coalesce(i.title, ''), coalesce(i.body, ''),
		       coalesce(b.fields->'Size'->>'Name', ''), c.state, c.pull_number, c.paused_at is not null, coalesce(c.fix_reason, ''),
		       coalesce(c.checks_failures, '[]'::jsonb)
		  from sessions s join claims c on c.session_id = s.id and c.closed_at is null
		  left join issues i on i.repo = c.repo and i.number = c.issue
		  left join board_items b on b.board = $2 and b.repo = c.repo and b.number = c.issue
		 where s.id = $1::uuid`, sid, d.Claims.BoardKey()).
		Scan(&p.Provider, &p.Agent, &p.ClaimID, &p.Fence, &p.Repo, &p.Issue, &p.Branch, &p.Title, &body, &size, &state, &pull, &paused, &reason, &failures)
	if err != nil {
		return err
	}
	choice := d.Models.Choose(p.Provider, models.Field(body, "Type"), size, models.Field(body, "Model"))
	if err := models.Record(ctx, tx, sid, choice); err != nil {
		return err
	}
	p.Model, p.Effort = choice.Model, choice.Effort
	p.Public = d.publicIdentity(p.Repo)
	p.Worktree = fmt.Sprintf("%s-%d", p.Repo[strings.LastIndex(p.Repo, "/")+1:], p.Issue)
	p.Remote = fmt.Sprintf("%s#%d", p.Repo[strings.LastIndex(p.Repo, "/")+1:], p.Issue)
	var amendments []reviews.Amendment
	if state == "review" && pull != nil {
		if amendments, err = reviews.Amendments(ctx, tx, p.Repo, *pull); err != nil {
			return err
		}
		p.FixPull, p.AmendmentCount = *pull, len(amendments)
	}
	spec := amendmentSection(amendments)
	switch {
	case state == "review" && pull != nil && (reason == "conflict" || reason == "merge"):
		p.Prompt = mergeBasePrompt(p, d.rules(p.Repo), *pull, reason == "conflict") + spec
	case state == "review" && pull != nil && reason == "checks":
		p.Prompt = ChecksPrompt(p, d.rules(p.Repo), *pull, failures) + spec
	case state == "review" && pull != nil:
		p.Prompt = FixPrompt(p, d.rules(p.Repo), *pull, review, spec)
	case paused:
		p.Prompt = ResumePrompt(p, d.rules(p.Repo), sid)
	default:
		p.Prompt = Prompt(p, d.rules(p.Repo), sid)
	}
	if _, err := tx.Exec(ctx, `update sessions set repo = $2, issue = $3, worktree = $4, remote_name = $5 where id = $1::uuid`,
		sid, p.Repo, p.Issue, p.Worktree, p.Remote); err != nil {
		return err
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into dispatches (session_id, kind, payload) values ($1::uuid, 'start', $2::jsonb)
		on conflict (session_id, kind) do nothing`, sid, string(payload))
	return err
}

// silentAfter is how long a started session may show no activity at all before the owner hears.
const silentAfter = 5 * time.Minute

// tokenWarnBefore is how long ahead of the workers' GitHub token's expiry the owner is warned.
const tokenWarnBefore = 14 * 24 * time.Hour

// workerTokenNotice warns that the workers' GitHub token expires within tokenWarnBefore (or
// has), as the runner last read it; none when it is further off or unknown.
func workerTokenNotice(expires *time.Time, now time.Time, route string) (notify.Notice, bool) {
	return tokenExpiryNotice("worker-token-expiry", "The workers' GitHub token", expires, now, route,
		"From then on worker sessions cannot push or open pull requests. Only the owner can renew it: a new token "+
			"of the machine user in the runner file's github_token_file (0600), then a restart of the runner (the "+
			"deployment's runbook, renewal).")
}

// ownerTokenNotice warns that the owner's token that manages the repositories' settings (the
// repositories file's owner_token_expires) expires soon.
func ownerTokenNotice(expires *time.Time, now time.Time, route string) (notify.Notice, bool) {
	return tokenExpiryNotice("owner-token-expiry", "The owner's GitHub token for the repositories' settings", expires, now, route,
		"From then on the worker's access, the rulesets and the labels cannot change. Only the owner can renew it, "+
			"with its new date as owner_token_expires in the repositories file (the deployment's runbook, renewal).")
}

// tokenExpiryNotice is the warning that a token expires within tokenWarnBefore (or has).
func tokenExpiryNotice(incident, what string, expires *time.Time, now time.Time, route, body string) (notify.Notice, bool) {
	if expires == nil || expires.Sub(now) >= tokenWarnBefore {
		return notify.Notice{}, false
	}
	title := fmt.Sprintf("%s expires in %d days (%s)", what, int(expires.Sub(now).Hours()/24), expires.UTC().Format("2006-01-02"))
	if !expires.After(now) {
		title = fmt.Sprintf("%s expired on %s", what, expires.UTC().Format("2006-01-02"))
	}
	return notify.Notice{Incident: incident, Route: route, Severity: "warning", Title: title, Body: body}, true
}

// notices keeps a notice for each working session idle without a pull request for IdleNotice:
// it may be waiting for an answer, which the owner can give from the phone. So for a session of a
// fix round, and for any session whose turn ended that long ago and is still waiting on background
// work: it may never end by itself.
func (d *Dispatcher) notices(ctx context.Context, starting bool, paused []string) error {
	if d.Incidents == nil {
		return nil
	}
	var firing []notify.Notice
	for _, p := range paused {
		firing = append(firing, notify.Notice{Incident: "worker-paused-" + p, Route: d.Route, Severity: "warning",
			Title: fmt.Sprintf("No new %s worker sessions for now: one failed to start or died at once", p),
			Body: fmt.Sprintf("A %s worker session failed to start, or ended within %s of starting, in the last %s; the "+
				"dispatcher starts none until that is %s ago. The runner's log says why (a token file, the login, "+
				"a checkout Claude Code does not trust yet, the tool).", p, quickDeath, pauseFor, pauseFor)})
	}
	if d.Enabled && d.Runner != "" {
		// The runner matters while work may start, or, the switch off, while a review waits or
		// runs or a reproducer waits for it.
		var silent bool
		if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select ($2 or exists (select 1 from reviews where state in ('waiting', 'running'))
				    or exists (select 1 from reproductions where state in ('pending', 'taken')))
				and not exists (select 1 from runner_syncs where runner = $1 and at > now() - interval '5 minutes')`,
				d.Runner, starting).Scan(&silent)
		}); err != nil {
			return err
		}
		if silent {
			firing = append(firing, notify.Notice{Incident: "runner-down", Route: d.Route, Severity: "warning",
				Title: "The coordinator's runner has not reported for 5 minutes",
				Body: "Worker and review sessions are neither started nor watched while it is down: start it on the runner's machine (the user unit " +
					"`coordinator-runner`)."})
		}
	}
	if d.Runner != "" {
		var expires *time.Time
		if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `select worker_token_expires from runner_syncs where runner = $1`, d.Runner).Scan(&expires)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
		if n, ok := workerTokenNotice(expires, time.Now(), d.Route); ok {
			firing = append(firing, n)
		}
	}
	if !d.OwnerTokenExpires.IsZero() {
		if n, ok := ownerTokenNotice(&d.OwnerTokenExpires, time.Now(), d.Route); ok {
			firing = append(firing, n)
		}
	}
	// A pull request in conflict for a while: its worker could not be resumed (the switch off, no
	// budget) or did not resolve it.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, c.issue, c.pull_number, extract(epoch from now() - c.conflict_at)::float8
			  from claims c
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null
			   and c.conflict_at < now() - make_interval(secs => $1)
			   -- GitHub said so since the last push (right after one it answers "unknown" a while)
			   and c.conflict_seen_at is not null
			   -- not while a round's session runs; a round queued and never started (the switch
			   -- turned off meanwhile) is announced too
			   and not exists (select 1 from sessions s where s.id = c.session_id and s.state = 'running' and s.gone_at is null
			                     and c.fix_base_sha is not null)`, conflictNoticeAfter.Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo string
			var issue, pull int
			var age float64
			if err := rows.Scan(&repo, &issue, &pull, &age); err != nil {
				return err
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-conflict-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("Pull request %s#%d (for #%d) has conflicted with its base for %d minutes", repo, pull, issue, int(age/60)),
				Body: "Its worker was not resumed to resolve it (the dispatcher off, no budget), or its round ended without " +
					"resolving it. Resolve it on the branch by hand, or close the pull request."})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A pull request whose checks have failed for a while: its worker could not be resumed (the
	// switch off, no budget, the rounds used up) or did not make them pass.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, c.issue, c.pull_number, extract(epoch from now() - c.checks_red_at)::float8, c.checks_rounds
			  from claims c
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null
			   and c.checks_red_at < now() - make_interval(secs => $1)
			   -- not while a round's session runs
			   and not exists (select 1 from sessions s where s.id = c.session_id and s.state = 'running' and s.gone_at is null
			                     and c.fix_base_sha is not null)`, checksNoticeAfter.Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo string
			var issue, pull, rounds int
			var age float64
			if err := rows.Scan(&repo, &issue, &pull, &age, &rounds); err != nil {
				return err
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-checks-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("Pull request %s#%d (for #%d) has had failing checks for %d minutes", repo, pull, issue, int(age/60)),
				Body: fmt.Sprintf("Its worker was not resumed to fix them (the dispatcher off, no budget), its round ended "+
					"without fixing them, or it has had its %d rounds (%d so far). Its review waits for green checks. Fix "+
					"them on the branch by hand, rerun a flaky check, or close the pull request.", checksMaxRounds, rounds)})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A worker's commit that changes .github/workflows, handed to a maintainer: a maintainer pushes
	// it (and opens the pull request, for a first round's); the notice stays until the pull
	// request is open, or, for a fix round's, until the branch's head is that commit.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select repo, issue, agent, coalesce(branch, ''), handoff_sha, handoff_waiting from claims
			 where closed_at is null and ((state = 'review' and handoff_at is not null and pull_number is null)
			                              or (handoff_waiting and pull_number is not null))`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo, agent, branch, sha string
			var issue int
			var fix bool
			if err := rows.Scan(&repo, &issue, &agent, &branch, &sha, &fix); err != nil {
				return err
			}
			what := fmt.Sprintf("pushes the branch `%s` as the owner and opens the pull request (Closes #%d); the claim then goes to "+
				"review as usual.", branch, issue)
			if fix {
				what = fmt.Sprintf("pushes the commit to the branch `%s` of the open pull request as the owner; the fix round then "+
					"counts as pushed and the review runs.", branch)
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-handoff-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("%s#%d: %s's commit %s changes .github/workflows; a maintainer pushes it", repo, issue, agent, short(sha)),
				Body: fmt.Sprintf("The worker token may not push workflow files. In the coordinator's checkout on the runner's machine, `coordinator handoff-push %s %d` "+
					"%s", repo, issue, what)})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A worker session that could not start: its claim, released to Todo (announced for pauseFor),
	// or still in review with the round it did not do (announced while that work waits).
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, c.issue, c.id::text, c.closed_at is null, coalesce(s.end_reason, '')
			  from sessions s join claims c on c.session_id = s.id
			  join dispatches x on x.session_id = s.id and x.kind = 'start' and x.state = 'failed' and x.error not like 'cancelled%'
			 where s.started_by = 'dispatcher' and s.state = 'failed' and s.review_id is null
			   and ((c.closed_at is null and c.state = 'review' and (c.changes_requested or c.conflict_seen_at is not null
			           or c.checks_red_at is not null or c.merge_requested_head is not null))
			     -- a released claim's dialog has its own notice, below
			     or (c.close_reason = 'released' and s.dialog is null and x.done_at > now() - make_interval(secs => $1)))`, pauseFor.Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo, claim, why string
			var issue int
			var open bool
			if err := rows.Scan(&repo, &issue, &claim, &open, &why); err != nil {
				return err
			}
			next := "The claim was released and the issue is back in Todo, to be claimed again."
			if open {
				next = "The claim stays in review, and requested changes stay requested. A round for failed checks is " +
					"tried again; for requested changes, remove `changes-requested` from the issue and add it again once " +
					"the cause is fixed; a conflict or a merge of the base is not retried on this head."
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-start-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("A worker session for %s#%d could not start (claim %s)", repo, issue, claim),
				Body:  "Why: " + why + ". " + next})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A fix prompt that the SPEC amendments and the latest review took over its budget: the session
	// has them whole and no other comment. Told while the claim of that prompt is open.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, (x.payload->>'fix_pull')::int, octet_length(x.payload->>'prompt')
			  from claims c join dispatches x on x.session_id = c.session_id and x.kind = 'start'
			 where c.closed_at is null and x.payload ? 'fix_pull' and octet_length(x.payload->>'prompt') > $1`, MaxPrompt)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo string
			var pull, size int
			if err := rows.Scan(&repo, &pull, &size); err != nil {
				return err
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("spec-budget-%s-%d", strings.ReplaceAll(repo, "/", "-"), pull),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("The specification of %s pull request #%d has outgrown the prompt budget", repo, pull),
				Body: fmt.Sprintf("Its fix prompt is %d bytes, over the budget of %d. The session gets every amendment and the "+
					"latest review, whole, and no other comment; it can read those on the pull request.", size, MaxPrompt)})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A session that never showed activity since its start ran (activity_at is stamped on the
	// first report, and a round that cannot read activity does not unset it): it may be waiting
	// at a prompt in its pane before its first turn (Claude Code's trust dialog, where
	// `claude agents` does not even list it), and the phone cannot reach it.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, c.issue, s.provider, coalesce(s.tmux_name, ''), extract(epoch from now() - x.done_at)::float8
			  from sessions s join claims c on c.session_id = s.id and c.closed_at is null and c.state = 'working'
			  join dispatches x on x.session_id = s.id and x.kind = 'start' and x.state = 'done'
			 where s.started_by = 'dispatcher' and s.state = 'running' and s.activity_at is null and s.dialog is null
			   and x.done_at < now() - make_interval(secs => $1)`, silentAfter.Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo, provider, tmux string
			var issue int
			var age float64
			if err := rows.Scan(&repo, &issue, &provider, &tmux, &age); err != nil {
				return err
			}
			look := "its thread in the Codex app"
			if tmux != "" {
				look = fmt.Sprintf("its pane on the runner's machine: `tmux -L <the runner's tmux_socket> attach -t %s`", tmux)
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-silent-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("The %s worker on %s#%d has shown no activity in the %d minutes since it started", provider, repo, issue, int(age/60)),
				Body: fmt.Sprintf("It may be waiting at a prompt before its first turn (a trust or login question), which the "+
					"phone cannot answer. Look at %s, then answer it or end the session.", look)})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A worker or reviewer held at a Claude Code dialog, at once: one that runs (its pane
	// shows it now), or a start that met one in the last pauseFor (the session was ended, the issue
	// went back to Todo, and the next start would meet it again). Answering it is the owner's.
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select coalesce(c.repo, r.repo), coalesce(c.issue, r.pull), r.id is not null, s.provider,
			       coalesce(s.tmux_name, ''), s.dialog, s.state = 'running'
			  from sessions s
			  left join lateral (select repo, issue from claims where session_id = s.id order by opened_at desc limit 1) c on true
			  left join reviews r on r.id = s.review_id
			 where s.started_by = 'dispatcher' and s.dialog is not null and (c.repo is not null or r.id is not null)
			   and (s.state = 'running' or (s.state = 'failed' and s.ended_at > now() - make_interval(secs => $1)
			        -- until a later start of the same work (the owner answered the dialog meanwhile)
			        and not exists (select 1 from claims l where l.repo = c.repo and l.issue = c.issue
			                          and l.session_id is distinct from s.id and l.opened_at > s.created_at)
			        and not exists (select 1 from sessions l where l.review_id = s.review_id and l.created_at > s.created_at)))`,
			pauseFor.Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo, provider, tmux, dialog string
			var n int
			var review, running bool
			if err := rows.Scan(&repo, &n, &review, &provider, &tmux, &dialog, &running); err != nil {
				return err
			}
			what, kind := fmt.Sprintf("worker on %s#%d", repo, n), "worker"
			if review {
				what, kind = fmt.Sprintf("reviewer of %s#%d", repo, n), "reviewer"
			}
			body := fmt.Sprintf("Its pane on the runner's machine shows a Claude Code dialog; the runner never answers one. Look at it with "+
				"`tmux -L <the runner's tmux_socket> attach -t %s`, answer it yourself, or end the session.", tmux)
			if !running {
				body = "The runner met it when the session started and ended the session (a new issue is back in Todo, a claim in " +
					"review stays, a review is tried again). Start Claude Code in that checkout on the runner's machine once and answer the dialog yourself; " +
					"until then each start meets it again."
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("%s-dialog-%s-%d", kind, strings.ReplaceAll(repo, "/", "-"), n),
				Route: d.Route, Severity: "warning",
				Title: fmt.Sprintf("The %s %s is held at a Claude Code dialog: %s", provider, what, dialog),
				Body:  body})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.repo, c.issue, coalesce(s.remote_name, ''), extract(epoch from now() - s.activity_at)::float8,
			       s.activity, c.state
			  from sessions s join claims c on c.session_id = s.id and c.closed_at is null
			 where s.started_by = 'dispatcher' and s.state = 'running' and s.activity in ('idle', 'waiting')
			   and (c.state = 'working' or c.state = 'review' and (c.fix_base_sha is not null or s.activity = 'waiting'))
			   and s.activity_at < now() - make_interval(secs => $1)`, or(d.IdleNotice, 30*time.Minute).Seconds())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var repo, remote, activity, state string
			var issue int
			var idle float64
			if err := rows.Scan(&repo, &issue, &remote, &idle, &activity, &state); err != nil {
				return err
			}
			title := fmt.Sprintf("The worker on %s#%d has been idle %d minutes without a pull request", repo, issue, int(idle/60))
			body := fmt.Sprintf("It may be waiting for an answer. Open the session %q in the Claude or Codex app on the phone "+
				"(remote control) and answer it, or release the issue.", remote)
			switch {
			case activity == "waiting":
				title = fmt.Sprintf("The worker on %s#%d ended its turn %d minutes ago and still waits on background work",
					repo, issue, int(idle/60))
				body = fmt.Sprintf("Its session stays alive for a background command or agent, which may never end. Open "+
					"the session %q in the Claude app (remote control) and tell it to stop that work, or end the session. "+
					"A round for requested changes is judged once it has pushed and answered every finding, or once the "+
					"session is gone.", remote)
			case state == "review":
				title = fmt.Sprintf("The worker on %s#%d has been idle %d minutes in a fix round", repo, issue, int(idle/60))
				body = fmt.Sprintf("It may be waiting for an answer. Open the session %q in the Claude or Codex app on the "+
					"phone (remote control) and answer it, or end the session.", remote)
			}
			firing = append(firing, notify.Notice{Incident: fmt.Sprintf("worker-idle-%s-%d", strings.ReplaceAll(repo, "/", "-"), issue),
				Route: d.Route, Severity: "warning", Title: title, Body: body})
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	review, err := d.reviewNotices(ctx, d.Enabled)
	if err != nil {
		return err
	}
	firing = append(firing, d.stalledNotices(time.Now())...)
	return d.Incidents.Round(ctx, time.Now(), append(firing, review...))
}

func (d *Dispatcher) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}

func or(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
