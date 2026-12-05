package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrOutcomeUnknown is returned when the caller's context ended, or the retry budget ran out,
// after a COMMIT had been sent and before its answer arrived: the transaction may have
// committed. The caller settles it with the same key it used (a request id, an idempotency key),
// never by assuming either way (DESIGN §5).
var ErrOutcomeUnknown = errors.New("store: the transaction's outcome is unknown")

// InTx runs fn in one transaction at the given isolation level and commits it.
//
// The whole transaction is run again when the database could not decide it: a serialization
// failure or deadlock, the writer moving (read-only, shutdown, connection lost), an attempt that
// hangs past its own deadline, an error during COMMIT whose outcome is unknown, or a concurrent
// call with the same MCP request id. fn must therefore be safe to run more than once: it is keyed
// (a request id, an inbox row, an idempotency key, a unique index, a fencing check) so that a
// second run either finds its work done or does it (DESIGN §5). Any other error, including fn's
// own, is returned at once.
//
// fn runs its statements with the context it is given: the attempt's, which has a deadline.
// fn must not call GitHub, a model, tmux or anything else outside the database: the transaction
// stays open while it runs.
func (s *Store) InTx(ctx context.Context, iso pgx.TxIsoLevel, fn func(ctx context.Context, tx pgx.Tx) error) error {
	start := time.Now() // a duration inside this process, not a time that is stored
	unknown := false    // some attempt sent a COMMIT whose answer never came
	for attempt := 1; ; attempt++ {
		remaining := s.retryFor - time.Since(start)
		err := s.once(ctx, min(s.attemptTimeout, max(remaining, time.Millisecond)), iso, fn)
		if err == nil {
			return nil
		}
		if outcomeUnknown(err) {
			unknown = true
		}
		if ctx.Err() != nil {
			// The caller gave up. If a COMMIT may have landed, say so rather than "failed".
			if unknown {
				return fmt.Errorf("%w: %v", ErrOutcomeUnknown, err)
			}
			return ctx.Err()
		}
		if !retryable(err) {
			return err
		}
		if time.Since(start) >= s.retryFor {
			if unknown {
				return fmt.Errorf("%w: gave up after %d attempts in %s: %v", ErrOutcomeUnknown, attempt, s.retryFor, err)
			}
			return fmt.Errorf("store: gave up after %d attempts in %s: %w", attempt, s.retryFor, err)
		}
		if err := sleep(ctx, backoff(attempt)); err != nil {
			if unknown {
				return fmt.Errorf("%w: %v", ErrOutcomeUnknown, err)
			}
			return err
		}
	}
}

// sessionSettings: idle_in_transaction_session_timeout ends a transaction whose client stopped talking in the middle of it
// (a frozen process), so that it cannot hold its locks forever: the leader's takeover waits on
// such a lock (DESIGN §3). Set per transaction, because the pooler forbids session settings and
// the app's role cannot be altered by the project.
// The same statement sets the transaction's schema, deployment and write scope (Session), and
// turns JIT off: on tables never analyzed (CI's fresh database) the planner's default estimates
// can push short queries over jit_above_cost, and compiling can take hundreds of milliseconds
// per execution. The coordinator's queries are short; JIT never pays for itself here.
const sessionSettings = `select set_config('idle_in_transaction_session_timeout', '10s', true), set_config('jit', 'off', true),
	set_config('search_path', $1, true), set_config('coordinator.deployment', $2, true),
	set_config('coordinator.write_scope', $3, true)`

// once is one attempt, bounded by its own deadline: a connection that accepts and never answers,
// an exhausted pool or a lock wait cannot hold InTx past its budget.
func (s *Store) once(ctx context.Context, timeout time.Duration, iso pgx.TxIsoLevel, fn func(context.Context, pgx.Tx) error) (err error) {
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tx, err := s.pool.BeginTx(actx, pgx.TxOptions{IsoLevel: iso})
	if err != nil {
		return attemptError(ctx, err)
	}
	defer func() {
		if err != nil && tx.Conn().IsClosed() {
			// Whatever the error says, the connection is gone: before COMMIT nothing was
			// committed, at COMMIT the outcome is unknown. Both are retried.
			err = connLostError{err}
		}
		if err != nil {
			// After a failed COMMIT this is a no-op; after a lost connection it fails, which
			// changes nothing: the server ends the transaction with the connection.
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = tx.Rollback(rctx)
			rcancel()
		}
	}()
	if _, err := tx.Exec(actx, sessionSettings, s.session.searchPath(), s.session.Deployment, s.session.WriteScope); err != nil {
		return attemptError(ctx, err)
	}
	if err := fn(actx, tx); err != nil {
		return attemptError(ctx, err)
	}
	if err := tx.Commit(actx); err != nil {
		if errors.Is(err, pgx.ErrTxCommitRollback) {
			// Postgres answered: it rolled back (fn ignored a failed statement). Definite.
			return err
		}
		return commitError{attemptError(ctx, err)}
	}
	return nil
}

// attemptError turns the expiry of an attempt's own deadline (not the caller's) into a retryable
// timeout, so that it is not mistaken for the caller giving up.
func attemptError(parent context.Context, err error) error {
	if parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return attemptTimeoutError{err}
	}
	return err
}

// commitError marks an error returned by COMMIT. Unless Postgres said why it refused (a SQLSTATE),
// the transaction may or may not have committed.
type commitError struct{ err error }

func (e commitError) Error() string { return "store: commit: " + e.err.Error() }
func (e commitError) Unwrap() error { return e.err }

// connLostError marks an error after which the transaction's connection was found closed.
type connLostError struct{ err error }

func (e connLostError) Error() string { return "store: connection lost: " + e.err.Error() }
func (e connLostError) Unwrap() error { return e.err }

// attemptTimeoutError marks an attempt that ran past its own deadline.
type attemptTimeoutError struct{ err error }

func (e attemptTimeoutError) Error() string { return "store: attempt timed out: " + e.err.Error() }
func (e attemptTimeoutError) Unwrap() error { return e.err }

// outcomeUnknown says whether err came from a COMMIT whose answer never arrived.
func outcomeUnknown(err error) bool {
	var ce commitError
	if !errors.As(err, &ce) {
		return false
	}
	var pgErr *pgconn.PgError
	return !errors.As(err, &pgErr) // a SQLSTATE is Postgres's answer: it did not commit
}

// requestsKey is the primary key of the requests table. A concurrent call with the same request
// id loses on it; run again, it finds the winner's stored result (DESIGN §2).
const requestsKey = "requests_pkey"

// retryable says whether a transaction that failed with err should be run again. The caller's
// own cancellation is handled before this is asked.
func retryable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", // serialization_failure
			"40P01", // deadlock_detected
			"25006", // read_only_sql_transaction: the member answering no longer writes
			"57P01", // admin_shutdown
			"57P02", // crash_shutdown
			"57P03": // cannot_connect_now
			return true
		case "23505": // unique_violation: only the request id's is a race to settle by re-reading
			return pgErr.ConstraintName == requestsKey
		}
		return pgErr.Code[:2] == "08" // connection_exception
	}
	var ce commitError
	var cl connLostError
	var at attemptTimeoutError
	if errors.As(err, &ce) || errors.As(err, &cl) || errors.As(err, &at) {
		return true // nothing committed, or the outcome is unknown and fn is keyed
	}
	return connectionLost(err)
}

// connectionLost recognises errors that mean the connection to the pooler or the server failed,
// as opposed to an error of the caller's own.
func connectionLost(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var ne net.Error
	var connectErr *pgconn.ConnectError
	return errors.As(err, &ne) || errors.As(err, &connectErr) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || pgconn.SafeToRetry(err) || pgconn.Timeout(err)
}

// backoff is exponential with full jitter, from 100 ms up to 5 s.
func backoff(attempt int) time.Duration {
	limit := 100 * time.Millisecond << min(attempt-1, 6)
	limit = min(limit, 5*time.Second)
	return time.Duration(rand.Int64N(int64(limit))) + time.Millisecond
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
