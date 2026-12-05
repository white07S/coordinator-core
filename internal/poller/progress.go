package poller

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
)

// recordProgress observes non-coordinator conversation comments, including edits,
// in the event transaction. PR metadata and review lifecycle events are not work.
func recordProgress(ctx context.Context, tx pgx.Tx, e Event) error {
	if e.Kind != IssueComment || e.Comment == nil ||
		strings.Contains(e.Comment.Body, "<!-- coordinator:") || e.Comment.UpdatedAt.IsZero() {
		return nil
	}
	_, err := tx.Exec(ctx, `update claims c set last_activity_at = $3
  where c.repo = $1 and c.closed_at is null and c.state = 'working'
    and c.last_activity_at < $3 and (c.issue = $2 or exists (
      select 1 from pull_requests p where p.repo = c.repo and p.number = $2 and p.head_ref = c.branch and lower(p.head_repo) = lower(c.repo)
    ))`, string(e.Repo), e.Number, e.Comment.UpdatedAt)
	return err
}
