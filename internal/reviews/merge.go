package reviews

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
)

// CleanHead identifies a completed review with no unresolved findings, including
// findings settled after posting, as accepted by the landing gate.
// A merge-only review must start here, never from an unfinished fix round.
func CleanHead(ctx context.Context, tx pgx.Tx, repo string, pull int, head, base string) (bool, error) {
	var clean bool
	err := tx.QueryRow(ctx, `select exists (select 1 from reviews where kind = 'review' and repo = $1 and pull = $2
		and head_sha = $3 and ($4 = '' or base_ref = $4) and state = 'posted' and verdict in ('clean', 'changes'))
		and not exists (select 1 from review_findings where repo = $1 and pull = $2 and severity = 'blocking'
		and state in ('open', 'spec_unclear'))`, repo, pull, head, base).Scan(&clean)
	return clean, err
}

// BaseMerge verifies a single merge on top of the reviewed head, with its other
// parent in the current base's history. Additional topic commits, rebases, octopus
// merges and merges from unrelated branches do not receive a free review round.
func BaseMerge(ctx context.Context, gh interface {
	Compare(context.Context, github.Repo, string, string) (github.Comparison, error)
}, repo github.Repo, reviewed, head, base string) (bool, error) {
	change, err := gh.Compare(ctx, repo, reviewed, head)
	if err != nil {
		return false, err
	}
	if change.Status != "ahead" {
		return false, nil
	}
	for _, commit := range change.Commits {
		if commit.SHA != head {
			continue
		}
		if len(commit.Parents) != 2 || commit.Parents[0] != reviewed {
			return false, nil
		}
		inBase, err := gh.Compare(ctx, repo, commit.Parents[1], base)
		return err == nil && (inBase.Status == "ahead" || inBase.Status == "identical"), err
	}
	return false, nil
}
