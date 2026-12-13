package dispatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/store"
)

// What the dispatcher would decide, for a reader (the status page). These only read, and need no
// more of the Dispatcher than Claims, Places and Workers.

// Busy is what a drain for a deploy waits for: the dispatcher sessions running, and the starts
// handed to the runner that it has not reported yet (each may still become a running session).
func Busy(ctx context.Context, s *store.Store) (running, starts int, err error) {
	err = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select
			(select count(*) from sessions where started_by = 'dispatcher' and state = 'running'),
			(select count(*) from dispatches where kind = 'start' and state = 'taken')`).Scan(&running, &starts)
	})
	return running, starts, err
}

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
				blockers, err := claims.Blockers(ctx, tx, q.Repo, q.Body, "", true, q.Issue)
				if err != nil {
					return nil, err
				}
				switch {
				case len(blockers) > 0:
					q.Hold = touchesHold(blockers)
				case q.Hold != "":
				case paused:
					q.Hold = HoldPaused
				case !slices.ContainsFunc(rooms, func(r string) bool { return strings.EqualFold(r, q.Repo) }):
					q.Hold = HoldPlace
				}
			}
			// Urgent work with no place or budget while a session paused for it still ends.
			if q.Urgent && (q.Hold == HoldPlace || q.Hold == claims.HoldBudget) {
				if q.Hold, err = pauseHold(ctx, tx, agent, q.Repo, q.Hold); err != nil {
					return nil, err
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

// HeldFix is a claim whose requested changes wait for something other than a place.
type HeldFix struct {
	Repo  string
	Issue int
	Why   string
}

// FixHolds is the claims with changes requested that wait for something their reader cannot see:
// with no fix round under way, one of resumeOne's conditions other than a place; with a round
// under way, a session whose turn is over while fixesPushed has not judged the round done. A round
// that ended without success is not among them (the claim's fix_waiting says so).
func (d *Dispatcher) FixHolds(ctx context.Context, tx pgx.Tx) ([]HeldFix, error) {
	rows, err := tx.Query(ctx, `select c.id::text, c.repo, c.agent, coalesce(i.body, ''), c.issue,
		       coalesce(s.started_by = 'dispatcher', false), s.gone_at is not null, coalesce(c.branch, '') <> '',
		       `+store.WriteAllowedSQL("c.repo", "c.issue")+`, `+labelWriteOwed+`,
		       c.fix_base_sha is not null, coalesce(s.remote_name, '')
		  from claims c
		  left join sessions s on s.id = c.session_id
		  left join issues i on i.repo = c.repo and i.number = c.issue
		 where c.closed_at is null and c.state = 'review' and c.changes_requested and c.pull_number is not null
		   and (c.fix_base_sha is null and (c.fix_abandoned_at is null or c.fix_owed)
		        or c.fix_base_sha is not null and coalesce(c.fix_reason, 'changes') = 'changes'
		           and s.gone_at is null and `+turnOverSQL+`)
		 order by c.opened_at`, d.endAfter().Seconds())
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (heldClaim, error) {
		var c heldClaim
		return c, r.Scan(&c.id, &c.repo, &c.agent, &c.body, &c.issue, &c.dispatched, &c.gone, &c.branch, &c.inScope, &c.labelOwed, &c.underWay, &c.remote)
	})
	if err != nil {
		return nil, err
	}
	var out []HeldFix
	for _, c := range list {
		why, err := d.fixHold(ctx, tx, c)
		if err != nil {
			return nil, err
		}
		if why != "" {
			out = append(out, HeldFix{Repo: c.repo, Issue: c.issue, Why: why})
		}
	}
	return out, nil
}

// heldClaim is what FixHolds reads of a claim.
type heldClaim struct {
	id, repo, agent, body string
	issue                 int
	dispatched, gone      bool
	branch, inScope       bool
	labelOwed             bool
	underWay              bool   // a fix round, its session's turn over
	remote                string // that session's remote-control name
}

func (d *Dispatcher) fixHold(ctx context.Context, tx pgx.Tx, c heldClaim) (string, error) {
	var provider string
	for p, w := range d.Workers {
		if w.Agent == c.agent {
			provider = p
		}
	}
	switch {
	case c.underWay:
		return fmt.Sprintf("its session %q ended its turn and the round is not done (no new head, or a blocking finding "+
			"unanswered): open the session and let it finish, or end it", c.remote), nil
	case provider == "" || !c.dispatched:
		return "no dispatcher worker holds the claim, so no fix round starts", nil
	case !c.gone:
		return "its last session has not ended", nil
	case !c.branch:
		return "the claim has no branch, so no fix round starts", nil
	case !c.inScope:
		return "the issue is outside the write scope, so no fix round starts", nil
	case c.labelOwed:
		return "a write of the changes-requested label is not delivered yet", nil
	}
	if paused, err := pausedAfterFailure(ctx, tx, c.agent); err != nil || paused {
		return string(HoldPaused), err
	}
	if blockers, err := claims.Blockers(ctx, tx, c.repo, c.body, c.id, false, 0); err != nil || len(blockers) > 0 {
		return string(touchesHold(blockers)), err
	}
	if b := d.Claims.Budget; b != nil {
		dec, err := b.Peek(ctx, tx, provider)
		if err != nil || !dec.Routine {
			return "no budget: " + dec.Reason, err
		}
	}
	return "", nil
}

// touchesHold is HoldTouches naming what the issue waits for.
func touchesHold(blockers []claims.Blocker) claims.Hold {
	names := make([]string, len(blockers))
	for i, b := range blockers {
		names[i] = fmt.Sprintf("the claim on #%d", b.Issue)
		if b.Pull != nil {
			names[i] += fmt.Sprintf(" (pull request #%d)", *b.Pull)
		}
	}
	return HoldTouches + claims.Hold(": "+strings.Join(names, ", "))
}

// pauseHold is the hold naming the pause under way in the repository, if there is one: a claim
// of the agent paused for urgent work whose session is not gone yet still has its place, and
// counts in the budget. Without one it is h.
func pauseHold(ctx context.Context, tx pgx.Tx, agent, repo string, h claims.Hold) (claims.Hold, error) {
	var issue int
	err := tx.QueryRow(ctx, `select c.issue from claims c join sessions s on s.id = c.session_id
		 where c.agent = $1 and lower(c.repo) = lower($2) and c.paused_at is not null and c.closed_at is null
		   and s.gone_at is null order by c.paused_at limit 1`, agent, repo).Scan(&issue)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, nil
	}
	return h + claims.Hold(fmt.Sprintf(": the session paused for urgent work on the claim on #%d has not ended", issue)), err
}

// nearness orders holds by how little stands between the issue and a session: a hold of one
// provider's (its assignment, budget, places) says less than another provider's later one.
func nearness(h claims.Hold) int {
	base, _, _ := strings.Cut(string(h), ":") // without what it names
	h = claims.Hold(base)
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
