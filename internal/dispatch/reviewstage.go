package dispatch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/models"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// The review stage (DESIGN §9 "The review stage"). A worker's pull request (its author is
// the machine user) whose checks are green on a head that has no review yet gets one: a fresh
// session of the OTHER provider (cross-model always: Claude reviews Codex's work and Codex
// Claude's), read-only, in a new worktree of that head, with the SPEC, the DIFF, the RULES and,
// from round 2, the SETTLED and OPEN findings as its only input. What its answer does is the
// reviews package's. The worker answers each blocking finding (fixed, or disputed); a disputed
// finding is settled before the next round: by its reproducer, which the runner runs on the
// head (fails: it stands; passes: dropped), or else by one fresh arbiter of the reviewer's
// provider. A finding answered fixed that the next round quotes again is checked alone by one
// more session of the reviewer's provider before anything follows. While the other provider cannot take a session (its budget, its login, no free
// place) it waits; after waitNotice the owner hears. A loop that stopped (stuck) gets no rounds
// until the owner's /review.

// ReviewSpec is what a reviewer's or arbiter's runner needs besides the payload's common fields.
type ReviewSpec struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"` // review, arbiter or verify
	Pull  int    `json:"pull"`
	Head  string `json:"head"`
	Base  string `json:"base"`
	URL   string `json:"url,omitempty"`   // the review MCP endpoint
	Token string `json:"token,omitempty"` // its bearer token; removed from the row once the start is done
}

const (
	// reviewAttempts: a task whose sessions end without answering this often fails.
	reviewAttempts = 3
	// waitNotice: a review waiting this long is a notice to the owner.
	waitNotice = 30 * time.Minute
	// recheckEvery: how often a pull request in review is asked for its head and checks.
	recheckEvery = 2 * time.Minute
)

// otherProvider is the provider that reviews the given author's work.
func otherProvider(author string) string {
	switch author {
	case "claude":
		return "codex"
	case "codex":
		return "claude"
	}
	return ""
}

// reviewCandidates are the worker pull requests the stage looks at: their claim in review, no
// fix round under way or asked for, the loop not stopped, no dispute, owner question or
// verification pending.
func (d *Dispatcher) reviewCandidates(ctx context.Context) ([]reviewCand, error) {
	agents := make([]string, 0, len(d.Workers))
	for _, w := range d.Workers {
		agents = append(agents, w.Agent)
	}
	var list []reviewCand
	err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.id::text, c.repo, c.issue, c.pull_number, a.provider, coalesce(c.branch, ''),
			       coalesce(l.rounds, 0), coalesce(l.max_rounds, 3), coalesce(l.last_head, ''), c.handoff_sha is not null,
			       coalesce(l.review_current, false)
			  from claims c join agents a on a.name = c.agent
			  left join review_loops l on l.repo = c.repo and l.pull = c.pull_number
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null
			   and not `+reviews.HeldForFixSQL+` and c.fix_base_sha is null and c.agent = any($1)
			   and l.stuck_at is null
			   -- the owner's /review asked for a fix: its round ends first
			   and not coalesce(l.review_current and l.requested_at is not null, false)
			   and not exists (select 1 from reviews v where v.kind = 'verify' and v.repo = c.repo and v.pull = c.pull_number
			                     and v.state in ('waiting', 'running'))
			   and not exists (select 1 from review_findings f where f.repo = c.repo and f.pull = c.pull_number
			                     and f.severity = 'blocking' and (f.state = 'spec_unclear'
			                          or (f.state = 'open' and f.answer = 'disputed' and f.decision is null)))
			   and `+store.WriteAllowedSQL("c.repo", "c.issue"), agents)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (reviewCand, error) {
			var c reviewCand
			return c, r.Scan(&c.claim, &c.repo, &c.issue, &c.pull, &c.author, &c.branch, &c.rounds, &c.maxRounds, &c.lastHead, &c.handoff, &c.current)
		})
		return err
	})
	return list, err
}

type reviewCand struct {
	claim, repo, author, branch, lastHead string
	issue, pull, rounds, maxRounds        int
	handoff                               bool // its pull request was opened by a maintainer, as the owner
	current                               bool // the owner's /review: the last reviewed head may be reviewed again
}

// queueReviews queues the next round for each candidate whose head is due (new, or the last
// reviewed one after the owner's /review) and green.
func (d *Dispatcher) queueReviews(ctx context.Context) error {
	if d.WorkerLogin == "" {
		return nil // no machine user: no worker pull requests to tell apart
	}
	list, err := d.reviewCandidates(ctx)
	if err != nil {
		return err
	}
	d.keepStalled(list)
	var errs []error
	now := time.Now()
	if d.reviewChecked == nil {
		d.reviewChecked = map[string]time.Time{}
	}
	for _, c := range list {
		if at, ok := d.reviewChecked[c.claim]; ok && now.Sub(at) < recheckEvery {
			continue
		}
		d.reviewChecked[c.claim] = now
		d.doubtStalled(c.claim) // told again only if this look finds it so
		reviewer := otherProvider(c.author)
		if reviewer == "" {
			continue // no independent provider for this author
		}
		pr, err := d.GitHub.GetPull(ctx, github.Repo(c.repo), c.pull)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: reading its pull request: %w", c.repo, c.pull, err))
			continue
		}
		// A worker's: by the machine user, or opened by a maintainer for a handed-off claim (the
		// pull request was paired with the claim by its branch).
		worker := strings.EqualFold(pr.User.Login, d.WorkerLogin) || c.handoff
		// The owner's /review at the round limit: what the head is due is settled first.
		if c.current && c.rounds >= c.maxRounds && pr.State == "open" && worker && pr.Head.SHA != "" {
			granted, err := d.answerAtLimit(ctx, c, pr)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			c.current = false
			if granted {
				c.maxRounds = c.rounds + 1
			}
		}
		unchanged := c.current && pr.Head.SHA == c.lastHead
		if pr.State != "open" || !worker || pr.Head.SHA == "" || (pr.Head.SHA == c.lastHead && !unchanged) {
			continue // not a worker's, no longer open, or its head was reviewed
		}
		var known, pending, clean bool
		if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			clean, err = reviews.CleanHead(ctx, tx, c.repo, c.pull, c.lastHead, pr.Base.Ref)
			if err != nil {
				return err
			}
			return tx.QueryRow(ctx, `select count(*) > 0, coalesce(bool_or(state in ('waiting', 'running')), false)
				from reviews where kind = 'review' and repo = $1 and pull = $2 and head_sha = $3 and state <> 'superseded'`,
				c.repo, c.pull, pr.Head.SHA).Scan(&known, &pending)
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		// After the owner's /review a head with an earlier review (a failed one) is reviewed too.
		again := unchanged || (c.current && known)
		// At the round limit an earlier round's head, back again, is a changed head too.
		if known && !again && (pending || c.rounds < c.maxRounds) {
			continue
		}
		mergeOnly := false
		if clean && !known {
			mergeOnly, err = reviews.BaseMerge(ctx, d.GitHub, github.Repo(c.repo), c.lastHead, pr.Head.SHA, pr.Base.Ref)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if c.rounds >= c.maxRounds && !mergeOnly {
			// No round follows by itself: the owner is told, not left waiting.
			errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return reviews.StopAtLimit(ctx, tx, c.repo, c.pull, c.rounds, c.lastHead, pr.Head.SHA)
			}))
			continue
		}
		round := c.rounds + 1
		if mergeOnly {
			round = c.rounds
		}
		runs, err := d.GitHub.CheckRuns(ctx, github.Repo(c.repo), pr.Head.SHA)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: reading its checks: %w", c.repo, c.pull, err))
			continue
		}
		if err := d.noteStalled(ctx, c, pr.Head.SHA, runs, now); err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: reading its check suites: %w", c.repo, c.pull, err))
		}
		if github.StateOf(runs) != github.ChecksSuccess {
			continue // reviewed once its checks are green
		}
		// Kept for the posted review: green also covers runs that were skipped or neutral.
		ci, err := json.Marshal(runs)
		if err != nil {
			return err
		}
		files, err := d.GitHub.PullFiles(ctx, github.Repo(c.repo), c.pull)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: reading its files: %w", c.repo, c.pull, err))
			continue
		}
		code := reviews.ChangesCode(files)
		var delta []byte
		switch {
		case unchanged:
			delta = []byte("[]")
		case c.lastHead != "": // round 2+: what changed since the last reviewed head
			files, err := d.GitHub.CompareFiles(ctx, github.Repo(c.repo), c.lastHead, pr.Head.SHA)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s#%d: comparing with the last reviewed head: %w", c.repo, c.pull, err))
				continue
			}
			if mergeOnly {
				code = reviews.ChangesCode(files)
			}
			if delta, err = json.Marshal(files); err != nil {
				return err
			}
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			// The loop as it was read, under its lock (Again takes it first too): a round undone
			// meanwhile is seen next time, never queued on the state from before it.
			var rounds int
			var last string
			err := tx.QueryRow(ctx, `select rounds, coalesce(last_head, '') from review_loops where repo = $1 and pull = $2 for update`,
				c.repo, c.pull).Scan(&rounds, &last)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if rounds != c.rounds || last != c.lastHead {
				return nil
			}
			if mergeOnly {
				clean, err := reviews.CleanHead(ctx, tx, c.repo, c.pull, c.lastHead, pr.Base.Ref)
				if err != nil || !clean {
					return err
				}
			}
			if again { // the earlier review of this head makes way for the new one
				if _, err := tx.Exec(ctx, `update reviews set state = 'superseded', failed_reason = 'reviewed again'
					 where kind = 'review' and repo = $1 and pull = $2 and head_sha = $3 and state in ('posted', 'failed')`,
					c.repo, c.pull, pr.Head.SHA); err != nil {
					return err
				}
			}
			tag, err := tx.Exec(ctx, `insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider,
				reviewer_provider, pr_body, round, last_head, delta_files, changes_code, check_runs, merge_only)
				values ($1, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10, nullif($11, ''), $12::jsonb, $13, $14::jsonb, $15)
				on conflict do nothing`,
				c.repo, c.pull, c.issue, c.claim, pr.Head.SHA, pr.Base.Ref, c.author, reviewer, pr.Body, round, c.lastHead, nullJSON(delta), code, string(ci), mergeOnly)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			if _, err := tx.Exec(ctx, `update review_loops set review_current = false where repo = $1 and pull = $2`,
				c.repo, c.pull); err != nil {
				return err
			}
			// An older head's waiting or running review is moot; so is a clean mark on the PR. (A new
			// row for the same head comes only once `coordinator review-again` has put the last one aside.)
			if _, err := tx.Exec(ctx, `update reviews set state = 'superseded', token_hash = null
				 where kind = 'review' and repo = $1 and pull = $2 and head_sha <> $3 and state in ('waiting', 'running')`,
				c.repo, c.pull, pr.Head.SHA); err != nil {
				return err
			}
			var wasClean bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from reviews where kind = 'review' and repo = $1 and pull = $2
				and head_sha <> $3 and verdict = 'clean' and state <> 'superseded')`, c.repo, c.pull, pr.Head.SHA).Scan(&wasClean); err != nil {
				return err
			}
			if wasClean {
				return outbox.Enqueue(ctx, tx, outbox.Write{Repo: c.repo, Issue: c.pull,
					Payload: outbox.Label{Name: reviews.Label, Present: false}})
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

// answerAtLimit settles the owner's /review of a loop at its round limit, now that the head is
// known, and tells it in a comment. A head with more than a merge of the base on the last
// reviewed one gets one full round (granted); a merge of the base keeps to its merge-only review,
// which spends none.
func (d *Dispatcher) answerAtLimit(ctx context.Context, c reviewCand, pr github.Pull) (granted bool, err error) {
	head := pr.Head.SHA
	var clean, known bool
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if clean, err = reviews.CleanHead(ctx, tx, c.repo, c.pull, c.lastHead, pr.Base.Ref); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `select exists (select 1 from reviews where kind = 'review' and repo = $1 and pull = $2
			and head_sha = $3 and state <> 'superseded')`, c.repo, c.pull, head).Scan(&known)
	}); err != nil {
		return false, err
	}
	var queued string
	switch {
	case head == c.lastHead:
		queued = fmt.Sprintf("nothing new is queued: the head %s is the last one reviewed.", short(head))
	case known:
		queued = fmt.Sprintf("nothing new is queued: the head %s has its review already.", short(head))
	default:
		mergeOnly := false
		if clean {
			if mergeOnly, err = reviews.BaseMerge(ctx, d.GitHub, github.Repo(c.repo), c.lastHead, head, pr.Base.Ref); err != nil {
				return false, err
			}
		}
		if mergeOnly {
			queued = fmt.Sprintf("a merge-only review of %s, once its checks are green, because it only merges the base into "+
				"the last reviewed head %s. No round is spent.", short(head), short(c.lastHead))
		} else {
			granted = true
			queued = fmt.Sprintf("one full round on %s (or a newer head), once its checks are green, because it is more than "+
				"a merge of the base on top of a clean review of %s.", short(head), short(c.lastHead))
		}
	}
	applied := false
	err = d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Only for the loop as it was read, and once.
		tag, err := tx.Exec(ctx, `update review_loops set review_current = false,
			   max_rounds = case when $5 then rounds + 1 else max_rounds end
			 where repo = $1 and pull = $2 and review_current and rounds = $3 and coalesce(last_head, '') = $4`,
			c.repo, c.pull, c.rounds, c.lastHead, granted)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		applied = true
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: c.repo, Issue: c.pull,
			Key:     fmt.Sprintf("review-at-limit:%s:%s:%d", c.claim, head, time.Now().UnixNano()),
			Payload: outbox.Comment{Body: "`/review` at the round limit: " + queued}})
	})
	return granted && applied && err == nil, err
}

func nullJSON(b []byte) *string {
	if b == nil {
		return nil
	}
	s := string(b)
	return &s
}

// settleDisputes sends each newly disputed finding to its judge: its reproducer, run by the
// runner on the pull request's head; or, without one (or when it could not run), one arbiter of
// the reviewer's provider.
func (d *Dispatcher) settleDisputes(ctx context.Context) error {
	type dispute struct {
		finding, repo, branch, command, base, author, reviewer string
		pull, issue, round                                     int
		claim                                                  string
		reproFailed                                            bool
	}
	var list []dispute
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select f.id::text, f.repo, coalesce(c.branch, ''), coalesce(f.command, ''), r.base_ref, r.author_provider,
			       r.reviewer_provider, f.pull, c.issue, coalesce(l.rounds, 1), c.id::text,
			       exists (select 1 from reproductions p where p.finding_id = f.id and p.state = 'done' and p.exit_code is null)
			  from review_findings f join reviews r on r.id = f.review_id
			  join claims c on c.repo = f.repo and c.pull_number = f.pull and c.closed_at is null and c.state = 'review'
			  left join review_loops l on l.repo = f.repo and l.pull = f.pull
			 where f.severity = 'blocking' and f.state = 'open' and f.answer = 'disputed' and f.decision is null
			   and not exists (select 1 from reviews a where a.kind = 'arbiter' and a.finding_id = f.id)
			   and not exists (select 1 from reproductions p where p.finding_id = f.id and (p.state <> 'done' or p.exit_code is not null))`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (dispute, error) {
			var x dispute
			return x, r.Scan(&x.finding, &x.repo, &x.branch, &x.command, &x.base, &x.author, &x.reviewer, &x.pull, &x.issue,
				&x.round, &x.claim, &x.reproFailed)
		})
		return err
	}); err != nil {
		return err
	}
	// Disputed again after its one arbitration (the worker answered anew after /spec): the owner's.
	errs := []error{d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select f.id::text from review_findings f
			 where f.severity = 'blocking' and f.state = 'open' and f.answer = 'disputed' and f.decision is null
			   and exists (select 1 from reviews a where a.kind = 'arbiter' and a.finding_id = f.id and a.state in ('posted', 'failed', 'superseded'))`)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := reviews.ToOwner(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})}
	for _, x := range list {
		head, err := d.GitHub.BranchHead(ctx, github.Repo(x.repo), x.branch)
		if err == nil && head.SHA == "" {
			err = fmt.Errorf("the branch %s is gone", x.branch)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: the head for a dispute: %w", x.repo, x.pull, err))
			continue
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if x.command != "" && !x.reproFailed {
				_, err := tx.Exec(ctx, `insert into reproductions (finding_id, repo, pull, head_sha, command)
					values ($1::uuid, $2, $3, $4, $5) on conflict (finding_id) do nothing`, x.finding, x.repo, x.pull, head.SHA, x.command)
				return err
			}
			_, err := tx.Exec(ctx, `insert into reviews (kind, repo, pull, issue, claim_id, head_sha, base_ref, author_provider,
				reviewer_provider, round, finding_id) values ('arbiter', $1, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10::uuid)
				on conflict do nothing`, x.repo, x.pull, x.issue, x.claim, head.SHA, x.base, x.author, x.reviewer, x.round, x.finding)
			return err
		}))
	}
	return errors.Join(errs...)
}

// waitingReview is a review or arbitration waiting for its provider.
type waitingReview struct {
	id, kind, repo, head, base, finding, lastHead, settledFor string
	issue, pull, round                                        int
	mergeOnly                                                 bool
}

// startReview starts one waiting review, arbitration or verification of this provider, if it has budget and a
// free place. Never one by the author's own provider: without the other, it waits.
func (d *Dispatcher) startReview(ctx context.Context, provider string, w Worker, repo string) (bool, error) {
	var r waitingReview
	err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// The first that may start: a review waits while its pull request is busy (a fix or
		// conflict round under way or asked for, a dispute open), and does not hold up the others;
		// nor does one in a repository with no place for the provider.
		rooms, err := d.room(ctx, tx, provider, repo, true)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `select r.id::text, r.kind, r.repo, r.head_sha, r.base_ref, r.issue, r.pull, r.round,
			       coalesce(r.finding_id::text, ''), coalesce(r.last_head, ''), r.merge_only
			  from reviews r join claims c on c.id = r.claim_id
			 where r.state = 'waiting' and r.reviewer_provider = $1 and lower(r.repo) = any($2)
			   and not (c.closed_at is null and r.kind = 'review' and (`+reviews.HeldForFixSQL+` or c.fix_base_sha is not null or c.conflict_seen_at is not null or exists (
			         select 1 from review_findings f where f.repo = r.repo and f.pull = r.pull and f.severity = 'blocking'
			            and (f.state = 'spec_unclear' or (f.state = 'open' and f.answer = 'disputed' and f.decision is null)))))
			 order by r.kind = 'review', r.waiting_since, r.id limit 1`, provider, lower(rooms)).
			Scan(&r.id, &r.kind, &r.repo, &r.head, &r.base, &r.issue, &r.pull, &r.round, &r.finding, &r.lastHead, &r.mergeOnly)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The owner's later comments on the issue amend its SPEC: read before the transaction.
	comments, err := d.GitHub.ListIssueComments(ctx, github.Repo(r.repo), r.issue, time.Time{})
	if err != nil {
		return false, fmt.Errorf("%s#%d: reading the issue's comments: %w", r.repo, r.issue, err)
	}
	started := false
	err = d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var claimOpen, busy bool
		if err := tx.QueryRow(ctx, `select c.closed_at is null and c.state = 'review',
			       -- a review waits while the worker fixes, is asked to, or a dispute is open (an
			       -- arbitration is what settles that one)
			       r.kind = 'review' and (`+reviews.HeldForFixSQL+` or c.fix_base_sha is not null or c.conflict_seen_at is not null or exists (
			         select 1 from review_findings f where f.repo = r.repo and f.pull = r.pull and f.severity = 'blocking'
			            and (f.state = 'spec_unclear' or (f.state = 'open' and f.answer = 'disputed' and f.decision is null))))
			  from reviews r join claims c on c.id = r.claim_id where r.id = $1::uuid and r.state = 'waiting' for update of r`,
			r.id).Scan(&claimOpen, &busy); errors.Is(err, pgx.ErrNoRows) {
			return nil // taken meanwhile
		} else if err != nil {
			return err
		}
		if !claimOpen { // merged, closed or released meanwhile
			_, err := tx.Exec(ctx, `update reviews set state = 'superseded' where id = $1::uuid`, r.id)
			return err
		}
		if busy {
			return nil
		}
		if b := d.Claims.Budget; b != nil {
			dec, err := b.Decide(ctx, tx, provider)
			if err != nil {
				return err
			}
			if !dec.Routine {
				d.log().Debug("dispatch: no budget to review", "provider", provider, "why", dec.Reason)
				return nil
			}
		}
		if ok, err := d.roomIn(ctx, tx, provider, r.repo, true); err != nil || !ok {
			return err
		}
		var sid, title, body, size string
		if err := tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state, last_seen_at, review_id)
			values ($1, $2, 'dispatcher', 'starting', now(), $3::uuid) returning id::text`, w.Agent, provider, r.id).Scan(&sid); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `select coalesce(i.title, ''), coalesce(i.body, ''), coalesce(b.fields->'Size'->>'Name', '')
			  from (select 1) x left join issues i on i.repo = $1 and i.number = $2
			  left join board_items b on b.board = $3 and b.repo = $1 and b.number = $2`,
			r.repo, r.issue, d.Claims.BoardKey()).Scan(&title, &body, &size); err != nil {
			return err
		}
		var amendments []string
		if err := tx.QueryRow(ctx, `select coalesce((select amendments from review_loops where repo = $1 and pull = $2), '{}')`,
			r.repo, r.pull).Scan(&amendments); err != nil {
			return err
		}
		spec := reviews.Spec(body, append(d.ownersComments(comments), amendments...))
		var prompt string
		if r.kind != "review" { // one finding: an arbitration or a verification
			one := reviews.ArbiterPrompt
			if r.kind == "verify" {
				one = reviews.VerifierPrompt
			}
			if prompt, err = one(ctx, tx, r.finding, spec, r.base, r.head, d.ReviewRules,
				d.Claims.IsPublic(r.repo), d.PublicRules); err != nil {
				return err
			}
		} else {
			settled, open, err := reviews.Lists(ctx, tx, r.repo, r.pull)
			if err != nil {
				return err
			}
			prompt = reviews.Prompt(reviews.Input{Repo: r.repo, Pull: r.pull, Round: r.round, Head: r.head, Base: r.base,
				LastHead: r.lastHead, MergeOnly: r.mergeOnly, Spec: spec, Settled: settled, Open: open, Rules: d.ReviewRules,
				Public: d.Claims.IsPublic(r.repo), PublicRules: d.PublicRules})
		}
		token, hash := reviewToken()
		choice := d.Models.Choose(provider, models.Field(body, "Type"), size, "")
		if len(d.ReviewModels) > 0 { // review_models, whatever the issue's size
			choice = d.ReviewModels.Choose(provider, "", "", "")
		}
		if err := models.Record(ctx, tx, sid, choice); err != nil {
			return err
		}
		name := r.repo[strings.LastIndex(r.repo, "/")+1:]
		p := Payload{Provider: provider, Agent: w.Agent, Repo: r.repo, Issue: r.issue, Title: title,
			Worktree: fmt.Sprintf("review-%s-%d-%s-%s", name, r.pull, short(r.head), sid[:8]),
			Remote:   fmt.Sprintf("%s#%d %s", name, r.pull, r.kind), Model: choice.Model, Effort: choice.Effort, Prompt: prompt,
			Review: &ReviewSpec{ID: r.id, Kind: r.kind, Pull: r.pull, Head: r.head, Base: r.base, URL: d.ReviewURL, Token: token}}
		if _, err := tx.Exec(ctx, `update reviews set state = 'running', session_id = $2::uuid, token_hash = $3,
			attempts = attempts + 1, started_at = now(), model = $4, spec = $5 where id = $1::uuid`, r.id, sid, hash, choice.Model, spec); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update sessions set repo = $2, issue = $3, worktree = $4, remote_name = $5 where id = $1::uuid`,
			sid, p.Repo, p.Issue, p.Worktree, p.Remote); err != nil {
			return err
		}
		payload, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into dispatches (session_id, kind, payload) values ($1::uuid, 'start', $2::jsonb)`,
			sid, string(payload)); err != nil {
			return err
		}
		started = true
		return nil
	})
	return started, err
}

// ownersComments keeps the owner's own comments on the issue, not the coordinator's (marked) nor
// the owner's commands: they amend the SPEC; anyone else's may not.
func (d *Dispatcher) ownersComments(all []github.Comment) []string {
	owner := d.Claims.Board.Login
	var out []string
	for _, c := range all {
		if owner != "" && strings.EqualFold(c.User.Login, owner) && !strings.Contains(c.Body, "<!-- coordinator:") && !onlyCommands(c.Body) {
			out = append(out, c.Body)
		}
	}
	return out
}

// onlyCommands: a comment whose every line is a command (/uphold 3, /review) says nothing of the
// spec (a /spec amendment reaches the SPEC from review_loops, wherever it was written).
func onlyCommands(body string) bool {
	for _, l := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "/") {
			return false
		}
	}
	return true
}

// reviewsEnded handles a review or arbitration whose session is gone while it ran: a review that
// had answered is posted as it is (without its description notes); otherwise another try, or,
// after reviewAttempts, it fails (an arbitration that cannot be had goes to the owner). Runs with
// the dispatcher off too.
func (d *Dispatcher) reviewsEnded(ctx context.Context) error {
	var gone []struct {
		id, kind, finding string
		answered          bool
		attempts          int
	}
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select r.id::text, r.kind, coalesce(r.finding_id::text, ''), r.answered_at is not null, r.attempts
			  from reviews r join sessions s on s.id = r.session_id where r.state = 'running' and s.gone_at is not null`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var g struct {
				id, kind, finding string
				answered          bool
				attempts          int
			}
			if err := rows.Scan(&g.id, &g.kind, &g.finding, &g.answered, &g.attempts); err != nil {
				return err
			}
			gone = append(gone, g)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	// A claim that closed (merged, closed, released): its reviews and arbitrations are moot. And a
	// request of the review stage whose label is gone (the owner took it off) is no longer its own.
	errs := []error{d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Seen on (delivered and mirrored), then seen gone: someone took it off.
		if _, err := tx.Exec(ctx, `update review_loops l set requested_seen = true from claims c
			 where l.requested_at is not null and not l.requested_seen and c.repo = l.repo and c.pull_number = l.pull
			   and c.closed_at is null and c.changes_requested`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update review_loops l set requested_at = null, requested_seen = false, requested_by = null from claims c
			 where l.requested_at is not null and l.requested_seen and c.repo = l.repo and c.pull_number = l.pull
			   and c.closed_at is null and not c.changes_requested`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update reviews r set state = 'superseded', token_hash = null from claims c
			 where c.id = r.claim_id and r.state in ('waiting', 'running') and c.closed_at is not null`)
		return err
	})}
	for _, g := range gone {
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if g.answered {
				return reviews.PostAnswered(ctx, tx, g.id, d.Claims.IsPublic)
			}
			if g.attempts < reviewAttempts {
				_, err := tx.Exec(ctx, `update reviews set state = 'waiting', session_id = null, token_hash = null
					 where id = $1::uuid and state = 'running'`, g.id)
				return err
			}
			if err := reviews.Fail(ctx, tx, g.id); err != nil {
				return err
			}
			if g.kind == "arbiter" {
				return reviews.ArbiterFailed(ctx, tx, g.finding)
			}
			return nil
		}))
	}
	return errors.Join(errs...)
}

// queueReviewEnds asks the runner to end a review session whose task is over (posted,
// superseded, failed), or that has been idle EndAfter without finishing (it is tried again, or
// posted as it answered).
func (d *Dispatcher) queueReviewEnds(ctx context.Context) error {
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			insert into dispatches (session_id, kind, payload)
			select s.id, 'end', jsonb_build_object('provider', s.provider, 'agent', s.agent,
			       'remote', coalesce(s.remote_name, ''), 'worktree', coalesce(s.worktree, ''))
			  from sessions s join reviews r on r.id = s.review_id
			 where s.started_by = 'dispatcher' and s.gone_at is null
			   and exists (select 1 from dispatches x where x.session_id = s.id and x.kind = 'start' and x.state = 'done')
			   and (r.state <> 'running' or r.session_id is distinct from s.id
			        or (s.activity = 'idle' and s.activity_at < now() - make_interval(secs => $1)))
			on conflict (session_id, kind) do nothing`, or(d.EndAfter, 5*time.Minute).Seconds())
		return err
	})
}

// queueReviewCleanups asks the runner to remove a review session's worktree once it is gone.
func (d *Dispatcher) queueReviewCleanups(ctx context.Context) error {
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			insert into dispatches (session_id, kind, payload)
			select s.id, 'cleanup', jsonb_build_object('provider', s.provider, 'repo', r.repo, 'issue', r.issue,
			       'worktree', s.worktree, 'branch', '', 'review', jsonb_build_object('id', r.id, 'kind', r.kind, 'pull', r.pull,
			       'head', r.head_sha))
			  from sessions s join reviews r on r.id = s.review_id
			 where s.started_by = 'dispatcher' and s.gone_at is not null and coalesce(s.worktree, '') <> ''
			on conflict (session_id, kind) do nothing`)
		return err
	})
}

// reviewNotices: a review waiting longer than waitNotice; a review that failed while its pull
// request is still the claim's; a loop stopped for the owner.
func (d *Dispatcher) reviewNotices(ctx context.Context, reviewing bool) ([]notify.Notice, error) {
	var out []notify.Notice
	err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select r.kind, r.repo, r.issue, r.pull, r.reviewer_provider, r.state, extract(epoch from now() - r.waiting_since)::float8,
			       coalesce(r.failed_reason, ''), ''
			  from reviews r join claims c on c.id = r.claim_id and c.closed_at is null and c.state = 'review'
			 where (r.state = 'waiting' and $2 and r.waiting_since < now() - make_interval(secs => $1))
			    or (r.kind = 'review' and r.state = 'failed' and not exists (select 1 from reviews n where n.kind = 'review'
			        and n.repo = r.repo and n.pull = r.pull and n.created_at > r.created_at)
			        -- a stopped loop has its own notice
			        and not exists (select 1 from review_loops s where s.repo = r.repo and s.pull = r.pull and s.stuck_at is not null))
			union all
			select 'stuck', l.repo, c.issue, l.pull, '', 'stuck', 0, coalesce(l.stuck_reason, ''),
			       coalesce((select string_agg('F' || f.n || ' ' || case when f.file = '' then '' else f.file ||
			                                   coalesce(':' || f.line, '') || ': ' end || left(f.claim, 200), '; ' order by f.n)
			                   from review_findings f where f.repo = l.repo and f.pull = l.pull and f.severity = 'blocking'
			                    and f.state in ('open', 'spec_unclear')), '')
			  from review_loops l join claims c on c.repo = l.repo and c.pull_number = l.pull and c.closed_at is null and c.state = 'review'
			 where l.stuck_at is not null`, waitNotice.Seconds(), reviewing)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind, repo, provider, state, why, open string
			var issue, pull int
			var age float64
			if err := rows.Scan(&kind, &repo, &issue, &pull, &provider, &state, &age, &why, &open); err != nil {
				return err
			}
			slug := strings.ReplaceAll(repo, "/", "-")
			if kind == "verify" {
				kind = "verification"
			}
			switch state {
			case "waiting":
				out = append(out, notify.Notice{Incident: fmt.Sprintf("review-waiting-%s-%d", slug, issue), Route: d.Route, Severity: "warning",
					Title: fmt.Sprintf("The %s of %s#%d (for #%d) has waited %d minutes for %s", kind, repo, pull, issue, int(age/60), provider),
					Body: fmt.Sprintf("Only %s may take it (cross-model always), and it has no budget, a failed login, or no free "+
						"place. It starts as soon as it has; the pull request stays In Review meanwhile.", provider)})
			case "failed":
				out = append(out, notify.Notice{Incident: fmt.Sprintf("review-failed-%s-%d", slug, issue), Route: d.Route, Severity: "warning",
					Title: fmt.Sprintf("The independent review of %s#%d (for #%d) failed: %s", repo, pull, issue, why),
					Body: "No review was posted for its current head, so the merge gate stays closed. A new push to the pull " +
						"request queues a new review; or review it by hand."})
			case "stuck":
				next := "The comment on the pull request lists the open findings with the answers and the " +
					"evidence. Decide each with /uphold n, /drop n or /spec <text>, then /review for one more round."
				if why == reviews.UnprovenTests {
					next = "No review was posted for the current head. /review reviews it again."
				}
				findings := ""
				if open != "" {
					findings = "Open findings: " + open + ". "
				}
				out = append(out, notify.Notice{Incident: fmt.Sprintf("review-stuck-%s-%d", slug, issue), Route: d.Route, Severity: "warning",
					Title: fmt.Sprintf("The review loop of %s#%d (for #%d) stopped for the owner", repo, pull, issue),
					Body:  "Why: " + why + ". " + findings + next})
			}
		}
		return rows.Err()
	})
	return out, err
}

// reviewToken is a fresh bearer token for the review endpoint, and its SHA-256 (all that is kept).
func reviewToken() (string, []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	t := hex.EncodeToString(b)
	h := sha256.Sum256([]byte(t))
	return t, h[:]
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
