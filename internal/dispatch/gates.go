package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/store"
)

// gateCheckEvery: how often a pull request in review has its merge gate read.
const gateCheckEvery = 2 * time.Minute

// checkGates records the merge gate (reviews.Gate) of the pull requests of open claims in review
// that no round is fixing, each at most every gateCheckEvery, so that the status page, which
// reads only the store, can say which are ready to land. Nothing is decided by the record: the
// gate is read again when a maintainer merges. Runs with the dispatcher off too.
func (d *Dispatcher) checkGates(ctx context.Context) error {
	type due struct {
		claim, repo string
		pull        int
	}
	var dues []due
	if err := d.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			select c.id::text, c.repo, c.pull_number from claims c
			 where c.closed_at is null and c.state = 'review' and c.pull_number is not null and c.fix_base_sha is null
			   and (c.gate_checked_at is null or c.gate_checked_at < now() - make_interval(secs => $1))
			   and `+store.WriteAllowedSQL("c.repo", "c.issue")+`
			 order by c.gate_checked_at nulls first limit 20`, gateCheckEvery.Seconds())
		if err != nil {
			return err
		}
		dues, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
			var x due
			return x, r.Scan(&x.claim, &x.repo, &x.pull)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, x := range dues {
		var record *string // null: the gate could not be read, so nothing is known
		checks, err := reviews.Gate(ctx, d.Store, d.GitHub, x.repo, x.pull)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s pull %d: reading its merge gate: %w", x.repo, x.pull, err))
		} else {
			b, err := json.Marshal(checks)
			if err != nil {
				return err
			}
			s := string(b)
			record = &s
		}
		errs = append(errs, d.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update claims set gate_checked_at = now(), gate_checks = $2::jsonb
				 where id = $1::uuid and closed_at is null`, x.claim, record)
			return err
		}))
	}
	return errors.Join(errs...)
}
