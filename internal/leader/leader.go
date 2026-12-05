// Package leader is the leader lease (docs/DESIGN.md §3): only the instance holding it runs the
// outbox, the poller, the sweeps and the dispatcher, and each of their transactions begins with
// Guard, which fails once the lease has passed to another instance.
package leader

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

// ErrNotLeader is Guard's refusal.
var ErrNotLeader = errors.New("leader: this instance does not hold the lease")

// Lease is one process's claim on a leader row.
type Lease struct {
	s     *store.Store
	name  string // the row: "main" in production; tests use their own
	me    string // a uuid made at start: a restarted process never inherits a fence
	ttl   time.Duration
	fence atomic.Int64 // 0 while not held
}

// New returns a lease on the row `name` (it must exist; migration 0001 creates "main").
func New(s *store.Store, name string, ttl time.Duration) *Lease {
	return &Lease{s: s, name: name, me: newUUID(), ttl: ttl}
}

// Me is this process's holder id.
func (l *Lease) Me() string { return l.me }

// Fence is the fence held, 0 if none.
func (l *Lease) Fence() int64 { return l.fence.Load() }

// TryAcquire takes the lease if it is free or expired, or renews it if held. It reports whether
// this process holds it afterwards. A takeover waits at most 5 s for a frozen holder's
// transaction (which its idle-in-transaction timeout ends) and otherwise tries at the next tick.
func (l *Lease) TryAcquire(ctx context.Context) (bool, error) {
	var fence int64
	err := l.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		fence = 0
		if _, err := tx.Exec(ctx, `set local lock_timeout = '5s'`); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `
			update leader set holder = $2::uuid, lease_until = now() + make_interval(secs => $3),
			       fence = case when holder = $2::uuid then fence else fence + 1 end
			 where name = $1 and (holder = $2::uuid or lease_until < now())
			returning fence`, l.name, l.me, l.ttl.Seconds()).Scan(&fence)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "55P03" { // lock_not_available
			l.fence.Store(0)
			return false, nil
		}
		return false, fmt.Errorf("leader: acquire: %w", err)
	}
	l.fence.Store(fence)
	return fence != 0, nil
}

// Guard must be the first statement of every leader transaction. It takes a shared lock on the
// leader row, so a takeover waits until this transaction ends: no transaction of an old leader
// commits after the new one took over.
func (l *Lease) Guard(ctx context.Context, tx pgx.Tx) error {
	fence := l.fence.Load()
	if fence == 0 {
		return ErrNotLeader
	}
	var one int
	err := tx.QueryRow(ctx, `select 1 from leader
		 where name = $1 and holder = $2::uuid and fence = $3 and lease_until > now()
		   for share`, l.name, l.me, fence).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		l.fence.Store(0)
		return ErrNotLeader
	}
	return err
}

// Release gives the lease up (graceful shutdown).
func (l *Lease) Release(ctx context.Context) error {
	defer l.fence.Store(0)
	return l.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update leader set lease_until = now() where name = $1 and holder = $2::uuid`, l.name, l.me)
		return err
	})
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
