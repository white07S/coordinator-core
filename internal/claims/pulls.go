package claims

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/outbox"
)

// Pull identifies a PR's closing reference. The poller event, not a worker session, is the
// actor: these methods use the caller's inbox transaction and state checks, not a fence.
type Pull struct {
	Repo                    string
	Issue, Number           int
	Branch, HeadRepo, Cause string
}

type pullClaim struct {
	id, branch string
	number     *int
}

// lockIssue serialises PR handlers; claim_next tries the same lock without waiting.
func lockIssue(ctx context.Context, tx pgx.Tx, repo string, issue int) error {
	_, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("claim-issue:%s#%d", repo, issue))
	return err
}

func (s *Service) pullClaim(ctx context.Context, tx pgx.Tx, p Pull) (*pullClaim, error) {
	if !strings.EqualFold(p.HeadRepo, p.Repo) {
		return nil, nil
	}
	if err := lockIssue(ctx, tx, p.Repo, p.Issue); err != nil {
		return nil, err
	}
	var c pullClaim
	err := tx.QueryRow(ctx, `select id::text, coalesce(branch,''), pull_number from claims
 where repo=$1 and issue=$2 and closed_at is null for update`, p.Repo, p.Issue).Scan(&c.id, &c.branch, &c.number)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &c, err
}

func (s *Service) pullStatus(ctx context.Context, tx pgx.Tx, p Pull, status string) error {
	var node string
	err := tx.QueryRow(ctx, `select node_id from issues where repo=$1 and number=$2 and not is_pr`, p.Repo, p.Issue).Scan(&node)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	w, err := s.statusWrite(p.Repo, p.Issue, node, status)
	if err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, w)
}

// OpenPull transfers a matching working claim into review, with no lease. A stale branch can
// only leave a comment on the PR conversation. An unclaimed issue is left alone.
func (s *Service) OpenPull(ctx context.Context, tx pgx.Tx, p Pull) error {
	c, err := s.pullClaim(ctx, tx, p)
	if err != nil || c == nil {
		return err
	}
	if c.branch != p.Branch || p.Branch == "" {
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: p.Repo, Issue: p.Number,
			Key: fmt.Sprintf("pr:%s:issue:%d:branch", p.Cause, p.Issue), Payload: outbox.Comment{Body: fmt.Sprintf(
				"This PR is not from the current claim's branch for #%d (%s). Left to the owner; the claim and issue status are unchanged.", p.Issue, c.branch)}})
	}
	if c.number != nil && *c.number != p.Number {
		return nil
	}
	// A claim handed off for a maintainer's push waits in review with no pull request: the
	// lead's pull request from its branch is its own.
	tag, err := tx.Exec(ctx, `update claims set state='review', lease_until=null, pull_number=$2, paused_at=null,
   changes_requested=exists(select 1 from issues where repo=$3 and number=$4 and 'changes-requested'=any(labels)),
   last_activity_at=now() where id=$1::uuid and closed_at is null
   and (state='working' or (state='review' and handoff_at is not null and pull_number is null))`, c.id, p.Number, p.Repo, p.Issue)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return s.pullStatus(ctx, tx, p, "In Review")
}

// Reopen opens again, in review of its pull request, a working claim that was released by mistake
// as an owner edit, and says so on the issue. A claim no longer closed that way, or an issue
// claimed since, is left alone.
func (s *Service) Reopen(ctx context.Context, tx pgx.Tx, claimID string, p Pull) error {
	if err := lockIssue(ctx, tx, p.Repo, p.Issue); err != nil {
		return err
	}
	// The lease is only what a working claim must have: OpenPull takes it away.
	tag, err := tx.Exec(ctx, `update claims c set closed_at=null, close_reason=null, lease_until=now()
  where c.id=$1::uuid and c.close_reason='owner-edit' and c.state='working'
    and not exists (select 1 from claims o where o.repo=c.repo and o.issue=c.issue and o.closed_at is null)`, claimID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	if err := s.OpenPull(ctx, tx, p); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: p.Repo, Issue: p.Issue, Key: "claim:" + claimID + ":reopened",
		Payload: outbox.Comment{Body: fmt.Sprintf("The claim was released by mistake: a board automation, not a person, "+
			"moved the Status to In Review. It is open again, in review of pull request #%d.", p.Number)}})
}

// MergePull closes the matching claim even if the first observed PR state is merged. The
// dispatcher consumes worktree.cleanup_requested and ends the session. Here only its assignment clears.
func (s *Service) MergePull(ctx context.Context, tx pgx.Tx, p Pull) error {
	c, err := s.pullClaim(ctx, tx, p)
	if err != nil || c == nil {
		return err
	}
	if c.branch != p.Branch || p.Branch == "" || (c.number != nil && *c.number != p.Number) {
		return nil
	}
	var agent string
	err = tx.QueryRow(ctx, `update claims set closed_at=now(), close_reason='merged', lease_until=null,
   pull_number=$2, changes_requested=false, last_activity_at=now()
   where id=$1::uuid and closed_at is null and state in ('working','review')
   returning agent`, c.id, p.Number).Scan(&agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into audit_log(actor,action,repo,issue,detail)
   select 'pr-flow','worktree.cleanup_requested',c.repo,c.issue,
    jsonb_build_object('claim_id',c.id,'session_id',c.session_id,'worktree',s.worktree,'pull_number',$2::int,'cause',$3::text)
   from claims c left join sessions s on s.id=c.session_id where c.id=$1::uuid`, c.id, p.Number, p.Cause)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update sessions set repo=null, issue=null
 where id=(select session_id from claims where id=$1::uuid)`, c.id); err != nil {
		return err
	}
	// The agent's label goes too: a PR merged into a branch other than the default leaves the issue
	// open, and it must not stay assigned to a claim that has ended.
	if err := outbox.Enqueue(ctx, tx,
		outbox.Write{Repo: p.Repo, Issue: p.Issue, Payload: outbox.Label{Name: "changes-requested", Present: false}},
		outbox.Write{Repo: p.Repo, Issue: p.Issue, Payload: outbox.Label{Name: s.OwnerLabel(p.Repo, agent), Present: false}}); err != nil {
		return err
	}
	return s.pullStatus(ctx, tx, p, "Done")
}

// ClosePull gives a matching claim back exactly as Release does, without requiring a worker's
// token. An unrelated or unclaimed PR cannot release somebody else's issue.
func (s *Service) ClosePull(ctx context.Context, tx pgx.Tx, p Pull) error {
	c, err := s.pullClaim(ctx, tx, p)
	if err != nil || c == nil {
		return err
	}
	if c.branch != p.Branch || p.Branch == "" || (c.number != nil && *c.number != p.Number) {
		return nil
	}
	if err := s.close(ctx, tx, c.id, "released", fmt.Sprintf("PR #%d closed without merging; released the claim", p.Number)); err != nil {
		return err
	}
	// The claim's PR closed: its review round is over, whatever state the claim had here (the PR
	// may have opened, had changes requested and closed between two polls), so
	// `changes-requested` goes too (DESIGN §1).
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: p.Repo, Issue: p.Issue,
		Payload: outbox.Label{Name: "changes-requested", Present: false}})
}

// ObserveChangesRequested reads only the owner's issue label on accepted mirror snapshots.
// Reviews never set the signal; an absent label clears it immediately.
func (s *Service) ObserveChangesRequested(ctx context.Context, tx pgx.Tx, repo string, numbers []int) error {
	_, err := tx.Exec(ctx, `update claims c set changes_requested=('changes-requested'=any(i.labels)), last_activity_at=now()
  from issues i where c.repo=$1 and c.issue=any($2) and i.repo=c.repo and i.number=c.issue and not i.is_pr
   and c.closed_at is null and c.state='review'
   and c.changes_requested is distinct from ('changes-requested'=any(i.labels))`, repo, numbers)
	return err
}
