package dispatch

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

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
	Weight map[string]int            // repository -> positive relative share; absent: 1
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
// every repository. only, if set, is the one repository asked about (an admission's); it is a
// parameter so that a reader never sees an admission in progress. With no provider, it ranks
// repositories for the next admission.
func (d *Dispatcher) room(ctx context.Context, tx pgx.Tx, provider, only string, review bool) ([]string, error) {
	var all int
	if err := tx.QueryRow(ctx, `select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`).Scan(&all); err != nil {
		return nil, err
	}
	if provider == "" {
		return d.repositoryOrder(ctx, tx, all)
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
		if only != "" && !strings.EqualFold(repo, only) {
			continue
		}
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

// repositoryOrder is room's machine-wide policy. A repository with no startable
// work is removed by startAll and the shares are recalculated before trying again.
// Counts include every provider and kind of session, including processes ending.
func (d *Dispatcher) repositoryOrder(ctx context.Context, tx pgx.Tx, all int) ([]string, error) {
	weights := map[string]float64{}
	for _, caps := range []map[string]map[string]int{d.Places.Repo, d.Places.Review} {
		for repo := range caps {
			repo = strings.ToLower(repo)
			if !d.placeSkipped[repo] {
				weights[repo] = 1
			}
		}
	}
	for repo, weight := range d.Places.Weight {
		repo = strings.ToLower(repo)
		if _, ok := weights[repo]; ok && weight > 0 {
			weights[repo] = float64(weight)
		}
	}
	var repos []string
	var totalWeight float64
	now := time.Now()
	for repo, weight := range weights {
		repos = append(repos, repo)
		totalWeight += weight
		if _, ok := d.placeWaiting[repo]; !ok {
			d.placeWaiting[repo] = now
		}
	}
	if all >= d.Places.Machine() || len(repos) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `select lower(`+sessionRepo+`) from sessions s
		where s.started_by = 'dispatcher' and s.gone_at is null`)
	if err != nil {
		return nil, err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	capacity := d.Places.Machine() - all
	for _, repo := range held {
		if repo != nil {
			if _, ok := weights[*repo]; ok {
				counts[*repo]++
				capacity++
			}
		}
	}
	// Whole-place rounding can starve a repository whose share is below one.
	// Fractional shares keep service credit across admissions, so rounding does not
	// repeatedly favor the same repository. Credit
	// changes after a successful start, never after a probe or a full-machine round.
	d.placeShare = nil
	for _, weight := range weights {
		if share := float64(capacity) * weight / totalWeight; share != math.Trunc(share) {
			d.placeShare = map[string]float64{}
			for repo, weight := range weights {
				d.placeShare[repo] = weight / totalWeight
			}
			break
		}
	}
	if d.placeShare == nil {
		clear(d.placeCredit)
	}
	slices.SortFunc(repos, func(a, b string) int {
		da := float64(capacity)*weights[a]/totalWeight - float64(counts[a]) + d.placeCredit[a]
		db := float64(capacity)*weights[b]/totalWeight - float64(counts[b]) + d.placeCredit[b]
		if order := cmp.Compare(db, da); order != 0 {
			return order
		}
		if order := d.placeWaiting[a].Compare(d.placeWaiting[b]); order != 0 {
			return order
		}
		return strings.Compare(a, b)
	})
	return repos, nil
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
	repos, err := d.room(ctx, tx, provider, repo, review)
	return slices.ContainsFunc(repos, func(r string) bool { return strings.EqualFold(r, repo) }), err
}

// clearOf says whether a held claim may run again (a fix round, paused work resumed): its issue's
// Touches overlap no other claim's in its repository, counted as claims.Blockers does with inReview.
func (d *Dispatcher) clearOf(ctx context.Context, tx pgx.Tx, claim string, inReview bool) (bool, error) {
	var repo, body string
	if err := tx.QueryRow(ctx, `select c.repo, coalesce(i.body, '') from claims c
		  left join issues i on i.repo = c.repo and i.number = c.issue where c.id = $1::uuid`, claim).Scan(&repo, &body); err != nil {
		return false, err
	}
	blockers, err := claims.Blockers(ctx, tx, repo, body, claim, inReview, false)
	return len(blockers) == 0, err
}

// within is claim_next's limit for a new session of the provider: the repositories with room
// (none: nothing starts), and no issue whose Touches overlap an open claim's.
func (d *Dispatcher) within(ctx context.Context, tx pgx.Tx, provider, only string) (*claims.Within, error) {
	repos, err := d.room(ctx, tx, provider, only, false)
	if err != nil {
		return nil, err
	}
	return &claims.Within{Repos: repos}, nil
}
