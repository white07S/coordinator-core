package reviews

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/store"
)

// GateReads is what the gate reads from GitHub (github.Client).
type GateReads interface {
	GetPull(ctx context.Context, repo github.Repo, number int) (github.Pull, error)
	CheckState(ctx context.Context, repo github.Repo, sha string) (github.Checks, error)
	PullFiles(ctx context.Context, repo github.Repo, pr int) ([]string, error)
}

// Check is one condition of the merge gate.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Head   string `json:"head,omitempty"` // CheckGreen: the commit the gate was read on
}

// CheckGreen names the gate's condition on the head's checks.
const CheckGreen = "checks green"

// Gate is a maintainer's merge gate for a worker's pull request: its checks green
// on the current head; a posted review of exactly that head by the other provider than the
// author's, clean or with every blocking finding settled since; every blocking finding of the
// pull request fixed, dropped (by evidence or the arbiter) or decided by the owner; its review
// loop not stopped; no changes still requested; and no change under .github/. Layer, scope and secrets are the review's
// checklist. All must hold.
func Gate(ctx context.Context, s *store.Store, gh GateReads, repo string, pull int) ([]Check, error) {
	pr, err := gh.GetPull(ctx, github.Repo(repo), pull)
	if err != nil {
		return nil, err
	}
	head := pr.Head.SHA
	out := []Check{{Name: "open", OK: pr.State == "open" && pr.MergedAt == nil, Detail: "state " + pr.State}}
	checks, err := gh.CheckState(ctx, github.Repo(repo), head)
	if err != nil {
		return nil, err
	}
	out = append(out, Check{Name: CheckGreen, Head: head, OK: checks == github.ChecksSuccess, Detail: fmt.Sprintf("%s on %s", checks, short(head))})

	var verdict, author, reviewer, model, session, state string
	err = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select coalesce(verdict, ''), author_provider, reviewer_provider, coalesce(model, ''),
			       coalesce(session_id::text, ''), state
			  from reviews where kind = 'review' and repo = $1 and pull = $2 and head_sha = $3 and state <> 'superseded'
			 order by created_at desc limit 1`, repo, pull, head).
			Scan(&verdict, &author, &reviewer, &model, &session, &state)
	})
	var open []string
	if err == nil || errors.Is(err, pgx.ErrNoRows) {
		if qerr := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `select 'F' || n || ' ' || state || coalesce(' (' || answer || ')', '') from review_findings
				 where repo = $1 and pull = $2 and severity = 'blocking' and state in ('open', 'spec_unclear') order by n`, repo, pull)
			if err != nil {
				return err
			}
			open, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		}); qerr != nil {
			return nil, qerr
		}
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		out = append(out, Check{Name: "independent review", Detail: "no review of the current head " + short(head) + " yet"})
	case err != nil:
		return nil, err
	default:
		// The latest head's review is clean, or every blocking finding it left was settled since
		// (fixed, dropped by evidence or the arbiter, or decided by the owner).
		ok := state == "posted" && reviewer != author && (verdict == "clean" || len(open) == 0)
		detail := fmt.Sprintf("%s, verdict %q, by %s (%s, session %s) of the author's %s work", state, verdict, reviewer, model, session, author)
		if reviewer == author {
			detail += ": the same provider as the author's, which does not count"
		}
		out = append(out, Check{Name: "independent review", OK: ok, Detail: detail})
	}
	out = append(out, Check{Name: "blocking findings", OK: len(open) == 0,
		Detail: or(strings.Join(open, ", "), "every one fixed, dropped or settled by the owner")})

	var stuck bool
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select exists (select 1 from review_loops where repo = $1 and pull = $2 and stuck_at is not null)`,
			repo, pull).Scan(&stuck)
	}); err != nil {
		return nil, err
	}
	out = append(out, Check{Name: "review loop not stopped", OK: !stuck, Detail: map[bool]string{true: "its review loop stopped for the owner", false: "not stopped"}[stuck]})

	var requested bool
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select exists (select 1 from claims where repo = $1 and pull_number = $2 and closed_at is null
			and changes_requested)`, repo, pull).Scan(&requested)
	}); err != nil {
		return nil, err
	}
	out = append(out, Check{Name: "no changes requested", OK: !requested, Detail: map[bool]string{true: "changes are still requested on its issue", false: "none"}[requested]})

	files, err := gh.PullFiles(ctx, github.Repo(repo), pull)
	if err != nil {
		return nil, err
	}
	var ci []string
	for _, f := range files {
		if strings.HasPrefix(f, ".github/") {
			ci = append(ci, f)
		}
	}
	out = append(out, Check{Name: "no CI files", OK: len(ci) == 0, Detail: strings.Join(append([]string{fmt.Sprintf("%d under .github/", len(ci))}, ci...), " ")})
	return out, nil
}

// Passed says whether every check of the gate holds.
func Passed(checks []Check) bool {
	for _, c := range checks {
		if !c.OK {
			return false
		}
	}
	return len(checks) > 0
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
