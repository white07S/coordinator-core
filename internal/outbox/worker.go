package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
)

// Worker delivers the outbox. There is one, on the leader (DESIGN §3).
type Worker struct {
	Store  *store.Store
	GitHub *github.Client
	Leader *leader.Lease
	Log    *slog.Logger
	// Land delivers a Land row (internal/prflow's Lander): unknown says an earlier attempt may
	// have been applied. Without it, such a row is refused.
	Land func(ctx context.Context, repo github.Repo, pull int, a Land, key string, unknown bool) (any, error)

	// RowLease is how long a taken row is held; renewed just before the send. Default 2 min.
	RowLease time.Duration
	// Settle is how long to wait after an unknown outcome before checking whether a comment or an
	// issue arrived after all (GitHub's lists lag). Default 60 s.
	Settle time.Duration
	// Idle is the wait when nothing is due. Default 1 s.
	Idle time.Duration
	// Scopes limits the worker to order keys starting with one of them. Production leaves it
	// empty; tests share one database and set their own prefixes.
	Scopes []string

	beforeRenew func() // tests: runs at the start of each pre-write renewal
}

func (w *Worker) defaults() {
	if w.RowLease == 0 {
		w.RowLease = 2 * time.Minute
	}
	if w.Settle == 0 {
		w.Settle = time.Minute
	}
	if w.Idle == 0 {
		w.Idle = time.Second
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
}

// Run delivers until ctx ends. A failed round is logged and tried again; losing the leader lease
// makes it wait until the lease is held again.
func (w *Worker) Run(ctx context.Context) error {
	w.defaults()
	var checked time.Time
	for ctx.Err() == nil {
		if time.Since(checked) > time.Minute {
			checked = time.Now()
			w.reportForeign(ctx)
		}
		did, err := w.DeliverOne(ctx)
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, leader.ErrNotLeader) {
			w.Log.Warn("outbox: delivery round failed", "err", err)
		}
		if !did || err != nil {
			wait(ctx, w.Idle)
		}
	}
	return ctx.Err()
}

// row is a taken outbox row.
type row struct {
	id       int64
	orderKey string
	idemKey  string
	kind     string
	field    *string
	env      envelope
	unknown  bool
	attempts int
	created  time.Time
}

// DeliverOne delivers the next due row, if any, and reports whether it took one.
func (w *Worker) DeliverOne(ctx context.Context) (bool, error) {
	w.defaults()
	// Long waits happen before a row is taken, never while holding one (DESIGN §3).
	wait(ctx, time.Until(w.GitHub.PausedUntil()))
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	r, err := w.take(ctx)
	if err != nil || r == nil {
		return false, err
	}
	// Every write of this delivery is preceded, after any wait, by the renewal (DESIGN §3).
	sendCtx := github.WithBeforeWrite(ctx, func(ctx context.Context) error { return w.renew(ctx, r) })
	res, err := w.deliver(sendCtx, r)
	if ctx.Err() != nil {
		// Shutting down in the middle of a delivery: hand the row back; something may have been
		// sent, so the next attempt waits the settle time and checks first.
		cctx, cancel := cleanup(ctx)
		defer cancel()
		return true, w.giveBack(cctx, r, "shutdown during delivery", true, w.Settle)
	}
	var notSent *github.NotSentError
	switch {
	case errors.As(err, &notSent) && (errors.Is(err, errSuperseded) || errors.Is(err, errHeld)):
		return true, nil // finished in renew, without a write
	case errors.As(err, &notSent):
		// The row is no longer ours, or leadership is gone, or the database failed: nothing more
		// was sent. Hand it back if still ours (earlier writes of this delivery may have gone).
		w.Log.Info("outbox: delivery stopped before a write", "row", r.id, "err", err)
		cctx, cancel := cleanup(ctx)
		defer cancel()
		if gerr := w.giveBack(cctx, r, err.Error(), true, w.Settle); gerr != nil && !errors.Is(gerr, leader.ErrNotLeader) {
			return true, gerr
		}
		return true, nil
	case err != nil:
		return true, w.failed(ctx, r, err)
	}
	return true, w.done(ctx, r, res)
}

type scopeVerdict int

const (
	inScope scopeVerdict = iota
	outOfScope
	scopeNotKnown // a link's other issue is not in the mirror yet
)

// scopeOf decides whether a row may be written under the transaction's write scope (DESIGN §3):
// its issue, and for a link (blocked-by, sub-issue) the other issue too, which the write changes
// as well. Unscoped (the test suite), everything is in scope.
func scopeOf(ctx context.Context, tx pgx.Tx, r *row) (scopeVerdict, error) {
	var scoped, allowed bool
	if err := tx.QueryRow(ctx, `select nullif(current_setting('coordinator.write_scope', true), '') is not null,
		`+store.WriteAllowedSQL("$1::text", "$2::int"), r.env.Repo, r.env.Issue).Scan(&scoped, &allowed); err != nil {
		return 0, err
	}
	if !allowed {
		return outOfScope, nil
	}
	if !scoped {
		return inScope, nil
	}
	var other int64
	switch r.kind {
	case KindBlockedBy:
		var a BlockedBy
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return 0, err
		}
		other = a.BlockerID
	case KindSubIssue:
		var a SubIssue
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return 0, err
		}
		other = a.SubID
	default:
		return inScope, nil
	}
	err := tx.QueryRow(ctx, `select `+store.WriteAllowedSQL("o.repo", "o.number")+` from issues o where o.database_id = $1 limit 1`, other).Scan(&allowed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return scopeNotKnown, nil
	case err != nil:
		return 0, err
	case !allowed:
		return outOfScope, nil
	}
	return inScope, nil
}

// unmirroredLinkWait is how long a link waits for its other issue to appear in the mirror.
const unmirroredLinkWait = time.Hour

// hold records a row outside the write scope: what would have been written, never sent. owner,
// when set, is the lease holder the row must still be in flight with (in renew); it reports
// whether the row was held.
func hold(ctx context.Context, tx pgx.Tx, r *row, owner string, log *slog.Logger) (bool, error) {
	reason := "outside the write scope: recorded, not sent"
	if r.unknown {
		reason += " (an earlier attempt's outcome is unknown: it may have been sent before)"
	}
	tag, err := tx.Exec(ctx, `update outbox set state = 'held', lease_owner = null, lease_until = null, last_error = $2
		where id = $1 and ($3 = '' or (state = 'inflight' and lease_owner = nullif($3, '')::uuid))`, r.id, reason, owner)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	log.Info("outbox: held outside the write scope (would write)", "row", r.id, "kind", r.kind,
		"repo", r.env.Repo, "issue", r.env.Issue, "reason", reason)
	return true, nil
}

// reportForeign logs, as an error, rows waiting that another deployment wrote: they are never
// sent from here, and their presence means a database is shared that must not be (DESIGN §5).
func (w *Worker) reportForeign(ctx context.Context) {
	type foreign struct {
		deployment string
		rows       int
	}
	var found []foreign
	err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select coalesce(o.deployment, '(none)'), count(*)::int from outbox o
			where o.state in ('pending', 'inflight') and o.deployment is distinct from nullif($2, '')
			  and `+scopeFilter+` group by 1`, w.Scopes, w.Store.Session().Deployment)
		if err != nil {
			return err
		}
		found, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (foreign, error) {
			var f foreign
			return f, r.Scan(&f.deployment, &f.rows)
		})
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			w.Log.Warn("outbox: counting other deployments' rows failed", "err", err)
		}
		return
	}
	for _, f := range found {
		w.Log.Error("outbox: refusing rows of another deployment; this database must not be shared",
			"deployment", f.deployment, "rows", f.rows, "mine", w.Store.Session().Deployment)
	}
}

// scopeFilter keeps rows whose order key starts with one of the scopes ($1); no scopes (nil or
// empty: production) keeps every row.
const scopeFilter = `(coalesce(cardinality($1::text[]), 0) = 0 or
	exists (select 1 from unnest($1::text[]) p(prefix) where o.order_key like p.prefix || '%'))`

// cleanup is the context for handing a row back after ctx ended: it outlives ctx, but only
// briefly, so a stop never waits on a database that is down. A row not handed back stays in
// flight until its row lease ends; it is then taken again, and every comment and issue is looked
// for by its marker before it is written, so nothing is repeated.
func cleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// errSuperseded and errNotHolder end a delivery before a write.
var (
	errSuperseded = errors.New("outbox: a newer row of the field supersedes this one")
	errNotHolder  = errors.New("outbox: the row's lease is no longer ours")
	errHeld       = errors.New("outbox: outside the write scope: held")
)

// take marks the next due row as in flight and returns it.
func (w *Worker) take(ctx context.Context) (*row, error) {
	var r *row
	err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		r = nil
		if err := w.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		var x row
		for {
			x = row{} // nothing of a held row may carry over to the next
			var payload []byte
			// Only this deployment's rows (a row written by another, e.g. the test suite in a
			// database it should never have shared, is never sent; Run logs it). A held row is
			// final: it never blocks the rows after it.
			err := tx.QueryRow(ctx, `
			select o.id, o.order_key, o.idem_key, o.kind, o.field, o.payload, o.outcome_unknown, o.attempts, o.created_at
			  from outbox o
			 where (o.state = 'pending' or (o.state = 'inflight' and o.lease_until < now()))
			   and o.next_attempt_at <= now()
			   and o.deployment is not distinct from nullif($2, '')
			   and `+scopeFilter+`
			   and not exists (select 1 from outbox p
			                    where p.order_key = o.order_key and p.id < o.id and p.state not in ('done', 'held')
			                      and p.deployment is not distinct from o.deployment)
			 order by o.id
			 for update skip locked
			 limit 1`, w.Scopes, w.Store.Session().Deployment).Scan(&x.id, &x.orderKey, &x.idemKey, &x.kind, &x.field, &payload, &x.unknown, &x.attempts, &x.created)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := json.Unmarshal(payload, &x.env); err != nil {
				return fmt.Errorf("outbox: row %d: payload: %w", x.id, err)
			}
			// The write scope, checked against the mirror as it is now (and again before each
			// write, in renew).
			verdict, err := scopeOf(ctx, tx, &x)
			if err != nil {
				return err
			}
			if verdict == inScope {
				break
			}
			if verdict == scopeNotKnown && time.Since(x.created) < unmirroredLinkWait {
				// The other issue is not mirrored yet: later.
				if _, err := tx.Exec(ctx, `update outbox set next_attempt_at = now() + interval '1 minute' where id = $1`, x.id); err != nil {
					return err
				}
				continue
			}
			// Outside the scope, or a link to an issue never mirrored (a repository not
			// watched, a deleted or transferred issue): no repository outside the mirror is in
			// scope.
			if _, err := hold(ctx, tx, &x, "", w.Log); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `update outbox set state = 'inflight', lease_owner = $2::uuid,
			lease_until = now() + make_interval(secs => $3) where id = $1`, x.id, w.Leader.Me(), w.RowLease.Seconds()); err != nil {
			return err
		}
		r = &x
		return nil
	})
	return r, err
}

// renew runs immediately before each write is sent, after any wait. A field write that a newer
// row of the same field supersedes is finished without sending (the newer row carries the newer
// value): errSuperseded. Otherwise the row's lease is renewed and the row marked as possibly sent,
// so that whoever takes it next (after a crash or a lost lease) treats its outcome as unknown; if
// the row is no longer ours: errNotHolder.
func (w *Worker) renew(ctx context.Context, r *row) error {
	if w.beforeRenew != nil {
		w.beforeRenew()
	}
	// The verdict leaves the transaction as a value: returning it as an error would roll back the
	// marking of a superseded row.
	var verdict error
	err := w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		verdict = nil
		if err := w.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		if r.field != nil {
			var superseded bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from outbox
				where order_key = $1 and field = $2 and id > $3)`, r.orderKey, *r.field, r.id).Scan(&superseded); err != nil {
				return err
			}
			if superseded {
				tag, err := tx.Exec(ctx, `update outbox set state = 'done', done_at = now(), lease_owner = null,
					lease_until = null, result = '{"superseded": true}' where id = $1 and lease_owner = $2::uuid`, r.id, w.Leader.Me())
				if err != nil {
					return err
				}
				verdict = errSuperseded
				if tag.RowsAffected() == 0 {
					verdict = errNotHolder
				}
				return nil
			}
		}
		// The scope again, just before this write: a label may have gone during a wait.
		switch v, err := scopeOf(ctx, tx, r); {
		case err != nil:
			return err
		case v == outOfScope || v == scopeNotKnown:
			// At take the row was inside; now it is not (a label went, or the link's other
			// issue left the mirror): stop here.
			held, err := hold(ctx, tx, r, w.Leader.Me(), w.Log)
			if err != nil {
				return err
			}
			verdict = errHeld
			if !held {
				verdict = errNotHolder
			}
			return nil
		}
		tag, err := tx.Exec(ctx, `update outbox set lease_until = now() + make_interval(secs => $3), outcome_unknown = true
			where id = $1 and state = 'inflight' and lease_owner = $2::uuid and lease_until > now()`,
			r.id, w.Leader.Me(), w.RowLease.Seconds())
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			verdict = errNotHolder
		}
		return nil
	})
	if err != nil {
		return err
	}
	return verdict
}

// result is what a delivery returns: the row's result, and for a field write the value written
// and GitHub's clock at the reply.
type result struct {
	data  any
	value string
	at    time.Time
}

// done records a delivered row; for a field write, its confirmed value and time (DESIGN §1).
func (w *Worker) done(ctx context.Context, r *row, res result) error {
	data, err := json.Marshal(res.data)
	if err != nil {
		return err
	}
	return w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := w.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		// Whoever holds the row now, it has been delivered.
		if _, err := tx.Exec(ctx, `update outbox set state = 'done', done_at = now(), lease_owner = null,
			lease_until = null, result = $2, attempts = attempts + 1 where id = $1 and state <> 'done'`, r.id, string(data)); err != nil {
			return err
		}
		if r.field == nil || res.at.IsZero() {
			return nil
		}
		// written_at is GitHub's clock (for ordering against GitHub's timestamps), confirmed_at the
		// database's (for durations against now()).
		_, err := tx.Exec(ctx, `insert into field_writes (repo, issue, field, written_value, written_at, confirmed_at)
			values ($1, $2, $3, $4, $5, now())
			on conflict (repo, issue, field) do update
			   set written_value = excluded.written_value, written_at = excluded.written_at, confirmed_at = now()
			 where field_writes.written_at <= excluded.written_at`,
			r.env.Repo, r.env.Issue, *r.field, res.value, res.at)
		return err
	})
}

// failed records a failed delivery: retried later, or dead.
func (w *Worker) failed(ctx context.Context, r *row, err error) error {
	switch {
	case github.IsOutcome(err, github.RateLimited):
		// Not applied. The client's pause holds the next attempt back.
		return w.giveBack(ctx, r, err.Error(), r.unknown, 0)
	case github.IsOutcome(err, github.Refused):
		w.Log.Error("outbox: write refused; the issue's later writes wait for the owner",
			"row", r.id, "order_key", r.orderKey, "kind", r.kind, "err", err)
		return w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := w.Leader.Guard(ctx, tx); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update outbox set state = 'dead', lease_owner = null, lease_until = null,
				last_error = $2, attempts = attempts + 1 where id = $1 and state = 'inflight'`, r.id, err.Error()); err != nil {
				return err
			}
			detail, _ := json.Marshal(map[string]any{"row": r.id, "kind": r.kind, "order_key": r.orderKey, "error": err.Error()})
			_, xerr := tx.Exec(ctx, `insert into audit_log (actor, action, repo, issue, detail)
				values ('outbox', 'write.dead', $1, nullif($2, 0), $3)`, r.env.Repo, r.env.Issue, string(detail))
			return xerr
		})
	default:
		// Unknown (no answer, 5xx, an undecodable reply): it may have been applied. Retry after
		// the settle time, checking first where a repeat would not be harmless.
		delay := max(w.Settle, backoff(r.attempts+1))
		return w.giveBack(ctx, r, err.Error(), true, delay)
	}
}

// giveBack returns a row to pending, to be tried again after delay.
func (w *Worker) giveBack(ctx context.Context, r *row, reason string, unknown bool, delay time.Duration) error {
	return w.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := w.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update outbox set state = 'pending', lease_owner = null, lease_until = null,
			outcome_unknown = $3, last_error = $4, attempts = attempts + 1,
			next_attempt_at = now() + make_interval(secs => $5)
			where id = $1 and state = 'inflight' and lease_owner = $2::uuid`,
			r.id, w.Leader.Me(), unknown, reason, delay.Seconds())
		return err
	})
}

// backoff is exponential with full jitter, 2 s to 10 min.
func backoff(attempt int) time.Duration {
	limit := 2 * time.Second << min(attempt-1, 9)
	limit = min(limit, 10*time.Minute)
	return time.Duration(rand.Int64N(int64(limit))) + time.Second
}

func wait(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
