// Package switches holds the owner's run-time switches (migration 0023): thrown without a
// deploy, read by the parts they gate. A switch with no row is off.
package switches

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

// Dispatcher lets the dispatcher start new worker sessions (with coordinator.dispatcher.enabled);
// reviews start without it.
const Dispatcher = "dispatcher"

// DeployHold, on, starts no new session of any kind, reviews included: a deployment drains for a
// deploy. It leaves the Dispatcher switch as it is; going live lifts it.
const DeployHold = "deploy_hold"

// State is a switch as last thrown.
type State struct {
	On     bool
	By     string
	Reason string
	At     string // RFC 3339, empty when never thrown
}

// Get reads a switch; never thrown, it is off.
func Get(ctx context.Context, s *store.Store, name string) (State, error) {
	var st State
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		st, err = Read(ctx, tx, name)
		return err
	})
	if err != nil {
		return State{}, err // never "on" with an error
	}
	return st, nil
}

// Read is Get within tx.
func Read(ctx context.Context, tx pgx.Tx, name string) (State, error) {
	var st State
	err := tx.QueryRow(ctx, `select is_on, by_whom, reason, to_char(at at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		from switches where name = $1`, name).Scan(&st.On, &st.By, &st.Reason, &st.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return State{}, nil
	}
	if err != nil {
		return State{}, err
	}
	return st, nil
}

// Pin keeps the switches as they are until tx ends: a Set meanwhile waits for it. So once Set has
// returned, no transaction that pinned them is still acting on what it read before.
func Pin(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `lock table switches in share mode`)
	return err
}

// Set throws a switch, saying who and why.
func Set(ctx context.Context, s *store.Store, name string, on bool, by, reason string) error {
	if by == "" {
		return errors.New("switches: who throws it must be said")
	}
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into switches (name, is_on, by_whom, reason) values ($1, $2, $3, $4)
			on conflict (name) do update set is_on = excluded.is_on, by_whom = excluded.by_whom,
			reason = excluded.reason, at = now()`, name, on, by, reason)
		return err
	})
}
