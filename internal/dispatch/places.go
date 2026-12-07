package dispatch

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
)

// Places is how many dispatcher sessions run at once: per repository and provider, worker
// sessions (the repositories file's `workers`: 2 Claude and 2 Codex by default) and, apart from
// them, review sessions (its `reviewers`: 1 of each by default), so a repository held at 0
// workers still has its pull requests reviewed; and on the machine in all (`max_sessions`, the
// machine's capacity for builds: not a budget). The budget still decides above all of them:
// over its limit a provider starts nothing anywhere, and with its usage unknown one session of
// it in all.
type Places struct {
	Max    int                       // every dispatcher session not confirmed gone, reviewers too; 0: 6
	Repo   map[string]map[string]int // repository -> provider -> worker sessions
	Review map[string]map[string]int // repository -> provider -> review and arbiter sessions
}

// Machine is the cap on dispatcher sessions in all.
func (p Places) Machine() int {
	if p.Max > 0 {
		return p.Max
	}
	return 6
}

// sessionRepo is the repository a dispatcher session works in: its claim's (the one it holds, or
// the last it held while it ends), or its review's. Null for a session not yet given work.
const sessionRepo = `coalesce(s.repo, (select r.repo from reviews r where r.id = s.review_id),
	(select c.repo from claims c where c.session_id = s.id order by c.opened_at desc limit 1))`

// room is the repositories where one more worker session of the provider fits (review: one more
// review session): under its cap there, and under the machine's. Every session not confirmed
// gone holds a place (a process may still run): a review session one of its repository's
// reviewer places, any other a worker place; a worker session not yet given work counts in
// every repository.
func (d *Dispatcher) room(ctx context.Context, tx pgx.Tx, provider string, review bool) ([]string, error) {
	var all int
	if err := tx.QueryRow(ctx, `select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`).Scan(&all); err != nil {
		return nil, err
	}
	if all >= d.Places.Machine() {
		return nil, nil
	}
	held, err := holders(ctx, tx, provider, review)
	if err != nil {
		return nil, err
	}
	caps := d.Places.Repo
	if review {
		caps = d.Places.Review
	}
	var out []string
	for repo, c := range caps {
		if holding(held, repo) < c[provider] {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out, nil
}

// holders is the repository of each session holding one of the provider's places (review: a
// reviewer place). By provider, not agent: a session of a worker agent since renamed still holds
// its place.
func holders(ctx context.Context, tx pgx.Tx, provider string, review bool) ([]*string, error) {
	rows, err := tx.Query(ctx, `select `+sessionRepo+` from sessions s
		 where s.provider = $1 and s.started_by = 'dispatcher' and s.gone_at is null
		   and (s.review_id is not null) = $2`, provider, review)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[*string])
}

// holding counts the places held in repo; a session not yet given work holds one everywhere.
func holding(held []*string, repo string) int {
	n := 0
	for _, h := range held {
		if h == nil || strings.EqualFold(*h, repo) {
			n++
		}
	}
	return n
}

// lower is the repositories' names in lower case (GitHub's names are case-insensitive).
func lower(repos []string) []string {
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = strings.ToLower(r)
	}
	return out
}

// roomIn says whether one more session of the provider fits in the repository (review: a
// review session).
func (d *Dispatcher) roomIn(ctx context.Context, tx pgx.Tx, provider, repo string, review bool) (bool, error) {
	repos, err := d.room(ctx, tx, provider, review)
	return slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, repo) }), err
}

// clearOf says whether a held claim may run again (a fix round, paused work resumed): its issue's
// Touches overlap no other claim at work in its repository.
func (d *Dispatcher) clearOf(ctx context.Context, tx pgx.Tx, claim string) (bool, error) {
	var repo, body string
	if err := tx.QueryRow(ctx, `select c.repo, coalesce(i.body, '') from claims c
		  left join issues i on i.repo = c.repo and i.number = c.issue where c.id = $1::uuid`, claim).Scan(&repo, &body); err != nil {
		return false, err
	}
	return claims.Clear(ctx, tx, repo, body, claim)
}

// within is claim_next's limit for a new session of the provider: the repositories with room
// (none: nothing starts), and no issue beside running work its Touches overlap.
func (d *Dispatcher) within(ctx context.Context, tx pgx.Tx, provider string) (*claims.Within, error) {
	repos, err := d.room(ctx, tx, provider, false)
	if err != nil {
		return nil, err
	}
	return &claims.Within{Repos: repos}, nil
}
