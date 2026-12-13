package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// A pull request that goes into conflict with its base after another merge. The
// dispatcher asks GitHub, at most every conflictCheckEvery per claim, whether each open claim's
// pull request in review conflicts, and records when a conflict was first seen. Such a claim is
// resumed like changes requested (review.go): the same agent, its worktree and branch, with a
// prompt to merge the base and resolve the conflicts. A round ends when the branch moves (the
// pull request is then asked again) or its session ends without that (abandoned). A conflict
// seen before the last round ended does not start another; it is announced instead, as is any
// conflict that stays for conflictNoticeAfter (the switch off, no budget, a failed round).
const (
	conflictCheckEvery  = 5 * time.Minute
	conflictNoticeAfter = 30 * time.Minute
)

// conflicted selects the conflict rounds to start: like resumable, but for a conflict first seen
// after the claim's last conflict round ended, and no changes requested (that round goes first;
// its prompt says to merge the base when the pull request conflicts, and a conflict still there
// after it gets its own round). $2 is resumable's outbox kind, unused here, so both take the
// same arguments.
var conflicted = `
	select c.id::text, c.repo, c.issue, c.branch, c.pull_number, null::timestamptz
	  from claims c join sessions s on s.id = c.session_id
	 where c.agent = $1 and c.closed_at is null and c.state = 'review' and not c.changes_requested
	   and c.conflict_at is not null and $2::text is not null
	   and c.conflict_at > coalesce(c.conflict_round_ended_at, '-infinity')
	   and c.conflict_seen_at is not null -- GitHub said so since the last push of any round
	   and c.pull_number is not null and coalesce(c.branch, '') <> '' and c.fix_base_sha is null
	   and s.started_by = 'dispatcher' and s.gone_at is not null
	   -- not while its independent review runs: the merge would supersede what it reads
	   and not exists (select 1 from reviews v where v.kind = 'review' and v.repo = c.repo and v.pull = c.pull_number
	                     and v.state = 'running')
	   and ` + store.WriteAllowedSQL("c.repo", "c.issue")

// checkConflicts asks GitHub about the pull requests of open claims in review whose sessions are
// gone and that no round is fixing, each at most every conflictCheckEvery. Runs with the
// dispatcher off too: the notice needs it.
func (d *Dispatcher) checkConflicts(ctx context.Context) error {
	type due struct {
		claim, repo, reviewed string
		pull                  int
	}
	var dues []due
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.id::text, c.repo, c.pull_number, coalesce(l.last_head, '')
			  from claims c join sessions s on s.id = c.session_id
			  left join review_loops l on l.repo = c.repo and l.pull = c.pull_number
			    and not c.changes_requested and not l.review_current and l.stuck_at is null
			    and l.last_head is distinct from c.merge_requested_head
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null and c.fix_base_sha is null
			   and s.gone_at is not null
			   and (c.conflict_checked_at is null or c.conflict_checked_at < now() - make_interval(secs => $1))
			   and `+store.WriteAllowedSQL("c.repo", "c.issue")+`
			 order by c.conflict_checked_at nulls first limit 20`, conflictCheckEvery.Seconds())
		if err != nil {
			return err
		}
		dues, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
			var x due
			return x, r.Scan(&x.claim, &x.repo, &x.pull, &x.reviewed)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, x := range dues {
		state, pr, err := d.GitHub.PullMergeState(ctx, github.Repo(x.repo), x.pull)
		if err != nil {
			// Asked again after conflictCheckEvery, like any other: a failing one neither hammers
			// GitHub nor holds up the rest.
			errs = append(errs, fmt.Errorf("%s pull %d: %w", x.repo, x.pull, err))
			state = github.MergeUnknown
		}
		err = d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			// A conflict gone before a round took it up (not one a round dealt with, whose push
			// cleared conflict_seen_at) is a round skipped.
			_, err := tx.Exec(ctx, `update claims set conflict_checked_at = now(),
				fix_skipped = case when $2 = 'clean' and conflict_seen_at is not null
				                    and conflict_at > coalesce(conflict_round_ended_at, '-infinity') then 'conflict' else fix_skipped end,
				conflict_at = case $2 when 'conflict' then coalesce(conflict_at, now()) when 'clean' then null
				                      when 'closed' then null else conflict_at end,
				conflict_seen_at = case $2 when 'conflict' then now() when 'clean' then null when 'closed' then null
				                           else conflict_seen_at end
				 where id = $1::uuid and closed_at is null`, x.claim, string(state))
			return err
		})
		if err == nil && state == github.MergeClean && d.MergeBase[strings.ToLower(x.repo)] &&
			x.reviewed != "" && pr.Head.SHA == x.reviewed && pr.Base.Ref != "" {
			err = d.checkBase(ctx, x.repo, x.pull, pr.Head.SHA, pr.Base.Ref)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s pull %d: %w", x.repo, x.pull, err))
		}
	}
	return errors.Join(errs...)
}

// checkBase compares commits even when branch protection masks a missing base
// as "blocked". Only a review against this same base can earn a merge-only review.
func (d *Dispatcher) checkBase(ctx context.Context, repo string, pull int, head, base string) error {
	comparison, err := d.GitHub.Compare(ctx, github.Repo(repo), base, head)
	if err != nil {
		return err
	}
	if comparison.Status != "diverged" && comparison.Status != "behind" {
		return nil
	}
	return d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		clean, err := reviews.CleanHead(ctx, tx, repo, pull, head, base)
		if err != nil || !clean {
			return err
		}
		_, err = prflow.RequestBaseMerge(ctx, tx, repo, pull, head, base)
		return err
	})
}

// mergePending handles requests from both the dispatcher and the landing gate.
// Each requested head is attempted only once.
var mergePending = `
	select c.id::text, c.repo, c.issue, c.branch, c.pull_number, null::timestamptz
	  from claims c join sessions s on s.id = c.session_id
	  join review_loops l on l.repo = c.repo and l.pull = c.pull_number
	 where c.agent = $1 and c.closed_at is null and c.state = 'review' and not c.changes_requested
	   and $2::text is not null and c.merge_requested_head = l.last_head
	   and not l.review_current and l.stuck_at is null
	   and c.merge_requested_head is distinct from c.merge_attempted_head
	   and c.conflict_seen_at is null
	   and c.pull_number is not null and coalesce(c.branch, '') <> '' and c.fix_base_sha is null
	   and s.started_by = 'dispatcher' and s.gone_at is not null
	   and not exists (select 1 from reviews v where v.repo = c.repo and v.pull = c.pull_number
	                     and v.state in ('waiting', 'running'))
	   and ` + store.WriteAllowedSQL("c.repo", "c.issue")
