package claims

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/requests"
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Workflows is the folder whose files the worker token may not push (it has no workflow
// scope).
const Workflows = ".github/workflows/"

// TouchesWorkflows says whether one of the paths is under .github/workflows.
func TouchesWorkflows(files []string) bool {
	for _, f := range files {
		if strings.HasPrefix(strings.TrimPrefix(f, "./"), Workflows) {
			return true
		}
	}
	return false
}

// Handoff hands a working claim's committed branch to a maintainer for the push: GitHub refuses
// the worker token a change to .github/workflows. The claim goes to review with no lease and no
// pull request (its session ends, its worktree and branch stay), keeping the commit; the issue
// is told, and the dispatcher's notice asks a maintainer to push (`coordinator handoff-push`).
//
// A fix round's session (the claim is in review, with a pull request) hands off the same way: the
// claim keeps the commit and waits for the push to the pull request's branch (handoff_waiting),
// and the pull request is told. Either is refused for a claim that is not the caller's (fence),
// for one waiting for a push already, and for a commit whose files (the worker's `git diff
// --name-only` against the base) touch no workflow: those the worker pushes itself. A
// maintainer's push checks the files again in git before it pushes.
func (s *Service) Handoff(ctx context.Context, agent, claimID string, fence int64, requestID, sha string, files []string) error {
	if !commitSHA.MatchString(sha) {
		return fmt.Errorf("%w: commit must be the full 40-character sha of the branch's head", ErrHandoff)
	}
	if !TouchesWorkflows(files) {
		return fmt.Errorf("%w: none of the files is under %s; push the branch and open the pull request yourself", ErrHandoff, Workflows)
	}
	var done struct{}
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return requests.Once(ctx, tx, requestID, agent, "handoff_push", fmt.Sprint(claimID, fence, sha, files), &done, func() error {
			var waiting bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from claims where id::text = $1 and agent = $2 and fence = $3
				and closed_at is null and ((handoff_at is not null and pull_number is null) or handoff_waiting))`,
				claimID, agent, fence).Scan(&waiting); err != nil {
				return err
			}
			if waiting {
				return fmt.Errorf("%w: this claim is handed off already; a maintainer pushes it", ErrHandoff)
			}
			var pull int
			if err := tx.QueryRow(ctx, `select coalesce(c.pull_number, 0) from claims c join sessions x on x.id = c.session_id
				 where c.id::text = $1 and c.agent = $2 and c.fence = $3 and c.closed_at is null and c.state = 'review'
				   and c.fix_base_sha is not null and c.paused_at is null
				   and x.state in ('starting', 'running') and x.ended_at is null and x.gone_at is null
				   for update of c`, claimID, agent, fence).Scan(&pull); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if pull == 0 {
				if _, err := s.fenced(ctx, tx, agent, claimID, fence); err != nil {
					return err
				}
			}
			var repo, branch, node string
			var issue int
			if err := tx.QueryRow(ctx, `select c.repo, c.issue, coalesce(c.branch, ''), coalesce(i.node_id, '')
				  from claims c left join issues i on i.repo = c.repo and i.number = c.issue and not i.is_pr
				 where c.id = $1::uuid`, claimID).Scan(&repo, &issue, &branch, &node); err != nil {
				return err
			}
			if pull != 0 {
				if _, err := tx.Exec(ctx, `update claims set handoff_sha = $2, handoff_waiting = true, last_activity_at = now()
					 where id = $1::uuid`, claimID, sha); err != nil {
					return err
				}
				return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Key: "claim:" + claimID + ":handoff:" + sha,
					Payload: outbox.Comment{Body: s.handoffFixComment(repo, agent, sha, branch)}})
			}
			// A pull request from the branch is already open: a maintainer's would be a second one, and
			// the hand-off's commit could go unseen. (A fix round's session is the way to hand one over.)
			var open int
			if err := tx.QueryRow(ctx, `select coalesce(min(number), 0) from pull_requests where repo = $1 and head_ref = $2 and state = 'open'`,
				repo, branch).Scan(&open); err != nil {
				return err
			}
			if open != 0 {
				return fmt.Errorf("%w: your branch already has pull request #%d; say in it that its last commit waits for the owner's push", ErrHandoff, open)
			}
			if _, err := tx.Exec(ctx, `update claims set state = 'review', lease_until = null, handoff_sha = $2,
				handoff_at = now(), last_activity_at = now() where id = $1::uuid`, claimID, sha); err != nil {
				return err
			}
			writes := []outbox.Write{{Repo: repo, Issue: issue, Key: "claim:" + claimID + ":handoff",
				Payload: outbox.Comment{Body: s.handoffComment(repo, agent, sha, branch)}}}
			if node != "" {
				w, err := s.statusWrite(repo, issue, node, "In Review")
				if err != nil {
					return err
				}
				writes = append(writes, w)
			}
			return outbox.Enqueue(ctx, tx, writes...)
		})
	})
}

// handoffFixComment says, on the pull request, that a fix round's commit waits for a maintainer's
// push to its branch.
func (s *Service) handoffFixComment(repo, agent, sha, branch string) string {
	if s.IsPublic(repo) {
		return fmt.Sprintf("Commit %s of this round changes %s: a maintainer pushes it to the branch `%s`.",
			sha[:12], strings.TrimSuffix(Workflows, "/"), branch)
	}
	return fmt.Sprintf("%s committed %s for this round. It changes %s, which the worker token may not push: a "+
		"maintainer pushes it to the branch `%s`.", agent, sha[:12], strings.TrimSuffix(Workflows, "/"), branch)
}

// handoffComment says a commit waits for a maintainer's push.
func (s *Service) handoffComment(repo, agent, sha, branch string) string {
	if s.IsPublic(repo) {
		return fmt.Sprintf("Commit %s on the branch `%s` changes %s: a maintainer pushes it and opens the pull request.",
			sha[:12], branch, strings.TrimSuffix(Workflows, "/"))
	}
	return fmt.Sprintf("%s committed %s on the branch `%s`. It changes %s, which the worker token may not push: a "+
		"maintainer pushes it and opens the pull request.", agent, sha[:12], branch, strings.TrimSuffix(Workflows, "/"))
}
