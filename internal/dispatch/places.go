package dispatch

import (
	"context"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
)

// Places is how many dispatcher sessions run at once: per repository and provider (the repositories file's
// github.json, `workers`: 2 Claude and 2 Codex by default), and on the machine in all (`max_sessions`,
// the machine's capacity for builds: not a budget). The budget still decides above both: over its limit a
// provider starts nothing anywhere, and with its usage unknown one session of it in all.
type Places struct {
	Max  int                       // every dispatcher session not confirmed gone, reviewers too; 0: 6
	Repo map[string]map[string]int // repository -> provider -> sessions
}

func (p Places) max() int {
	if p.Max > 0 {
		return p.Max
	}
	return 6
}

// sessionRepo is the repository a dispatcher session works in: its claim's (the one it holds, or
// the last it held while it ends), or its review's. Null for a session not yet given work.
const sessionRepo = `coalesce(s.repo, (select r.repo from reviews r where r.id = s.review_id),
	(select c.repo from claims c where c.session_id = s.id order by c.opened_at desc limit 1))`

// room is the repositories where one more session of the provider fits: under its cap
// there, and under the machine's. Every session not confirmed gone holds a place (a process may
// still run); one not yet given work counts in every repository.
func (d *Dispatcher) room(ctx context.Context, tx pgx.Tx, provider, agent string) ([]string, error) {
	var all int
	if err := tx.QueryRow(ctx, `select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`).Scan(&all); err != nil {
		return nil, err
	}
	if all >= d.Places.max() {
		return nil, nil
	}
	// By provider, not agent: a session of a worker agent since renamed still holds its place.
	rows, err := tx.Query(ctx, `select `+sessionRepo+` from sessions s
		 where s.provider = $1 and s.started_by = 'dispatcher' and s.gone_at is null`, provider)
	if err != nil {
		return nil, err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	if err != nil {
		return nil, err
	}
	var out []string
	for repo, caps := range d.Places.Repo {
		n := 0
		for _, h := range held {
			if h == nil || strings.EqualFold(*h, repo) {
				n++
			}
		}
		if n < caps[provider] {
			out = append(out, repo)
		}
	}
	slices.Sort(out)
	return out, nil
}

// lower is the repositories' names in lower case (GitHub's names are case-insensitive).
func lower(repos []string) []string {
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = strings.ToLower(r)
	}
	return out
}

// roomIn says whether one more session of the agent's provider fits in the repository.
func (d *Dispatcher) roomIn(ctx context.Context, tx pgx.Tx, provider, agent, repo string) (bool, error) {
	repos, err := d.room(ctx, tx, provider, agent)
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
func (d *Dispatcher) within(ctx context.Context, tx pgx.Tx, provider, agent string) (*claims.Within, error) {
	repos, err := d.room(ctx, tx, provider, agent)
	if err != nil {
		return nil, err
	}
	return &claims.Within{Repos: repos}, nil
}
