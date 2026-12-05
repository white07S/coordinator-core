package sweeps

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/poller"
)

func TestUnwatchedBlockerClosureAndReclose(t *testing.T) {
	e := newEnv(t)
	outside := github.Repo(e.name + "/outside")
	e.f.AddRepo(string(outside))
	a := e.add(e.repos[0], validBody, "blocked")
	b := e.add(outside, validBody)
	closedAt := time.Now().UTC().Truncate(time.Second)
	e.edit(b, func(is *fake.Issue) {
		is.State = "closed"
		is.ClosedAt = &closedAt
		is.UpdatedAt = closedAt
	})
	e.link(a, b)
	e.poll()
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.poll() // A successful read after the edge first observed closure.
	e.sweep()
	e.drain()
	if got := e.f.Issue(a.repo, a.number); slices.Contains(got.Labels, "blocked") || len(got.Comments) != 1 {
		t.Fatalf("unwatched closure: %+v", got)
	}
	e.count(0, `select count(*) from issues where repo=$1`, string(outside))
	// The same closure revision, reread after restart with a stale label, stays suppressed.
	e.edit(a, func(is *fake.Issue) { is.Labels = append(is.Labels, "blocked"); is.UpdatedAt = time.Now() })
	e.poll()
	e.sweep()
	e.drain()
	if len(e.f.Issue(a.repo, a.number).Comments) != 1 {
		t.Fatal("stale reread repeated closure")
	}
	e.edit(b, func(is *fake.Issue) { is.State = "open"; is.ClosedAt = nil; is.UpdatedAt = closedAt.Add(time.Second) })
	e.poll()
	e.sweep()
	e.drain()
	if !slices.Contains(e.f.Issue(a.repo, a.number).Labels, "blocked") {
		t.Fatal("open blocker unblocked")
	}
	e.edit(b, func(is *fake.Issue) {
		is.State = "closed"
		closed := closedAt.Add(2 * time.Second)
		is.ClosedAt = &closed
		is.UpdatedAt = closed
	})
	e.poll()
	e.poll()
	e.sweep()
	e.drain()
	got := e.f.Issue(a.repo, a.number)
	if slices.Contains(got.Labels, "blocked") || len(got.Comments) != 2 {
		t.Fatalf("reclose: %+v", got)
	}
}

func TestMirroredIssueOverridesDependencyState(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], validBody, "blocked")
	b := e.add(e.repos[1], validBody)
	e.link(a, b)
	e.poll()
	// A dependency snapshot can lag the authoritative watched issue mirror in either direction.
	e.exec(`update dependencies set blocker_state='closed',blocker_closed_at=now(),blocker_updated_at=now(),observed_at=now()-interval '1 hour',read_started_at=now() where repo=$1`, a.repo)
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.exec(`update issues set state='closed',closed_at=now(),state_observed_at=now()-interval '1 hour' where repo=$1 and number=$2`, b.repo, b.number)
	e.exec(`update dependencies set blocker_state='open' where repo=$1`, a.repo)
	e.sweep()
	e.count(2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
}

func TestUnblockWaitsForSuccessfulPostClosureDependencyRead(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], validBody, "blocked")
	b := e.add(e.repos[0], validBody)
	c := e.add(e.repos[0], validBody)
	e.link(a, b)
	e.poll()
	// Links do not move the dependent's updated_at. The issue stream sees B close, but
	// the dependency stream fails and leaves the previous list (which omits open C).
	before := e.f.Issue(a.repo, a.number).UpdatedAt
	e.link(a, b, c)
	e.edit(a, func(is *fake.Issue) { is.UpdatedAt = before })
	e.edit(b, func(is *fake.Issue) {
		is.State = "closed"
		closed := time.Now()
		is.ClosedAt = &closed
		is.UpdatedAt = time.Now()
	})
	e.f.FailReadOnce("/graphql", 500)
	p := &poller.Poller{Store: e.s, Leader: e.lease, GitHub: e.client, Config: poller.Config{Repositories: e.repos, BoardLogin: e.name, BoardNumber: 1}}
	if err := p.Poll(context.Background()); err == nil {
		t.Fatal("expected failed dependency read")
	}
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.poll()
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.edit(c, func(is *fake.Issue) {
		is.State = "closed"
		closed := time.Now()
		is.ClosedAt = &closed
		is.UpdatedAt = time.Now()
	})
	e.poll()
	e.poll()
	e.sweep()
	e.drain()
	if slices.Contains(e.f.Issue(a.repo, a.number).Labels, "blocked") {
		t.Fatal("fresh all-closed list did not unblock")
	}
}

func TestTemplateFirstRunBaselineSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	e.exec(`delete from sweep_baselines where repo like $1 || '/%'`, e.name)
	old := e.add(e.repos[0], "old browser issue")
	e.edit(old, func(is *fake.Issue) { is.CreatedAt = time.Now().Add(-time.Hour) })
	e.poll()
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	// It is the first sweep, not first mirror sighting or an issue update, that sets the floor.
	late := e.add(e.repos[0], "old issue discovered late")
	e.edit(late, func(is *fake.Issue) { is.CreatedAt = time.Now().Add(-time.Hour) })
	e.edit(old, func(is *fake.Issue) { is.UpdatedAt = time.Now() })
	fresh := e.add(e.repos[0], "new browser issue")
	e.poll()
	e.sweep()
	e.drain()
	for _, ref := range []issueRef{old, late} {
		if len(e.f.Issue(ref.repo, ref.number).Comments) != 0 {
			t.Fatal("historical issue was checked")
		}
	}
	if len(e.f.Issue(fresh.repo, fresh.number).Comments) != 1 {
		t.Fatal("restart lost baseline or skipped new issue")
	}
}

func TestCycleGroupsBoundReportsAndProgress(t *testing.T) {
	e := newEnv(t)
	for range maxCycleGroupsPerRound + 2 {
		a := e.add(e.repos[0], validBody)
		e.link(a, a)
	}
	e.poll()
	e.sweep()
	e.count(maxCycleGroupsPerRound, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.sweep()
	e.count(maxCycleGroupsPerRound+2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.sweep()
	e.count(maxCycleGroupsPerRound+2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
}

func TestDenseCycleGroupIsLinearSearch(t *testing.T) {
	var issues []issue
	for n := 1; n <= 16; n++ {
		is := issue{ref: issueRef{"o/r", n}}
		for next := 1; next <= 16; next++ {
			if n != next {
				is.blockers = append(is.blockers, blocker{ref: issueRef{"o/r", next}})
			}
		}
		issues = append(issues, is)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	groups, err := cycleDecisions(ctx, issues)
	if err != nil || len(groups) != 1 {
		t.Fatalf("dense group: %d reports, %v", len(groups), err)
	}
}

func TestDependencyReadInFlightAtClosureIsNotFresh(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], validBody, "blocked")
	b := e.add(e.repos[0], validBody)
	e.link(a, b)
	e.poll() // Seed the previous list before the closure/read race.
	e.edit(b, func(is *fake.Issue) { is.State = "closed"; closed := time.Now(); is.ClosedAt = &closed })
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path != "/graphql" {
			return
		}
		var q struct {
			OperationName string
			Variables     struct{ Owner, Name string }
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if q.OperationName != "OpenIssueDependencies" || q.Variables.Owner+"/"+q.Variables.Name != a.repo {
			return
		}
		// Simulate a newer closure observation after this dependency request began.
		e.exec(`update issues set state_observed_at=clock_timestamp() where repo=$1 and number=$2`, b.repo, b.number)
	})
	e.poll()
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.f.BeforeRead(nil)
	e.poll()
	e.sweep()
	e.drain()
	if slices.Contains(e.f.Issue(a.repo, a.number).Labels, "blocked") {
		t.Fatal("later read did not unblock")
	}
}

func TestCycleAnalysisReleasesTransactionAndRechecksLeader(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], validBody)
	e.link(a, a)
	e.poll()
	s := e.sweeper()
	s.beforeCycleSearch = func() error {
		// NOWAIT fails if graph analysis retains the first transaction's shared leader lock.
		return e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `select name from leader where name=$1 for update nowait`, e.name); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `update leader set lease_until=now()-interval '1 second' where name=$1`, e.name)
			return err
		})
	}
	if err := s.Sweep(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("graph lock/recheck: %v", err)
	}
	e.count(0, `select count(*) from sweep_decisions where repo like $1 || '/%'`, e.name)
}
