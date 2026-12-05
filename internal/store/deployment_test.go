package store_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// A deployment row in any schema of the database is found by the check the test suite runs before
// it starts. (Dated in the past, so that the suite running alongside is not refused.)
func TestLiveDeploymentsAreFoundInEverySchema(t *testing.T) {
	app := storetest.Open(t)
	ctx := context.Background()
	owner, err := store.Open(ctx, os.Getenv("TEST_DATABASE_URL_MIGRATIONS"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close) // after the schema is dropped (cleanups run last first)
	name := storetest.Name(t)
	schema := "t_live_" + name[len(name)-8:] // the random part
	sch := pgx.Identifier{schema}.Sanitize()
	run := func(s *store.Store, q string) {
		t.Helper()
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	run(owner, `create schema `+sch+`; create table `+sch+`.deployment (id text primary key, seen_at timestamptz not null);
		grant usage on schema `+sch+` to current_user; insert into `+sch+`.deployment values ('main-e2e', now() - interval '10 minutes')`)
	t.Cleanup(func() { run(owner, `drop schema `+sch+` cascade`) })
	var db string
	if err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select current_database()`).Scan(&db)
	}); err != nil {
		t.Fatal(err)
	}
	run(owner, `grant usage on schema `+sch+` to `+pgx.Identifier{db + "_app"}.Sanitize()+`; grant select on `+sch+`.deployment to `+pgx.Identifier{db + "_app"}.Sanitize())
	found, err := app.LiveDeploymentsWithin(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(found, schema+": main-e2e") {
		t.Fatalf("not found: %v", found)
	}
	if found, _ := app.LiveDeploymentsWithin(ctx, time.Minute); slices.Contains(found, schema+": main-e2e") {
		t.Fatal("a deployment last seen 10 minutes ago counts as live within a minute")
	}
}

// A schema that does not exist is skipped by the search path, and its tables would be public's:
// claiming it is refused.
func TestMissingSchemaIsRefused(t *testing.T) {
	app := storetest.Open(t)
	id := "test-missing-schema-" + storetest.Name(t)[len("test-"):][:6]
	s := app.WithSession(store.Session{Schema: "no_such_schema_" + id[len(id)-6:], Deployment: id})
	t.Cleanup(func() { // were the check gone, the claim would land in public and stop the suite
		_ = app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `delete from deployment where id = $1`, id)
			return err
		})
	})
	err := s.ClaimDeployment(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("want a refusal, got %v", err)
	}
}

// write_allowed: a fork's pull request with a claim's branch name is not the claim's.
func TestForkPullRequestIsOutsideTheScope(t *testing.T) {
	app := storetest.Open(t)
	ctx := context.Background()
	repo := "t/" + storetest.Name(t)
	scoped := app.WithSession(store.Session{Deployment: "test", WriteScope: `[{"repository": "` + repo + `", "only_label": "e2e-test"}]`})
	run := func(q string, args ...any) {
		t.Helper()
		if err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err }); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		run(`delete from pull_requests where repo = $1`, repo)
		run(`delete from claims where repo = $1`, repo)
		run(`delete from issues where repo = $1`, repo)
		run(`delete from agents where name = $1`, "a-"+repo[len(repo)-8:])
	})
	agent := "a-" + repo[len(repo)-8:]
	run(`insert into agents (name, provider, token_hash) values ($1, 'claude', 'x')`, agent)
	run(`insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, 1, 1, 'I_1', 't', '', 'open', '{e2e-test}', false, now(), now())`, repo)
	run(`insert into claims (repo, issue, agent, state, branch, lease_until) values ($1, 1, $2, 'working', '1-work', now() + interval '1 hour')`, repo, agent)
	run(`insert into pull_requests (repo, number, state, head_ref, head_repo, body, updated_at) values
		($1, 2, 'open', '1-work', $1, '', now()), ($1, 3, 'open', '1-work', 'someone/fork', '', now())`, repo)
	allowed := func(n int) bool {
		var ok bool
		if err := scoped.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select `+store.WriteAllowedSQL("$1::text", "$2::int"), repo, n).Scan(&ok)
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !allowed(2) || allowed(3) {
		t.Fatalf("the claim's own PR %v (want true), a fork's PR %v (want false)", allowed(2), allowed(3))
	}
}

// A schema that exists but holds no tables of ours (a migration failed after it was made) is
// refused too: Postgres would find public's tables through the search path.
func TestEmptySchemaIsRefused(t *testing.T) {
	app := storetest.Open(t)
	ctx := context.Background()
	owner, err := store.Open(ctx, os.Getenv("TEST_DATABASE_URL_MIGRATIONS"))
	if err != nil {
		t.Fatal(err)
	}
	name := storetest.Name(t)
	schema := "t_empty_" + name[len(name)-8:]
	run := func(s *store.Store, q string) {
		t.Helper()
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	var db string
	if err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select current_database()`).Scan(&db)
	}); err != nil {
		t.Fatal(err)
	}
	sch := pgx.Identifier{schema}.Sanitize()
	run(owner, `create schema `+sch+`; grant usage on schema `+sch+` to `+pgx.Identifier{db + "_app"}.Sanitize())
	t.Cleanup(func() { run(owner, `drop schema `+sch+` cascade`); owner.Close() })
	id := "test-empty-" + name[len(name)-8:]
	t.Cleanup(func() { run(app, `delete from deployment where id = '`+id+`'`) })
	err = app.WithSession(store.Session{Schema: schema, Deployment: id}).ClaimDeployment(ctx)
	if err == nil || !strings.Contains(err.Error(), "migrated: false") {
		t.Fatalf("want a refusal, got %v", err)
	}
}
