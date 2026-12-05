package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// LiveWithin is how recently a server must have touched its deployment row to count as live.
const LiveWithin = 2 * time.Minute

// ClaimDeployment records that the session's schema belongs to its deployment, or refuses: a
// schema written by one deployment is never run by another (DESIGN §5).
func (s *Store) ClaimDeployment(ctx context.Context) error {
	if s.session.Deployment == "" {
		return errors.New("store: a server needs a deployment id")
	}
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// A schema that is missing, unmigrated or not granted is skipped by the search path, and
		// the tables would silently be public's: refuse instead.
		var current string
		if err := tx.QueryRow(ctx, `select coalesce(current_schema(), '')`).Scan(&current); err != nil {
			return err
		}
		var migrated bool
		if err := tx.QueryRow(ctx, `select to_regclass($1) is not null and to_regclass($2) is not null`,
			pgx.Identifier{s.schema(), "schema_migrations"}.Sanitize(), pgx.Identifier{s.schema(), "deployment"}.Sanitize()).Scan(&migrated); err != nil {
			return err
		}
		if current != s.schema() || !migrated {
			return fmt.Errorf("store: schema %q is not usable here (the search path resolves to %q; migrated: %v); migrate it first",
				s.schema(), current, migrated)
		}
		if _, err := tx.Exec(ctx, `insert into deployment (id) values ($1) on conflict do nothing`, s.session.Deployment); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRow(ctx, `select id from deployment`).Scan(&owner); err != nil {
			return err
		}
		if owner != s.session.Deployment {
			return fmt.Errorf("store: schema %q belongs to deployment %q, not %q", s.schema(), owner, s.session.Deployment)
		}
		_, err := tx.Exec(ctx, `update deployment set seen_at = now()`)
		return err
	})
}

// TouchDeployment marks the deployment live; a running server calls it as it renews its lease.
func (s *Store) TouchDeployment(ctx context.Context) error {
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update deployment set seen_at = now() where id = $1`, s.session.Deployment)
		return err
	})
}

// LeaveDeployment marks the deployment no longer live (a graceful stop), so that the test suite
// need not wait LiveWithin. The row stays: the schema still belongs to the deployment.
func (s *Store) LeaveDeployment(ctx context.Context) error {
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `update deployment set seen_at = '-infinity' where id = $1`, s.session.Deployment)
		return err
	})
}

// LiveDeployments lists, across every schema of the database, the deployments whose server
// touched them within LiveWithin ("schema: id"). The test suite refuses to run when there are any.
func (s *Store) LiveDeployments(ctx context.Context) ([]string, error) {
	return s.LiveDeploymentsWithin(ctx, LiveWithin)
}

// LiveDeploymentsWithin is LiveDeployments for another window. Each schema is read under a
// savepoint of one transaction: a schema dropped between the listing and its read (the store's
// own tests make and drop schemas) is gone, not an error.
func (s *Store) LiveDeploymentsWithin(ctx context.Context, within time.Duration) ([]string, error) {
	var live []string
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		live = nil
		rows, err := tx.Query(ctx, `select n.nspname from pg_class c join pg_namespace n on n.oid = c.relnamespace
			where c.relname = 'deployment' and c.relkind = 'r' order by 1`)
		if err != nil {
			return err
		}
		schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, schema := range schemas {
			ids, err := liveIn(ctx, tx, schema, within)
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000") { // undefined table, schema
				continue
			}
			if err != nil {
				return err
			}
			for _, id := range ids {
				live = append(live, schema+": "+id)
			}
		}
		return nil
	})
	return live, err
}

// liveIn reads one schema's live deployments under a savepoint, so that its failure leaves the
// transaction usable.
func liveIn(ctx context.Context, tx pgx.Tx, schema string, within time.Duration) ([]string, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := sp.Query(ctx, `select id from `+pgx.Identifier{schema, "deployment"}.Sanitize()+`
		where seen_at > now() - make_interval(secs => $1)`, within.Seconds())
	if err == nil {
		var ids []string
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err == nil {
			return ids, sp.Commit(ctx)
		}
	}
	_ = sp.Rollback(ctx)
	return nil, err
}

func (s *Store) schema() string {
	if s.session.Schema == "" {
		return "public"
	}
	return s.session.Schema
}
