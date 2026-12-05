// Package storetest opens coordinator_test for tests in other packages: migrated once per test
// binary, through the pooler (TEST_DATABASE_URL*, from .env via `just`, or from CI).
package storetest

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

var (
	once sync.Once
	app  *store.Store
	err  error
)

// Open returns the app role's store, migrated. Without the environment it skips the test
// locally and fails it in CI.
func Open(t testing.TB) *store.Store {
	t.Helper()
	appURL, ownerURL := os.Getenv("TEST_DATABASE_URL"), os.Getenv("TEST_DATABASE_URL_MIGRATIONS")
	if appURL == "" || ownerURL == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL* not set in CI")
		}
		t.Skip("TEST_DATABASE_URL* not set; run with `just test`")
	}
	once.Do(func() {
		ctx := context.Background()
		if app, err = store.Open(ctx, appURL); err != nil {
			return
		}
		// The suite's rows are stamped "test"; a live server delivers only its own deployment's.
		app = app.WithSession(store.Session{Deployment: "test"})
		if err = RefuseLive(ctx, app); err != nil { // before migrating anything
			return
		}
		var owner *store.Store
		if owner, err = store.Open(ctx, ownerURL); err != nil {
			return
		}
		defer owner.Close()
		_, err = owner.Migrate(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	// And on every Open: a server started while the suite runs stops the rest of it.
	if err := RefuseLive(context.Background(), app); err != nil {
		t.Fatal(err)
	}
	return app
}

// RefuseLive is the suite's check: it refuses a database where a live coordinator runs (any
// schema), because the suite and a server holding a real token must never share one (DESIGN §5).
func RefuseLive(ctx context.Context, s *store.Store) error {
	live, err := s.LiveDeployments(ctx)
	if err != nil {
		return err
	}
	if len(live) > 0 {
		return fmt.Errorf("storetest: refusing to run: a live coordinator uses this database (%s); "+
			"stop it, or give it a database of its own", strings.Join(live, ", "))
	}
	return nil
}

// Name returns a name no other test or run uses: tests share one database and are kept apart by
// key (a repository, an order key, a leader name).
func Name(t testing.TB) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	n := strings.NewReplacer("/", "-", " ", "-").Replace(strings.ToLower(t.Name()))
	return fmt.Sprintf("test-%s-%x", n, b)
}

var (
	schemasMu sync.Mutex
	schemas   = map[string]*store.Store{}
)

// OpenSchema returns the app role's store on a schema of its own (schema plus this run's time
// and a random suffix), migrated once per test binary.
// For tables that cannot be kept apart by key (one row per provider: the budget's readings and
// gate), so that test packages running at the same time do not see each other's rows. One
// schema per package; its tests clear what they rely on.
func OpenSchema(t testing.TB, schema string) *store.Store {
	t.Helper()
	base := Open(t) // skips or fails as Open does; refuses a live database
	schemasMu.Lock()
	defer schemasMu.Unlock()
	if s, ok := schemas[schema]; ok {
		return s
	}
	ctx := context.Background()
	owner, err := store.Open(ctx, os.Getenv("TEST_DATABASE_URL_MIGRATIONS"))
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	// Each test binary has its own: two runs at once (two branches, an agent and a reviewer)
	// must not see each other's rows. Those of runs that ended long ago are dropped here.
	if err := dropOldSchemas(ctx, owner, schema); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	actual := fmt.Sprintf("%s_%d_%x", schema, time.Now().Unix(), b)
	owner = owner.WithSession(store.Session{Schema: actual})
	if _, err := owner.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s := base.WithSession(store.Session{Schema: actual, Deployment: "test"})
	if err := RefuseLive(ctx, s); err != nil {
		t.Fatal(err)
	}
	schemas[schema] = s
	return s
}

// dropOldSchemas drops the schemas of earlier runs (named <schema>_<unix time>_<hex>) started
// more than 30 minutes ago: a test binary stops at its 10-minute timeout.
func dropOldSchemas(ctx context.Context, owner *store.Store, schema string) error {
	return owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select nspname from pg_namespace where starts_with(nspname, $1 || '_')`, schema)
		if err != nil {
			return err
		}
		names, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, n := range names {
			parts := strings.Split(strings.TrimPrefix(n, schema+"_"), "_")
			started, err := strconv.ParseInt(parts[0], 10, 64)
			if len(parts) != 2 || err != nil || time.Since(time.Unix(started, 0)) < 30*time.Minute {
				continue
			}
			if _, err := tx.Exec(ctx, `drop schema `+pgx.Identifier{n}.Sanitize()+` cascade`); err != nil {
				return err
			}
		}
		return nil
	})
}
