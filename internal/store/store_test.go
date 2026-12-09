package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/white07S/coordinator-core/internal/store/faultproxy"
)

// The tests run against coordinator_test through the pooler (TEST_DATABASE_URL*, from .env via
// `just`, or from CI). Test data is kept apart by key, not by schema or truncation: each test
// uses its own repository name, so runs by several agents at once do not meet.
var (
	ownerURL, appURL, roURL string
	owner, app, ro          *Store
)

func TestMain(m *testing.M) {
	ownerURL = os.Getenv("TEST_DATABASE_URL_MIGRATIONS")
	appURL = os.Getenv("TEST_DATABASE_URL")
	roURL = os.Getenv("TEST_DATABASE_URL_READONLY")
	if ownerURL == "" || appURL == "" || roURL == "" {
		if os.Getenv("CI") != "" {
			fmt.Println("store: TEST_DATABASE_URL* not set in CI")
			os.Exit(1)
		}
		fmt.Println("store: TEST_DATABASE_URL* not set; database tests skipped (run them with `just test`)")
		os.Exit(0)
	}
	ctx := context.Background()
	var err error
	if owner, err = Open(ctx, ownerURL); err == nil {
		var live []string // as storetest.RefuseLive (which this package cannot import)
		if live, err = owner.LiveDeployments(ctx); err == nil && len(live) > 0 {
			err = fmt.Errorf("refusing to run: a live coordinator uses this database (%v)", live)
		}
	}
	if err == nil {
		if _, err = owner.Migrate(ctx); err == nil {
			if app, err = Open(ctx, appURL); err == nil {
				ro, err = Open(ctx, roURL)
			}
		}
	}
	if err != nil {
		fmt.Println("store: setup:", err)
		os.Exit(1)
	}
	code := m.Run()
	owner.Close()
	app.Close()
	ro.Close()
	os.Exit(code)
}

func testRepo(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("test/%s-%x", strings.ToLower(t.Name()), randomBytes(4))
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func randomUUID() string {
	b := randomBytes(16)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// testAgent inserts an agent with a random name and token hash.
func testAgent(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("test-agent-%x", randomBytes(4))
	err := app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(),
			`insert into agents (name, provider, token_hash) values ($1, 'other', $2)`, name, randomBytes(32))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestMigrateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	applied, err := owner.Migrate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 0 {
		t.Fatalf("second run applied %v", applied)
	}
	// coordinator_test is shared by every branch at once, and migrations only add, so the
	// database may already carry a newer branch's migration: at least this program's version.
	// (CheckSchema in production still refuses a newer schema; compareSchema is tested below.)
	v, err := owner.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v < LatestVersion() {
		t.Fatalf("schema at %d after migrating, program at %d", v, LatestVersion())
	}
}

// The server's start-up path on a database of its own (CI's: fresh, no other branch): CheckSchema
// accepts the schema Migrate made, and refuses one that is newer or older than the program.
func TestCheckSchemaOnAPrivateDatabase(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("needs a database no other branch shares: runs in CI")
	}
	ctx := context.Background()
	if err := owner.CheckSchema(ctx); err != nil {
		t.Fatalf("fresh database after Migrate: %v", err)
	}
	set := func(sql string) {
		t.Helper()
		if err := owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	set(`insert into schema_migrations (version, name, checksum) values (9999, 'future', '')`)
	if err := owner.CheckSchema(ctx); !errors.Is(err, ErrSchemaNewer) {
		t.Errorf("a newer schema: %v", err)
	}
	set(`delete from schema_migrations where version = 9999`)
	var last struct {
		name, checksum string
	}
	if err := owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select name, checksum from schema_migrations where version = $1`, LatestVersion()).Scan(&last.name, &last.checksum)
	}); err != nil {
		t.Fatal(err)
	}
	set(fmt.Sprintf(`delete from schema_migrations where version = %d`, LatestVersion()))
	if err := owner.CheckSchema(ctx); !errors.Is(err, ErrSchemaOlder) {
		t.Errorf("an older schema: %v", err)
	}
	if err := owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into schema_migrations (version, name, checksum) values ($1, $2, $3)`, LatestVersion(), last.name, last.checksum)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentMigratorsApplyOnce(t *testing.T) {
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := owner.Migrate(ctx)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from schema_migrations`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	if want := len(knownMigrations()); n < want { // at least: the shared database may carry other branches' migrations
		t.Fatalf("schema_migrations has %d rows, want at least %d", n, want)
	}
}

func TestCompareSchema(t *testing.T) {
	if err := compareSchema([]int{1, 6}, []int{1, 2, 6}); !errors.Is(err, ErrSchemaOlder) {
		t.Fatalf("missing version below latest: %v", err)
	}
	if err := compareSchema([]int{1, 2, 6}, []int{1, 2, 6}); err != nil {
		t.Fatal(err) // a gap (3–5 belong to other branches) is fine
	}
	if err := compareSchema([]int{1, 2, 4, 6}, []int{1, 2, 6}); !errors.Is(err, ErrSchemaNewer) {
		t.Fatalf("a version the program does not know: %v", err)
	}
	if err := compareSchema([]int{1, 2}, []int{1, 2, 6}); !errors.Is(err, ErrSchemaOlder) {
		t.Fatalf("a version not applied: %v", err)
	}
}

// The database platform's check: every table of the project has row security
// and a policy. Any row is a refusal.
func TestEveryTableHasRowSecurity(t *testing.T) {
	ctx := context.Background()
	const check = `
select n.nspname || '.' || c.relname || ': ' || case when not c.relrowsecurity then 'row security is off' else 'no policy' end
from pg_class c join pg_namespace n on n.oid = c.relnamespace
where c.relkind in ('r', 'p')
  and n.nspname <> 'information_schema' and n.nspname !~ '^pg_'
  and c.relowner = (select datdba from pg_database where datname = current_database())
  and not exists (select 1 from pg_depend d where d.classid = 'pg_class'::regclass and d.objid = c.oid and d.deptype = 'e')
  and (not c.relrowsecurity or not exists (select 1 from pg_policy p where p.polrelid = c.oid))
order by 1`
	var refusals []string
	var tables int
	err := owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, check)
		if err != nil {
			return err
		}
		refusals, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `select count(*) from pg_tables where schemaname = 'public'`).Scan(&tables)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(refusals) > 0 {
		t.Fatalf("tables without row security or policy: %v", refusals)
	}
	if tables < 15 {
		t.Fatalf("only %d tables: did the migration run?", tables)
	}
}

// Row security with the policies: the app writes, the read-only role reads and cannot write.
func TestRolesSeeWhatTheyShould(t *testing.T) {
	ctx := context.Background()
	repo := testRepo(t)
	err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into audit_log (actor, action, repo) values ('test', 'roles', $1)`, repo)
		return err
	})
	if err != nil {
		t.Fatalf("app insert: %v", err)
	}
	var n int
	if err := ro.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from audit_log where repo = $1`, repo).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("ro read: n=%d err=%v", n, err)
	}
	err = ro.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into audit_log (actor, action, repo) values ('test', 'roles', $1)`, repo)
		return err
	})
	if sqlState(err) != "42501" { // insufficient_privilege
		t.Fatalf("ro insert: want permission denied, got %v", err)
	}
}

func TestPoolIsConfiguredForThePooler(t *testing.T) {
	cfg := app.pool.Config().ConnConfig
	if cfg.DefaultQueryExecMode != pgx.QueryExecModeExec || cfg.StatementCacheCapacity != 0 || cfg.DescriptionCacheCapacity != 0 {
		t.Fatalf("mode %v, statement cache %d, description cache %d",
			cfg.DefaultQueryExecMode, cfg.StatementCacheCapacity, cfg.DescriptionCacheCapacity)
	}
}

// DESIGN §5: no session state through the pooler. Scans the code and the migrations.
func TestNoSessionStateInSQL(t *testing.T) {
	forbidden := []struct {
		re   *regexp.Regexp
		what string
	}{
		// A statement starts at the start of a file, after a ";", or at an opening quote or
		// backtick; a SET elsewhere (UPDATE … SET on its own line) is not a session setting.
		{regexp.MustCompile(`(?i)(\A|[;"` + "`" + `])\s*set\s+(session\s+)?(\w+)`), "SET"},
		{regexp.MustCompile(`(?i)(\A|[;"` + "`" + `])\s*(listen|unlisten|notify)\s`), "LISTEN/NOTIFY"},
		{regexp.MustCompile(`(?i)pg_advisory_(un)?lock(_shared)?\s*\(`), "session advisory lock"},
		{regexp.MustCompile(`(?i)create\s+(temp|temporary)\s+table`), "temporary table"},
		{regexp.MustCompile(`(?i)(\A|[;"` + "`" + `])\s*prepare\s+\w+`), "PREPARE"},
		{regexp.MustCompile(`\.Prepare\(`), "named prepared statement"},
	}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if d.IsDir() || strings.HasSuffix(path, "_test.go") ||
			!(strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".sql")) {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, f := range forbidden {
			for _, m := range f.re.FindAllStringSubmatch(string(body), -1) {
				if f.what == "SET" && strings.EqualFold(m[3], "local") {
					continue
				}
				t.Errorf("%s: %s: %q", path, f.what, strings.TrimSpace(m[0]))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// At most one open claim per issue, whatever the number of racers (DESIGN §2).
func TestOneOpenClaimPerIssue(t *testing.T) {
	ctx := context.Background()
	repo, agent := testRepo(t), testAgent(t)
	const racers = 32
	var won, lost atomic.Int32
	var wg sync.WaitGroup
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `insert into claims (repo, issue, agent, state, lease_until)
					values ($1, 1, $2, 'working', now() + interval '15 minutes')`, repo, agent)
				return err
			})
			switch {
			case err == nil:
				won.Add(1)
			case sqlState(err) == "23505":
				lost.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 || lost.Load() != racers-1 {
		t.Fatalf("won %d, lost %d", won.Load(), lost.Load())
	}
	// Once closed, the issue can be claimed again; the fence of the new claim is larger.
	var fences []int64
	err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		fences = fences[:0]
		if _, err := tx.Exec(ctx, `update claims set closed_at = now(), close_reason = 'released'
			where repo = $1 and closed_at is null`, repo); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into claims (repo, issue, agent, state, lease_until)
			values ($1, 1, $2, 'working', now() + interval '15 minutes')`, repo, agent); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `select fence from claims where repo = $1 order by opened_at, closed_at nulls last`, repo)
		if err != nil {
			return err
		}
		fences, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fences) != 2 || fences[1] <= fences[0] {
		t.Fatalf("fences %v: the new claim's fence must be larger", fences)
	}
}

func TestClaimConstraints(t *testing.T) {
	ctx := context.Background()
	repo, agent := testRepo(t), testAgent(t)
	for _, c := range []struct{ name, sql string }{
		{"working without a lease", `insert into claims (repo, issue, agent, state) values ($1, 1, $2, 'working')`},
		{"review with a lease", `insert into claims (repo, issue, agent, state, lease_until) values ($1, 2, $2, 'review', now())`},
		{"closed without a reason", `insert into claims (repo, issue, agent, state, closed_at) values ($1, 3, $2, 'review', now())`},
	} {
		err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, c.sql, repo, agent)
			return err
		})
		if sqlState(err) != "23514" { // check_violation
			t.Errorf("%s: want a check violation, got %v", c.name, err)
		}
	}
}

func TestInTxRetriesOnlyWhatTheDatabaseCouldNotDecide(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		err       error
		wantCalls int
	}{
		{"serialization failure", &pgconn.PgError{Code: "40001"}, 3},
		{"deadlock", &pgconn.PgError{Code: "40P01"}, 3},
		{"writer moved", &pgconn.PgError{Code: "25006"}, 3},
		{"unique violation", &pgconn.PgError{Code: "23505"}, 1},
		{"caller's own error", errors.New("refused: stale fence"), 1},
	} {
		calls := 0
		err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			calls++
			if calls < 3 {
				return c.err
			}
			return nil
		})
		if calls != c.wantCalls {
			t.Errorf("%s: %d calls, want %d (err %v)", c.name, calls, c.wantCalls, err)
		}
		if c.wantCalls == 1 && !errors.Is(err, c.err) {
			t.Errorf("%s: error %v not returned as is", c.name, err)
		}
	}
}

// proxied opens a store that reaches the pooler through p.
func proxied(t *testing.T, p *faultproxy.Proxy) *Store {
	t.Helper()
	s, err := Open(context.Background(), p.URL(t, appURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// keyedInsert is a use case written as DESIGN §2 asks: it looks its request id up first, so
// running it twice leaves one effect.
func keyedInsert(ctx context.Context, s *Store, requestID, agent string, calls *atomic.Int32) error {
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		calls.Add(1)
		var done bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from requests where request_id = $1)`, requestID).Scan(&done); err != nil {
			return err
		}
		if done {
			return nil
		}
		_, err := tx.Exec(ctx, `insert into requests (request_id, agent, method, result) values ($1, $2, 'test', '{}')`, requestID, agent)
		return err
	})
}

func countRequests(t *testing.T, requestID string) int {
	t.Helper()
	var n int
	err := app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `select count(*) from requests where request_id = $1`, requestID).Scan(&n)
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// The connection is lost while COMMIT is on its way: the outcome is unknown to the client.
// Whether the server committed or not, the use case ends with exactly one effect.
func TestCommitUnknownOutcome(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprintf("server committed %v", committed), func(t *testing.T) {
			ctx := context.Background()
			p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
			s := proxied(t, p)
			agent, requestID := testAgent(t), randomUUID()
			if committed {
				p.CutAfterCommit.Store(true)
			} else {
				p.CutBeforeCommit.Store(true)
			}
			var calls atomic.Int32
			if err := keyedInsert(ctx, s, requestID, agent, &calls); err != nil {
				t.Fatal(err)
			}
			if p.Cuts.Load() != 1 {
				t.Fatalf("the proxy cut %d connections, want 1: the fault was not injected", p.Cuts.Load())
			}
			if p.CommitSeen.Load() != committed {
				t.Fatalf("server answered COMMIT: %v, want %v", p.CommitSeen.Load(), committed)
			}
			if calls.Load() < 2 {
				t.Fatalf("fn ran %d times: the lost COMMIT was not retried", calls.Load())
			}
			if n := countRequests(t, requestID); n != 1 {
				t.Fatalf("%d rows for one request", n)
			}
		})
	}
}

// The writer moves: for a while every connection is refused. The transaction succeeds after.
func TestRetriesWhileWriterMoves(t *testing.T) {
	ctx := context.Background()
	p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
	p.RefuseUntil.Store(time.Now().Add(2 * time.Second).UnixNano())
	s := proxied(t, p)
	agent, requestID := testAgent(t), randomUUID()
	start := time.Now()
	var calls atomic.Int32
	if err := keyedInsert(ctx, s, requestID, agent, &calls); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 2*time.Second {
		t.Fatalf("succeeded after %s, while connections were refused for 2 s", time.Since(start))
	}
	if n := countRequests(t, requestID); n != 1 {
		t.Fatalf("%d rows for one request", n)
	}
}

func TestInTxGivesUpAfterItsBudget(t *testing.T) {
	p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
	p.RefuseUntil.Store(time.Now().Add(time.Hour).UnixNano())
	s := proxied(t, p)
	s.retryFor = time.Second
	err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("want a give-up error, got %v", err)
	}
}

// The frozen-client guard of DESIGN §3 is in force inside every transaction.
func TestIdleInTransactionTimeoutIsSet(t *testing.T) {
	var v string
	err := app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `show idle_in_transaction_session_timeout`).Scan(&v)
	})
	if err != nil {
		t.Fatal(err)
	}
	if v != "10s" {
		t.Fatalf("idle_in_transaction_session_timeout = %q, want 10s", v)
	}
}

// The caller's deadline ends while the server's answer to COMMIT is on its way: the result is
// "unknown", never "failed", and the request id settles it.
func TestCallerGivesUpAfterCommitIsUnknown(t *testing.T) {
	p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
	s := proxied(t, p)
	agent, requestID := testAgent(t), randomUUID()
	p.StallAfterCommit.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var calls atomic.Int32
	err := keyedInsert(ctx, s, requestID, agent, &calls)
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("want ErrOutcomeUnknown, got %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); !p.CommitSeen.Load() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !p.CommitSeen.Load() {
		t.Fatal("the server never answered COMMIT: the case was not set up")
	}
	// Settled by running the same keyed call again.
	if err := keyedInsert(context.Background(), app, requestID, agent, &calls); err != nil {
		t.Fatal(err)
	}
	if n := countRequests(t, requestID); n != 1 {
		t.Fatalf("%d rows for one request", n)
	}
}

// Two calls with the same request id at once: the loser fails on the key, runs again, and finds
// the winner's result (DESIGN §2). Both succeed; one row.
func TestConcurrentCallsWithOneRequestID(t *testing.T) {
	agent, requestID := testAgent(t), randomUUID()
	var wg sync.WaitGroup
	var calls atomic.Int32
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- keyedInsert(context.Background(), app, requestID, agent, &calls)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := countRequests(t, requestID); n != 1 {
		t.Fatalf("%d rows for one request", n)
	}
}

// fn ignores a failed statement and returns nil: Postgres answers COMMIT with a rollback. That is
// definite, so it is returned at once, not retried for 90 s.
func TestSwallowedErrorIsNotRetried(t *testing.T) {
	calls := 0
	err := app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		calls++
		_, _ = tx.Exec(ctx, `select 1/0`)
		return nil
	})
	if !errors.Is(err, pgx.ErrTxCommitRollback) || calls != 1 {
		t.Fatalf("calls %d, err %v; want one call and ErrTxCommitRollback", calls, err)
	}
}

// A connection that accepts and never answers holds an attempt only until its deadline, and
// InTx only until its budget.
func TestHungConnectionIsBounded(t *testing.T) {
	p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
	p.Blackhole.Store(true)
	s := proxied(t, p)
	s.retryFor, s.attemptTimeout = 2*time.Second, 300*time.Millisecond
	start := time.Now()
	err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("want a give-up error, got %v", err)
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Fatalf("took %s with a 2 s budget", took)
	}
}

func TestChangedMigrationIsRefused(t *testing.T) {
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	if update, err := checkApplied(ms[0], ms[0].checksum); err != nil || update {
		t.Fatal(update, err)
	}
	if _, err := checkApplied(ms[0], "something else"); err == nil {
		t.Fatal("a changed migration was accepted")
	}
	// A reworded migration's earlier checksum is accepted, and its row takes the new one.
	if update, err := checkApplied(ms[0], reworded[1].from[0]); err != nil || !update {
		t.Fatal(update, err)
	}
	if _, err := checkApplied(ms[1], reworded[1].from[0]); err == nil {
		t.Fatal("one migration's earlier checksum was accepted for another")
	}
	// Only the rewording itself: a later change of the file is refused on a database that still
	// has the earlier checksum.
	changed := ms[0]
	changed.checksum = "a later edit"
	if _, err := checkApplied(changed, reworded[1].from[0]); err == nil {
		t.Fatal("a later change of a reworded migration was accepted")
	}
	// The pins are the files as they are.
	for v, r := range reworded {
		for _, m := range ms {
			if m.version == v && m.checksum != r.to {
				t.Errorf("%04d: file %s, pinned %s", v, m.checksum, r.to)
			}
		}
	}
}

// A database migrated before the rewording migrates again without complaint, and its
// rows then carry the files' checksums.
func TestRewordedMigrationIsBroughtUpToDate(t *testing.T) {
	ctx := context.Background()
	s := owner
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	set := func(version int, sum string) {
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update schema_migrations set checksum = $2 where version = $1`, version, sum)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Each earlier text in turn: the oldest, then the newer ones.
	for i := 0; ; i++ {
		more := false
		for v, r := range reworded {
			if i < len(r.from) {
				set(v, r.from[i])
				more = true
			}
		}
		if !more {
			break
		}
		if applied, err := s.Migrate(ctx); err != nil || len(applied) != 0 {
			t.Fatal(i, applied, err)
		}
	}
	for _, m := range ms {
		var sum string
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `select checksum from schema_migrations where version = $1`, m.version).Scan(&sum)
		}); err != nil {
			t.Fatal(err)
		}
		if sum != m.checksum {
			t.Errorf("%04d: %s, want %s", m.version, sum, m.checksum)
		}
	}
}

// An outbox row in flight must have a holder and a lease, so the pre-send renewal can match it.
func TestOutboxInflightNeedsHolderAndLease(t *testing.T) {
	ctx := context.Background()
	key := testRepo(t)
	for _, c := range []struct{ name, sql string }{
		{"in flight without holder", `insert into outbox (order_key, idem_key, kind, payload, state, lease_until)
			values ($1, $1 || ':a', 'test', '{}', 'inflight', now())`},
		{"in flight without lease", `insert into outbox (order_key, idem_key, kind, payload, state, lease_owner)
			values ($1, $1 || ':b', 'test', '{}', 'inflight', gen_random_uuid())`},
		{"pending with a holder", `insert into outbox (order_key, idem_key, kind, payload, lease_owner)
			values ($1, $1 || ':c', 'test', '{}', gen_random_uuid())`},
	} {
		err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, c.sql, key)
			return err
		})
		if sqlState(err) != "23514" {
			t.Errorf("%s: want a check violation, got %v", c.name, err)
		}
	}
}

// JIT is off in every transaction: on a database never analyzed, default estimates made short
// queries JIT-compile (~350 ms each), which stalled claim_next on CI.
func TestJITIsOff(t *testing.T) {
	var v string
	if err := app.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `show jit`).Scan(&v)
	}); err != nil {
		t.Fatal(err)
	}
	if v != "off" {
		t.Fatalf("jit = %q, want off", v)
	}
}

// Migration 0049 fills github_labels from the labels already stored and leaves the label
// history unread. It runs here on a temporary table that stands in for issues, then rolls back.
func TestGithubLabelsMigrationFillsFromLabels(t *testing.T) {
	ctx := context.Background()
	sql, err := migrationFiles.ReadFile("migrations/0049_github_labels.sql")
	if err != nil {
		t.Fatal(err)
	}
	errDone := errors.New("rollback")
	err = owner.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		for _, q := range []string{
			`create temp table issues (number int, labels text[] not null)`,
			`insert into issues values (1, array['urgent', 'owner:a']), (2, array[]::text[])`,
			string(sql),
		} {
			if _, err := tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		var same, unread int
		if err := tx.QueryRow(ctx, `select count(*) filter (where github_labels = labels), count(*) filter (where labels_read_at is null) from issues`).Scan(&same, &unread); err != nil {
			return err
		}
		if same != 2 || unread != 2 {
			t.Errorf("filled %d of 2, unread %d of 2", same, unread)
		}
		return errDone
	})
	if !errors.Is(err, errDone) {
		t.Fatal(err)
	}
}
