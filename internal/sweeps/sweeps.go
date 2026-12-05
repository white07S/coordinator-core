// Package sweeps checks the poller's mirror for unblocked work, dependency cycles and issues
// missing the Task form. Decisions and their outbox writes commit together (DESIGN §1, §3–5).
package sweeps

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// Sweeper has no GitHub client: it only reads the mirror and enqueues writes. The caller owns
// scheduling, leadership renewal and the initial mirror rebuild. Separate instances may race.
type Sweeper struct {
	Store        *store.Store
	Leader       *leader.Lease
	Repositories []github.Repo

	beforeCycleSearch func() error // concurrency test hook, after releasing the snapshot transaction
}

type issueRef struct {
	repo   string
	number int
}

func (r issueRef) String() string { return fmt.Sprintf("%s#%d", r.repo, r.number) }

type blocker struct {
	ref     issueRef
	closed  bool // unknown blockers are not evidence of closure
	version time.Time
	fresh   bool
}

type issue struct {
	ref      issueRef
	body     string
	newIssue bool
	labels   []string
	blockers []blocker
}

type decision struct {
	cycle   bool
	cause   string
	ref     issueRef
	comment string
	label   *outbox.Label
}

// Sweep checks the watched repositories once. No claim, owner label or board field is changed.
// Graph analysis runs between short guarded transactions. Unblock/template decisions use a
// fresh statement snapshot in the write transaction; their effects and causes commit together.
func (s *Sweeper) Sweep(ctx context.Context) error {
	if s.Store == nil || s.Leader == nil {
		return errors.New("sweeps: store and leader are required")
	}
	repos := make([]string, len(s.Repositories))
	for i, repo := range s.Repositories {
		repos[i] = string(repo)
	}
	var snapshot []issue
	if err := s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into sweep_baselines(repo) select unnest($1::text[]) on conflict do nothing`, repos); err != nil {
			return err
		}
		var err error
		snapshot, err = readIssues(ctx, tx, repos)
		return err
	}); err != nil {
		return err
	}
	if s.beforeCycleSearch != nil {
		if err := s.beforeCycleSearch(); err != nil {
			return err
		}
	}
	cycles, err := cycleDecisions(ctx, snapshot)
	if err != nil {
		return err
	}
	return s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		issues, err := readIssues(ctx, tx, repos)
		if err != nil {
			return err
		}
		var decisions []decision
		for _, is := range issues {
			decisions = append(decisions, unblock(is)...)
			if !is.newIssue || strings.Contains(is.body, "<!-- coordinator:") {
				continue
			}
			if missing := missingSections(is.body); len(missing) > 0 {
				decisions = append(decisions, decision{
					cause: "sweep:needs-template:" + is.ref.String(), ref: is.ref,
					comment: "This issue is missing Task form sections: " + strings.Join(missing, ", ") + ". Please edit the issue to include them, then remove the needs-template label.",
					label:   &outbox.Label{Name: "needs-template", Present: true},
				})
			}
		}
		decisions = append(decisions, cycles...)
		// All callers acquire cause keys in the same order, before Enqueue locks issue_state
		// rows in its own sorted order. A duplicate decision must not raise a field generation.
		slices.SortFunc(decisions, func(a, b decision) int { return strings.Compare(a.cause, b.cause) })
		var writes []outbox.Write
		reportedGroups := 0
		for _, d := range decisions {
			if d.cycle && reportedGroups >= maxCycleGroupsPerRound {
				continue
			}
			tag, err := tx.Exec(ctx, `insert into sweep_decisions(cause,repo,issue) values($1,$2,$3)
				on conflict(cause) do nothing`, d.cause, d.ref.repo, d.ref.number)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			if d.cycle {
				reportedGroups++
			}
			if d.label != nil {
				writes = append(writes, outbox.Write{Repo: d.ref.repo, Issue: d.ref.number, Payload: *d.label})
			}
			writes = append(writes, outbox.Write{Repo: d.ref.repo, Issue: d.ref.number, Key: d.cause + ":comment", Payload: outbox.Comment{Body: d.comment}})
		}
		return outbox.Enqueue(ctx, tx, writes...)
	})
}

// Each read uses one committed statement snapshot of issues and links. A watched issue takes
// precedence over edge evidence; unknown states or versions cannot authorize an unblock.
func readIssues(ctx context.Context, tx pgx.Tx, repos []string) ([]issue, error) {
	rows, err := tx.Query(ctx, `select i.repo,i.number,i.body,i.labels,i.created_at > baseline.started_at,d.blocker_repo,d.blocker_issue,
        coalesce(case when b.repo is not null then b.state='closed' and not b.is_pr
            else d.blocker_state='closed' end,false),
        case when b.repo is not null then b.closed_at else d.blocker_closed_at end,
        coalesce(d.read_started_at > case when b.repo is not null then b.state_observed_at else d.observed_at end,false)
        from issues i join sweep_baselines baseline on baseline.repo=i.repo
        left join dependencies d on d.repo=i.repo and d.issue=i.number
        left join issues b on b.repo=d.blocker_repo and b.number=d.blocker_issue
		where i.repo=any($1) and i.state='open' and not i.is_pr
		order by i.repo,i.number,d.blocker_repo,d.blocker_issue`, repos)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var issues []issue
	for rows.Next() {
		var is issue
		var repo *string
		var number *int
		var closed, fresh bool
		var version *time.Time
		if err := rows.Scan(&is.ref.repo, &is.ref.number, &is.body, &is.labels, &is.newIssue, &repo, &number, &closed, &version, &fresh); err != nil {
			return nil, err
		}
		if len(issues) == 0 || issues[len(issues)-1].ref != is.ref {
			issues = append(issues, is)
		}
		if repo != nil {
			i := &issues[len(issues)-1]
			b := blocker{ref: issueRef{*repo, *number}, closed: closed, fresh: fresh}
			if version != nil {
				b.version = *version
			}
			i.blockers = append(i.blockers, b)
		}
	}
	return issues, rows.Err()
}

func unblock(is issue) []decision {
	if len(is.blockers) == 0 || !slices.Contains(is.labels, "blocked") {
		return nil
	}
	for _, b := range is.blockers {
		if !b.closed || b.version.IsZero() || !b.fresh {
			return nil
		}
	}
	var decisions []decision
	for _, b := range is.blockers {
		decisions = append(decisions, decision{
			cause: "sweep:unblocked:" + is.ref.String() + ":by:" + b.ref.String() + ":closed:" + b.version.UTC().Format(time.RFC3339Nano), ref: is.ref,
			comment: "Unblocked by " + b.ref.String(), label: &outbox.Label{Name: "blocked", Present: false},
		})
	}
	return decisions
}
