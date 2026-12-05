package claims

import (
	"context"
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
// is told, and the dispatcher's notice asks a maintainer to push (`coordinator handoff-push`). Refused for a
// claim that is not the caller's (fence), and for a commit whose files (the worker's `git diff
// --name-only` against the base) touch no workflow: those the worker pushes itself. A maintainer's
// push checks the files again in git before it pushes.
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
			var handed bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from claims where id::text = $1 and agent = $2 and fence = $3
				and closed_at is null and handoff_at is not null)`, claimID, agent, fence).Scan(&handed); err != nil {
				return err
			}
			if handed {
				return fmt.Errorf("%w: this claim is handed off already; a maintainer pushes it", ErrHandoff)
			}
			if _, err := s.fenced(ctx, tx, agent, claimID, fence); err != nil {
				return err
			}
			var repo, branch, node string
			var issue int
			if err := tx.QueryRow(ctx, `select c.repo, c.issue, coalesce(c.branch, ''), coalesce(i.node_id, '')
				  from claims c left join issues i on i.repo = c.repo and i.number = c.issue and not i.is_pr
				 where c.id = $1::uuid`, claimID).Scan(&repo, &issue, &branch, &node); err != nil {
				return err
			}
			// A pull request from the branch is already open: a maintainer's would be a second one, and
			// the hand-off's commit could go unseen. The worker says so in its pull request instead.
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

// handoffComment says a commit waits for a maintainer's push.
func (s *Service) handoffComment(repo, agent, sha, branch string) string {
	if s.IsPublic(repo) {
		return fmt.Sprintf("Commit %s on the branch `%s` changes %s: a maintainer pushes it and opens the pull request.",
			sha[:12], branch, strings.TrimSuffix(Workflows, "/"))
	}
	return fmt.Sprintf("%s committed %s on the branch `%s`. It changes %s, which the worker token may not push: a "+
		"maintainer pushes it and opens the pull request.", agent, sha[:12], branch, strings.TrimSuffix(Workflows, "/"))
}
