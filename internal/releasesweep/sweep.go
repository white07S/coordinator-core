// Package releasesweep gives back working claims whose session died or stopped making
// progress (DESIGN §2, §6). The caller starts it after dispatcher startup reconciliation,
// and owns renewal of the leader lease. Process termination belongs to the dispatcher.
package releasesweep

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/poller"
)

// ClockSkew is a grace on the inactivity threshold: GitHub's event/commit timestamps
// must eventually be compared with database now(). Lease expiry has no such grace.
const ClockSkew = 5 * time.Minute

// Sweep needs an explicit repository scope; tests and instances never sweep unrelated work.
// StallAfter defaults to 24 h and Interval to 1 min. Configure before Run/Sweep.
type Sweep struct {
	Claims       *claims.Service
	GitHub       *github.Client
	Leader       *leader.Lease
	Repositories []github.Repo
	StallAfter   time.Duration
	Interval     time.Duration
	// PollInterval must match the poller; zero uses poller.DefaultInterval.
	PollInterval time.Duration
	// RunnerWindow: for this long after a term of leadership begins (Epoch), an expired claim
	// whose dispatcher session still counts as running is not released: the runner reports the
	// sessions that live every few seconds, which renews their leases, so an outage longer than
	// a lease costs no live work (DESIGN §6, step 3). Zero: no window.
	RunnerWindow time.Duration
	Log          *slog.Logger

	epochAt time.Time
}

// Epoch marks the start of a term of leadership (the RunnerWindow counts from it).
func (s *Sweep) Epoch(at time.Time) { s.epochAt = at }

func (s *Sweep) stallAfter() time.Duration {
	if s.StallAfter == 0 {
		return 24 * time.Hour
	}
	return s.StallAfter
}

// Run sweeps immediately, then periodically. Failures are logged and retried next round.
func (s *Sweep) Run(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}
	interval := s.Interval
	if interval == 0 {
		interval = time.Minute
	}
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	ticks := time.NewTicker(interval)
	defer ticks.Stop()
	for {
		if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
			log.Warn("release sweep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks.C:
		}
	}
}

func (s *Sweep) validate() error {
	if s.Claims == nil || s.Claims.Store == nil || s.GitHub == nil || s.Leader == nil || len(s.Repositories) == 0 {
		return errors.New("release sweep: claims, GitHub, leader and repositories are required")
	}
	if s.StallAfter < 0 || s.Interval < 0 || s.PollInterval < 0 {
		return errors.New("release sweep: durations must be positive")
	}
	return nil
}

func (s *Sweep) inTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return s.Claims.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

type candidate struct{ id, repo, branch string }

// Sweep reads each open working claim's branch once, outside transactions. The later
// transaction rechecks state, lease and progress under the claim lock: heartbeats,
// poller progress, PR linkage and session releases can all have happened during the read.
func (s *Sweep) Sweep(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}
	repos := make([]string, len(s.Repositories))
	for i, r := range s.Repositories {
		repos[i] = string(r)
	}
	var candidates []candidate
	if err := s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select id::text, repo, coalesce(branch, '') from claims
			where repo = any($1) and closed_at is null and state = 'working'
			  and paused_at is null -- paused for urgent work: the dispatcher keeps it
			order by repo, issue`, repos)
		if err != nil {
			return err
		}
		candidates, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (candidate, error) {
			var c candidate
			err := r.Scan(&c.id, &c.repo, &c.branch)
			return c, err
		})
		return err
	}); err != nil {
		return err
	}
	var failures []error
	for _, c := range candidates {
		var tip github.BranchTip
		var readErr error
		if c.branch != "" {
			tip, readErr = s.GitHub.BranchHead(ctx, github.Repo(c.repo), c.branch)
		}
		if readErr != nil {
			failures = append(failures, fmt.Errorf("release sweep: branch for claim %s: %w", c.id, readErr))
		}
		if err := s.decide(ctx, c, tip, readErr == nil); err != nil {
			failures = append(failures, err)
			if errors.Is(err, leader.ErrNotLeader) || ctx.Err() != nil {
				break
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Sweep) decide(ctx context.Context, c candidate, tip github.BranchTip, progressKnown bool) error {
	return s.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var sessionID *string
		var expired bool
		err := tx.QueryRow(ctx, `select session_id::text, lease_until < now() from claims
			where id = $1::uuid and closed_at is null and state = 'working' and paused_at is null
			  and coalesce(branch, '') = $2 for update`, c.id, c.branch).Scan(&sessionID, &expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var dead, ended, dispatched bool // dead: the dispatcher saw it die; ended: it no longer runs at all
		if sessionID != nil {
			if err := tx.QueryRow(ctx, `select state = 'dead', state not in ('starting', 'running'),
				started_by = 'dispatcher' and gone_at is null and state in ('starting', 'running') from sessions where id = $1::uuid`,
				*sessionID).Scan(&dead, &ended, &dispatched); err != nil {
				return err
			}
		}
		if expired && dispatched && s.RunnerWindow > 0 && time.Since(s.epochAt) < s.RunnerWindow {
			expired = false // the runner reports first
		}
		if progressKnown {
			// Only a new observation may advance progress. Re-clamping an unchanged future-dated
			// commit each round would keep moving the deadline forever. A new tip is a push (a
			// first push after the branch was missing too); a deleted branch (the empty tip) is not.
			var commitAt *time.Time
			if !tip.CommittedAt.IsZero() {
				commitAt = &tip.CommittedAt
			}
			if _, err := tx.Exec(ctx, `update claims set
                last_activity_at = greatest(last_activity_at,
                    case when $2::timestamptz is not null then least($2, now() + make_interval(secs => $4)) end,
                    case when branch_tip_sha is not null and branch_tip_sha <> $3 and $3 <> '' then now() end),
                branch_tip_sha = $3
                where id = $1::uuid and branch_tip_sha is distinct from $3`,
				c.id, commitAt, tip.SHA, ClockSkew.Seconds()); err != nil {
				return err
			}
		}
		pollInterval := s.PollInterval
		if pollInterval == 0 {
			pollInterval = poller.DefaultInterval
		}
		var pollFresh bool
		if err := tx.QueryRow(ctx, `select count(*) = 3 and coalesce(bool_and(
            updated_at >= now() - make_interval(secs => $2)), false)
            from cursors where repo = $1 and stream in ('issues', 'comments', 'pulls')`,
			c.repo, (2 * pollInterval).Seconds()).Scan(&pollFresh); err != nil {
			return err
		}
		var stalled bool
		if err := tx.QueryRow(ctx, `select last_activity_at < now() - make_interval(secs => $2)
			from claims where id = $1::uuid`, c.id, (s.stallAfter() + ClockSkew).Seconds()).Scan(&stalled); err != nil {
			return err
		}
		var reason, comment string
		switch {
		case expired:
			reason, comment = "expired", "The session stopped sending heartbeats; released"
		case dead:
			reason, comment = "dead", "The session died; released"
		case stalled && progressKnown && pollFresh:
			reason, comment = "stalled", fmt.Sprintf("Stalled for %g h, released", s.stallAfter().Hours())
			if s.Claims.IsPublic(c.repo) {
				comment = "Stalled, released" // the limit is the deployment's
			}
		default:
			return nil
		}
		if err := s.Claims.CloseForEvent(ctx, tx, c.id, reason, comment, true); err != nil {
			return err
		}
		if expired && !ended && sessionID != nil { // a failed or ended session keeps its state and reason
			_, err := tx.Exec(ctx, `update sessions set state = 'dead', ended_at = coalesce(ended_at, now()),
				end_reason = 'expired' where id = $1::uuid`, *sessionID)
			return err
		}
		return nil
	})
}
