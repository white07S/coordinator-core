package leader_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// leaderRow makes a leader row of the test's own, so that runs do not meet.
func leaderRow(t *testing.T, s *store.Store) string {
	t.Helper()
	name := storetest.Name(t)
	err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into leader (name) values ($1)`, name)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `delete from leader where name = $1`, name)
			return err
		})
	})
	return name
}

func guard(l *leader.Lease, s *store.Store) error {
	return s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return l.Guard(ctx, tx)
	})
}

func TestOneLeaderAndGrowingFence(t *testing.T) {
	ctx := context.Background()
	s := storetest.Open(t)
	name := leaderRow(t, s)
	a, b := leader.New(s, name, 30*time.Second), leader.New(s, name, 30*time.Second)
	if ok, err := a.TryAcquire(ctx); !ok || err != nil {
		t.Fatalf("a: %v %v", ok, err)
	}
	if ok, err := b.TryAcquire(ctx); ok || err != nil {
		t.Fatalf("b took a held lease: %v %v", ok, err)
	}
	if ok, _ := a.TryAcquire(ctx); !ok {
		t.Fatal("a could not renew")
	}
	fenceA := a.Fence()
	if err := a.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := b.TryAcquire(ctx); !ok || b.Fence() <= fenceA {
		t.Fatalf("b after release: held %v, fence %d (a had %d)", ok, b.Fence(), fenceA)
	}
	if err := guard(a, s); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("the old leader's guard: %v", err)
	}
	if err := guard(b, s); err != nil {
		t.Fatal(err)
	}
}

func TestExpiredLeaderIsRefused(t *testing.T) {
	ctx := context.Background()
	s := storetest.Open(t)
	name := leaderRow(t, s)
	a, b := leader.New(s, name, time.Second), leader.New(s, name, time.Second)
	if ok, _ := a.TryAcquire(ctx); !ok {
		t.Fatal("a")
	}
	time.Sleep(1200 * time.Millisecond)
	if err := guard(a, s); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("an expired lease passed the guard: %v", err)
	}
	if ok, _ := b.TryAcquire(ctx); !ok {
		t.Fatal("b could not take an expired lease")
	}
}

// The old leader is inside a guarded transaction when its lease runs out: the takeover waits for
// that transaction, so nothing of the old leader commits after the new one holds the lease. If
// the old leader froze inside the transaction, its idle-in-transaction timeout (10 s) ends it.
func TestTakeoverWaitsForTheOldLeadersTransaction(t *testing.T) {
	for _, frozen := range []bool{false, true} {
		name := map[bool]string{false: "slow", true: "frozen"}[frozen]
		t.Run(name, func(t *testing.T) {
			if frozen && testing.Short() {
				t.Skip("takes 10 s")
			}
			ctx := context.Background()
			s := storetest.Open(t)
			row := leaderRow(t, s)
			a, b := leader.New(s, row, time.Second), leader.New(s, row, time.Second)
			if ok, _ := a.TryAcquire(ctx); !ok {
				t.Fatal("a")
			}
			hold := 1500 * time.Millisecond
			if frozen {
				hold = 12 * time.Second // past the idle-in-transaction timeout
			}
			var aCommitted, bAcquired atomic.Int64
			done := make(chan error, 1)
			go func() {
				done <- s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
					if err := a.Guard(ctx, tx); err != nil {
						return err
					}
					time.Sleep(hold) // a slow, or frozen, leader inside its transaction
					if _, err := tx.Exec(ctx, `select 1`); err != nil {
						return err
					}
					return nil
				})
				aCommitted.Store(time.Now().UnixNano())
			}()
			time.Sleep(1100 * time.Millisecond) // a's lease has expired
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				if ok, err := b.TryAcquire(ctx); err != nil {
					t.Fatal(err)
				} else if ok {
					bAcquired.Store(time.Now().UnixNano())
					break
				}
			}
			aErr := <-done
			if bAcquired.Load() == 0 {
				t.Fatal("b never took over")
			}
			if !frozen && (aErr != nil || aCommitted.Load() > bAcquired.Load()) {
				t.Fatalf("a's transaction (err %v) must commit before b takes over", aErr)
			}
			if frozen && aErr == nil {
				t.Fatal("a frozen leader's transaction committed after 12 s: the idle timeout did not end it")
			}
		})
	}
}
