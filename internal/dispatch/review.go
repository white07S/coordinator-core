package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/commands"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// A review round with changes requested (DESIGN §9). The owner puts `changes-requested` on
// the issue of a claim in review; once the claim's session is gone, the dispatcher starts the same
// agent again in the same worktree (kept while the claim is in review), with the owner's review
// in its prompt, and remembers the branch's head. The round is judged when that session ends: if
// a commit made after it started is the head (the fix is pushed) and, if the label is the review
// stage's, no blocking finding waits for an answer, the coordinator removes the label. A session that
// stays alive after its turn (a background command that never ends) does not hold this success back
// (see fixesPushed). Otherwise (also when the session failed to start
// or reached the ceiling) the round is abandoned: the label stays, the claim records why, and
// another round starts only when the owner puts the label back after that.

// labelWriteOwed is true while a write of the claim's `changes-requested` label (claim c, the
// label writes) is not delivered yet: the mirror may still change.
const labelWriteOwed = `exists (select 1 from outbox o where o.kind = '` + outbox.KindLabel + `' and o.state in ('pending', 'inflight') and o.payload->>'repo' = c.repo
	and (o.payload->>'issue')::int = c.issue and o.payload->'args'->>'name' = 'changes-requested')`

// resumable selects the candidates of a round: an open claim of this agent in review, in the
// write scope, its pull request known, changes requested, its session gone, no fix under way,
// and no write of the label still owed (the mirror may still show the label it is about to
// take off). A condition added here is one for fixHold to name too. After an earlier round it
// also gives when that round ended (the round pushed or abandoned, or a removal of the label
// delivered after that, however early it was asked for): the label must have been put back since
// (checked against GitHub's label events in resumeOne). Not while the review stage's request is
// owed a round (fix_owed): that request is newer than any round, in whatever order its label and
// the end of an earlier round were recorded.
var resumable = `
	select c.id::text, c.repo, c.issue, c.branch, c.pull_number,
	       case when not c.fix_owed then greatest(c.fix_abandoned_at, c.fix_pushed_at,
	         (select max(o.done_at) from outbox o where o.kind = $2 and o.payload->>'repo' = c.repo
	             and (o.payload->>'issue')::int = c.issue and o.payload->'args'->>'name' = 'changes-requested'
	             and o.done_at >= greatest(c.fix_pushed_at, c.fix_abandoned_at))) end
	  from claims c join sessions s on s.id = c.session_id
	 where c.agent = $1 and c.closed_at is null and c.state = 'review' and c.changes_requested
	   and c.pull_number is not null and coalesce(c.branch, '') <> '' and c.fix_base_sha is null
	   and s.started_by = 'dispatcher' and s.gone_at is not null
	   and ` + store.WriteAllowedSQL("c.repo", "c.issue") + `
	   and not ` + labelWriteOwed

type candidate struct {
	claim, repo, branch string
	issue, pull         int
	ended               *time.Time // when the last round ended: the label must be newer
	reason              string     // changes (requested by the owner) or conflict
}

func scanCandidate(row pgx.Row) (candidate, error) {
	var c candidate
	return c, row.Scan(&c.claim, &c.repo, &c.issue, &c.branch, &c.pull, &c.ended)
}

// resumeOne starts a fix session for one review of this provider's agent, if there is room and
// budget.
func (d *Dispatcher) resumeOne(ctx context.Context, provider string, w Worker, repo string) (bool, error) {
	var cands []candidate
	err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// Changes requested first; then conflicts, failed checks and landing updates.
		for _, q := range []struct{ sql, reason string }{{resumable, "changes"}, {conflicted, "conflict"}, {checksRed, "checks"}, {mergePending, "merge"}} {
			rows, err := tx.Query(ctx, q.sql+` and ($3 = '' or lower(c.repo) = lower($3)) order by c.last_activity_at limit 20`, w.Agent, outbox.KindLabel, repo)
			if err != nil {
				return err
			}
			got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
				c, err := scanCandidate(r)
				c.reason = q.reason
				return c, err
			})
			if err != nil {
				return err
			}
			cands = append(cands, got...)
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	// One candidate that cannot be resumed (its branch gone, GitHub failing for it) does not
	// hold up the others.
	var errs []error
	for _, c := range cands {
		if c.reason == "changes" && c.ended != nil {
			// After a round: the label is the owner's again only if GitHub's last change of it
			// came after that round ended (a snapshot older than the removal shows it too).
			last, err := d.GitHub.LastLabelChange(ctx, github.Repo(c.repo), c.issue, "changes-requested")
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !last.After(*c.ended) {
				continue
			}
		}
		started, err := d.resume(ctx, provider, w, c)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s#%d: %w", c.repo, c.issue, err))
			continue
		}
		if started {
			return true, errors.Join(errs...)
		}
	}
	return false, errors.Join(errs...)
}

func (d *Dispatcher) resume(ctx context.Context, provider string, w Worker, c candidate) (bool, error) {
	head, err := d.GitHub.BranchHead(ctx, github.Repo(c.repo), c.branch)
	if err != nil {
		return false, err
	}
	if head.SHA == "" {
		return false, fmt.Errorf("the branch %s of %s#%d is gone", c.branch, c.repo, c.issue)
	}
	var review []github.Feedback
	if c.reason == "changes" {
		feedback, err := d.GitHub.PullFeedback(ctx, github.Repo(c.repo), c.pull)
		if err != nil {
			return false, err
		}
		review = d.ownersOnly(feedback)
	}
	var failures *string // the failed checks as JSON, for a checks round's prompt; null otherwise
	if c.reason == "checks" {
		// The evidence may be minutes old: the pull request still open, and its head's checks
		// still failing (a rerun may have passed meanwhile), or no round.
		pr, err := d.GitHub.GetPull(ctx, github.Repo(c.repo), c.pull)
		if err != nil {
			return false, err
		}
		if pr.State != "open" || pr.MergedAt != nil {
			return false, nil // the claim's end follows from the pull request's (prflow)
		}
		state, err := d.GitHub.CheckState(ctx, github.Repo(c.repo), head.SHA)
		if err != nil {
			return false, err
		}
		if state == github.ChecksPending {
			return false, nil // a rerun: wait for its result
		}
		if state != github.ChecksFailure {
			return false, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `update claims set checks_red_at = null, checks_red_head = null, checks_checked_at = now(),
					fix_skipped = case when $2 then 'checks' else fix_skipped end
					 where id = $1::uuid and closed_at is null`, c.claim, state == github.ChecksSuccess)
				return err
			})
		}
		found, err := d.GitHub.CheckFailures(ctx, github.Repo(c.repo), head.SHA)
		if err != nil {
			return false, err
		}
		b, err := json.Marshal(nonNilFailures(found))
		if err != nil {
			return false, err
		}
		s := string(b)
		failures = &s
	}
	query := map[string]string{"changes": resumable, "conflict": conflicted, "checks": checksRed, "merge": mergePending}[c.reason]
	var mergeBase string
	if c.reason == "conflict" || c.reason == "merge" {
		// The evidence may be old here too: a push since (a maintainer's merge of the base) leaves
		// it standing while GitHub has not computed the answer yet.
		state, pr, err := d.GitHub.PullMergeState(ctx, github.Repo(c.repo), c.pull)
		if err != nil {
			return false, err
		}
		switch {
		case c.reason == "merge":
			// A queued request may have waited while the pull request was retargeted.
			if state != github.MergeClean || pr.Head.SHA != head.SHA || pr.Base.Ref == "" {
				return false, nil
			}
			mergeBase = pr.Base.Ref
		case state == github.MergeUnknown || state == github.MergeClosed:
			return false, nil // wait for GitHub's answer; a closed pull request ends the claim (prflow)
		case state == github.MergeClean:
			return false, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `update claims set conflict_at = null, conflict_seen_at = null, conflict_checked_at = now(),
					fix_skipped = 'conflict' where id = $1::uuid and closed_at is null and fix_base_sha is null`, c.claim)
				return err
			})
		}
	}
	started := false
	err = d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Still a candidate, under the claim's lock (the claim, then the session).
		if _, err := tx.Exec(ctx, `select 1 from claims where id = $1::uuid for update`, c.claim); err != nil {
			return err
		}
		if _, err := scanCandidate(tx.QueryRow(ctx, `select * from (`+query+` and c.id = $3::uuid) x`,
			w.Agent, outbox.KindLabel, c.claim)); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if c.reason == "changes" {
			if skip, err := reviews.SkipSettled(ctx, tx, c.repo, c.pull); err != nil || skip {
				return err
			}
		}
		if c.reason == "merge" {
			var same bool
			if err := tx.QueryRow(ctx, `select merge_requested_head = $2 from claims where id = $1::uuid`, c.claim, head.SHA).Scan(&same); err != nil || !same {
				return err
			}
			if clean, err := reviews.CleanHead(ctx, tx, c.repo, c.pull, head.SHA, mergeBase); err != nil || !clean {
				return err
			}
		}
		if c.reason == "checks" { // red on the head just read, not an older one
			var same bool
			if err := tx.QueryRow(ctx, `select coalesce(checks_red_head = $2, false) from claims where id = $1::uuid`,
				c.claim, head.SHA).Scan(&same); err != nil || !same {
				return err
			}
		}
		if b := d.Claims.Budget; b != nil {
			dec, err := b.Decide(ctx, tx, provider)
			if err != nil {
				return err
			}
			if !dec.Routine {
				d.log().Debug("dispatch: no budget to fix a review", "provider", provider, "why", dec.Reason)
				return nil
			}
		}
		if ok, err := d.roomIn(ctx, tx, provider, c.repo, false); err != nil || !ok {
			return err
		}
		// Never beside work that started meanwhile and that its Touches overlap: it waits.
		if ok, err := d.clearOf(ctx, tx, c.claim, false); err != nil || !ok {
			return err
		}
		var sid string
		if err := tx.QueryRow(ctx, `insert into sessions (agent, provider, started_by, state, last_seen_at)
			values ($1, $2, 'dispatcher', 'starting', now()) returning id::text`, w.Agent, provider).Scan(&sid); err != nil {
			return err
		}
		// A changes round restarts the changes rounds' record; a conflict round keeps its own
		// (conflict_round_ended_at), so neither hides the other's work.
		if _, err := tx.Exec(ctx, `update claims set session_id = $2::uuid, fix_base_sha = $3, fix_reason = $4,
			merge_attempted_head = case when $4 in ('merge', 'conflict') then merge_requested_head else merge_attempted_head end,
			fix_pushed_at = case when $4 = 'changes' then null else fix_pushed_at end,
			fix_abandoned_at = case when $4 = 'changes' then null else fix_abandoned_at end,
			fix_owed = fix_owed and $4 <> 'changes',
			checks_rounds = checks_rounds + case when $4 = 'checks' then 1 else 0 end,
			checks_failures = case when $4 = 'checks' then $5::jsonb else checks_failures end,
			fix_tokens_from = coalesce(tokens, 0), fix_skipped = null, last_activity_at = now()
			 where id = $1::uuid`, c.claim, sid, head.SHA, c.reason, failures); err != nil {
			return err
		}
		started = true
		return d.queueStart(ctx, tx, sid, review)
	})
	return started, err
}

// ownersOnly keeps the owner's own words: anyone who can comment on the pull request could
// otherwise write the worker's instructions.
func (d *Dispatcher) ownersOnly(all []github.Feedback) []github.Feedback {
	owner := d.Claims.Board.Login
	var out []github.Feedback
	for _, f := range all {
		if owner != "" && strings.EqualFold(f.Author, owner) {
			// Without the notes to the reviewer; a comment that was only such notes is left out.
			if f.Body = commands.WithoutReviewerNotes(f.Body); f.Body != "" || f.State != "" {
				out = append(out, f)
			}
		}
	}
	return out
}

// unanswered is true while a blocking finding of the claim's pull request waits for the worker's
// answer: open with none, or its dispute overruled (it must now be fixed).
const unanswered = `exists (select 1 from review_findings u where u.repo = claims.repo and u.pull = claims.pull_number
	and u.severity = 'blocking' and u.state = 'open'
	and ` + reviews.UnansweredSQL + `)`

// turnOverSQL is true for a session (row s) whose turn ended $1 seconds ago or more: it is idle,
// or waits on background work.
const turnOverSQL = `s.activity in ('idle', 'waiting') and s.activity_at < now() - make_interval(secs => $1)`

// fixesPushed ends fix rounds. A conflict or checks round ends once its session has pushed: the
// branch's head is a commit made after that session started. A changes round is judged when its
// session is gone, as until then a push can be undone and a dispute overruled, or once its turn
// has ended for EndAfter (idle, or waiting on background work that may never end). It succeeds,
// and `changes-requested` is removed, with such a head and, for the review stage's request, every
// blocking finding answered. A session still alive abandons nothing here: the round stays under way,
// and the claim says why (FixHolds). A
// round whose session is gone without success is abandoned (after the owner's /review its request
// is dropped too, and the head is reviewed as it is). Runs with the dispatcher off too.
func (d *Dispatcher) fixesPushed(ctx context.Context) error {
	type fix struct {
		claim, session, repo, branch, base, reason string
		since                                      *time.Time // when the fix session started (its start done)
		gone                                       bool
		quiet                                      bool // its turn ended EndAfter ago or more
	}
	var fixes []fix
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select c.id::text, coalesce(c.session_id::text, ''), c.repo, c.branch, c.fix_base_sha, coalesce(c.fix_reason, 'changes'),
			       (select x.done_at from dispatches x where x.session_id = c.session_id and x.kind = 'start' and x.state = 'done'),
			       coalesce((select s.gone_at is not null from sessions s where s.id = c.session_id), true),
			       coalesce((select `+turnOverSQL+` from sessions s where s.id = c.session_id), false)
			  from claims c where c.closed_at is null and c.state = 'review' and c.fix_base_sha is not null`,
			d.endAfter().Seconds())
		if err != nil {
			return err
		}
		fixes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (fix, error) {
			var f fix
			return f, r.Scan(&f.claim, &f.session, &f.repo, &f.branch, &f.base, &f.reason, &f.since, &f.gone, &f.quiet)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	// why is what a changes round records on the claim (fix_waiting).
	abandon := func(f fix, why string) error { // started: its session ran (a checks round that never did gives its round back)
		return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var pull *int
			err := tx.QueryRow(ctx, `update claims set fix_base_sha = null, fix_reason = null, fix_tokens_from = null,
				fix_abandoned_at = case when $3 in ('conflict', 'checks', 'merge') then fix_abandoned_at else now() end,
				-- nothing waits for a request withdrawn while the round ran
				fix_waiting = case when $3 in ('conflict', 'checks', 'merge') or not changes_requested then fix_waiting else $5 end,
				conflict_round_ended_at = case when $3 = 'conflict' then now() else conflict_round_ended_at end,
				-- a checks round whose session never started is not a round: its count is given back and
				-- its end not recorded, so the same red may start one again
				checks_round_ended_at = case when $3 = 'checks' and not $4 then now() else checks_round_ended_at end,
				checks_rounds = checks_rounds - case when $3 = 'checks' and $4 then 1 else 0 end
				 where id = $1::uuid and fix_base_sha = $2 and closed_at is null returning pull_number`, f.claim, f.base, f.reason, f.since == nil, why).Scan(&pull)
			if errors.Is(err, pgx.ErrNoRows) || pull == nil {
				return nil
			}
			if err != nil {
				return err
			}
			if f.reason == "merge" {
				if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: f.repo, Issue: *pull,
					Key:     fmt.Sprintf("merge-base:%s#%d:%s:failed", f.repo, *pull, f.base),
					Payload: outbox.Comment{Body: "The merge-of-base round ended without an updated head. It will not be retried automatically on this head; landing remains blocked."}}); err != nil {
					return err
				}
			}
			// The owner's /review is answered by a round that ran. One that never started keeps its
			// request: a failed start is no reason to review the unchanged head.
			if f.reason == "changes" && f.since != nil {
				if err := reviews.FixRoundAbandoned(ctx, tx, f.repo, *pull); err != nil {
					return err
				}
			}
			// Decisions on the review's findings that came while the worker was fixing.
			return reviews.Reconcile(ctx, tx, f.repo, *pull, false) // never resumes: that would loop
		})
	}
	for _, f := range fixes {
		if f.since == nil {
			if f.gone { // its start failed or was cancelled: nothing ran
				errs = append(errs, abandon(f, "unstarted"))
			}
			continue
		}
		if f.reason == "changes" && !f.gone && !f.quiet {
			continue
		}
		head, err := d.GitHub.BranchHead(ctx, github.Repo(f.repo), f.branch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// A new head made before the session started (a force-push back to an older commit) is
		// not its fix. (A minute's slack for the clocks of GitHub and this machine.)
		if head.SHA == "" || head.SHA == f.base || head.CommittedAt.Before(f.since.Add(-time.Minute)) {
			if f.gone {
				errs = append(errs, abandon(f, "unpushed"))
			}
			continue
		}
		if f.reason == "conflict" || f.reason == "checks" || f.reason == "merge" {
			// Pushed: GitHub is asked again at once. Clean clears conflict_at; still conflicting keeps
			// it (older than this push), so no new round starts and the notice says so. The checks
			// are read again on the new head, where red is new evidence (a new round, within the
			// limit).
			errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `update claims set fix_base_sha = null, fix_reason = null,
					conflict_round_ended_at = case when $3 = 'conflict' then now() else conflict_round_ended_at end,
					checks_round_ended_at = case when $3 = 'checks' then now() else checks_round_ended_at end,
					fix_tokens_from = null, conflict_checked_at = null, conflict_seen_at = null,
					checks_checked_at = null, checks_red_at = null, checks_red_head = null, last_activity_at = now()
					 where id = $1::uuid and fix_base_sha = $2 and closed_at is null`, f.claim, f.base, f.reason)
				return err
			}))
			continue
		}
		answered := true
		err = d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			// The session may have taken its turn up again while the head was read. Its row stays
			// locked until the round is answered, so a report that it is busy waits for this.
			// Claim first, then session: heartbeat's order.
			if !f.gone {
				if _, err := tx.Exec(ctx, `select 1 from claims where id = $1::uuid for update`, f.claim); err != nil {
					return err
				}
				var over bool
				err := tx.QueryRow(ctx, `select coalesce(`+turnOverSQL+`, false) from sessions s where s.id = $2::uuid for update`,
					d.endAfter().Seconds(), f.session).Scan(&over)
				if errors.Is(err, pgx.ErrNoRows) || err == nil && !over {
					return nil
				}
				if err != nil {
					return err
				}
			}
			var err error
			answered, err = answerFix(ctx, tx, f.claim, f.repo, &f.base)
			return err
		})
		errs = append(errs, err)
		if err == nil && !answered && f.gone {
			errs = append(errs, abandon(f, "unanswered"))
		}
	}
	return errors.Join(errs...)
}

// answerFix takes the branch's head as a changes round's push: the round ends as pushed, the
// review stage's request is answered and `changes-requested` is removed. base is the head the
// round began at; nil for a round already abandoned as unpushed (a maintainer pushed its
// commit later). It reports false, changing nothing, when the claim moved on, no such round is
// there, or the review stage's request is unmet: a blocking finding still waits for an answer.
func answerFix(ctx context.Context, tx pgx.Tx, claim, repo string, base *string) (bool, error) {
	var issue int
	// A push may have resolved a conflict too: its evidence is cleared and GitHub asked again.
	err := tx.QueryRow(ctx, `update claims set fix_base_sha = null, fix_reason = null, fix_pushed_at = now(), changes_requested = false,
		conflict_seen_at = null, conflict_checked_at = null, checks_checked_at = null, checks_red_at = null, checks_red_head = null,
		fix_tokens_from = null, fix_waiting = null, fix_owed = false, last_activity_at = now()
		 where id = $1::uuid and fix_base_sha is not distinct from $2 and closed_at is null
		   and ($2::text is not null or (changes_requested and fix_abandoned_at is not null))
		   -- the owner's own request is met by the push; findings still unanswered are the next review's
		   and (not `+unanswered+` or not exists (select 1 from review_loops l where l.repo = claims.repo
		        and l.pull = claims.pull_number and l.requested_at is not null))
		 returning issue`,
		claim, base).Scan(&issue)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The review stage's request, if it was one, is answered by this push.
	if _, err := tx.Exec(ctx, `update review_loops set requested_at = null, requested_seen = false, requested_by = null where repo = $1
		and pull = (select pull_number from claims where id = $2::uuid)`, repo, claim); err != nil {
		return false, err
	}
	return true, outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue,
		Payload: outbox.Label{Name: "changes-requested", Present: false}})
}

// handoffsPushed ends the wait of a fix round's hand-off (see claims.Handoff) once the branch
// contains the handed-off commit (its head is that commit or descends from it): a maintainer pushed it. When that round was abandoned as
// unpushed (its session ended before the push was possible), the head is taken as the round's
// push, as if the worker had pushed it: the round ends as pushed and the review runs.
// A round still under way is left to fixesPushed. Runs with the dispatcher off too.
func (d *Dispatcher) handoffsPushed(ctx context.Context) error {
	type waiting struct{ claim, repo, branch, sha string }
	var ws []waiting
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select id::text, repo, coalesce(branch, ''), handoff_sha from claims
			 where closed_at is null and handoff_waiting and fix_base_sha is null and pull_number is not null`)
		if err != nil {
			return err
		}
		ws, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (waiting, error) {
			var w waiting
			return w, r.Scan(&w.claim, &w.repo, &w.branch, &w.sha)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, w := range ws {
		head, err := d.GitHub.BranchHead(ctx, github.Repo(w.repo), w.branch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if head.SHA != w.sha {
			// A later commit, or a merge of the base, on top of the handed-off one ends the wait too.
			cmp, err := d.GitHub.Compare(ctx, github.Repo(w.repo), w.sha, head.SHA)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if cmp.Status != "ahead" {
				continue
			}
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `update claims set handoff_waiting = false where id = $1::uuid and handoff_sha = $2`, w.claim, w.sha); err != nil {
				return err
			}
			_, err := answerFix(ctx, tx, w.claim, w.repo, nil)
			return err
		}))
	}
	return errors.Join(errs...)
}

// releaseAnswered takes back the review stage's changes request where the branch has a head no
// review has seen and either every open blocking finding is answered fixed (a ruling asked again
// and another settled it, or a fix round ended with nothing to push) or a fix round ended
// unpushed (see reviews.ReleaseAnswered). Before any fix round is started; runs with the dispatcher off too.
func (d *Dispatcher) releaseAnswered(ctx context.Context) error {
	type answered struct {
		repo, branch, lastHead string
		pull                   int
	}
	var list []answered
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select c.repo, c.branch, coalesce(l.last_head, ''), c.pull_number
			  from claims c join review_loops l on l.repo = c.repo and l.pull = c.pull_number
			 where coalesce(c.branch, '') <> '' and ((`+reviews.AnsweredSQL+`) or (`+reviews.UnpushedSQL+`))
			   and `+store.WriteAllowedSQL("c.repo", "c.issue"))
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (answered, error) {
			var a answered
			return a, r.Scan(&a.repo, &a.branch, &a.lastHead, &a.pull)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		head, err := d.GitHub.BranchHead(ctx, github.Repo(a.repo), a.branch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if head.SHA == "" || head.SHA == a.lastHead {
			continue
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return reviews.ReleaseAnswered(ctx, tx, a.repo, a.pull, head.SHA)
		}))
	}
	return errors.Join(errs...)
}

// nonNilFailures is failures, or an empty list for none (stored as [], not null).
func nonNilFailures(f []github.CheckFailure) []github.CheckFailure {
	if f == nil {
		return []github.CheckFailure{}
	}
	return f
}
