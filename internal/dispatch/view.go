package dispatch

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
)

// What the dispatcher would decide, for a reader (the status page). These only read, and need no
// more of the Dispatcher than Claims, Places and Workers.

// The holds the dispatcher adds to claim_next's.
const (
	HoldTouches claims.Hold = "Touches overlap"
	HoldPaused  claims.Hold = "paused after a failed start"
	HoldPlace   claims.Hold = "no place"
)

// Queue is the issues waiting in Todo, urgent first and then in board order, each with why no
// worker session starts for it now ("": one may). With several providers, the hold is that of
// the one nearest to taking it. The dispatcher's switch is not a hold: it holds everything.
func (d *Dispatcher) Queue(ctx context.Context, tx pgx.Tx) ([]claims.Queued, error) {
	providers := slices.Sorted(maps.Keys(d.Workers))
	if len(providers) == 0 {
		list, err := d.Claims.Queue(ctx, tx, "")
		for i := range list {
			if list[i].Hold == "" {
				list[i].Hold = HoldPlace
			}
		}
		return list, err
	}
	var out []claims.Queued
	best := map[string]map[int]int{} // repository -> issue -> how near its hold is to a start
	for _, provider := range providers {
		agent := d.Workers[provider].Agent
		list, err := d.Claims.Queue(ctx, tx, agent)
		if err != nil {
			return nil, err
		}
		rooms, err := d.room(ctx, tx, provider, "", false)
		if err != nil {
			return nil, err
		}
		paused, err := pausedAfterFailure(ctx, tx, agent)
		if err != nil {
			return nil, err
		}
		for _, q := range list {
			// claim_next's conditions on the issue itself, then what else keeps a session away.
			if q.Hold == "" || q.Hold == claims.HoldBudget {
				clear, err := claims.Clear(ctx, tx, q.Repo, q.Body, "")
				if err != nil {
					return nil, err
				}
				switch {
				case !clear:
					q.Hold = HoldTouches
				case q.Hold != "":
				case paused:
					q.Hold = HoldPaused
				case !slices.ContainsFunc(rooms, func(r string) bool { return strings.EqualFold(r, q.Repo) }):
					q.Hold = HoldPlace
				}
			}
			if best[q.Repo] == nil {
				best[q.Repo] = map[int]int{}
			}
			n := nearness(q.Hold)
			if had, ok := best[q.Repo][q.Issue]; !ok {
				out = append(out, q)
			} else if n > had {
				i := slices.IndexFunc(out, func(o claims.Queued) bool { return o.Repo == q.Repo && o.Issue == q.Issue })
				out[i].Hold = q.Hold
			} else {
				continue
			}
			best[q.Repo][q.Issue] = n
		}
	}
	return out, nil
}

// nearness orders holds by how little stands between the issue and a session: a hold of one
// provider's (its assignment, budget, places) says less than another provider's later one.
func nearness(h claims.Hold) int {
	return slices.Index([]claims.Hold{claims.HoldAgent, claims.HoldAssigned, claims.HoldPrefers, claims.HoldGrace, HoldTouches,
		claims.HoldBudget, HoldPaused, HoldPlace, ""}, h)
}

// Place is one provider's places in a repository, used and allowed.
type Place struct {
	Provider    string `json:"provider"`
	Workers     int    `json:"workers"`
	WorkersMax  int    `json:"workers_max"`
	Reviewers   int    `json:"reviewers"`
	ReviewerMax int    `json:"reviewers_max"`
}

// Usage is each written repository's places by provider, counted as the dispatcher counts them.
func (d *Dispatcher) Usage(ctx context.Context, tx pgx.Tx) (map[string][]Place, error) {
	out := map[string][]Place{}
	held := map[string][2][]*string{}
	for repo, workers := range d.Places.Repo {
		names := slices.Collect(maps.Keys(workers))
		names = slices.AppendSeq(names, maps.Keys(d.Places.Review[repo]))
		slices.Sort(names)
		out[repo] = []Place{}
		for _, p := range slices.Compact(names) {
			h, ok := held[p]
			if !ok {
				for i, review := range []bool{false, true} {
					var err error
					if h[i], err = holders(ctx, tx, p, review); err != nil {
						return nil, err
					}
				}
				held[p] = h
			}
			out[repo] = append(out[repo], Place{Provider: p, Workers: holding(h[0], repo), WorkersMax: workers[p],
				Reviewers: holding(h[1], repo), ReviewerMax: d.Places.Review[repo][p]})
		}
	}
	return out, nil
}
