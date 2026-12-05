package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/config"
	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/ceiling"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
	"github.com/white07S/coordinator-core/internal/usage"
)

type env struct {
	t    *testing.T
	s    *store.Store
	f    *fake.GitHub
	name string
	repo string
	cfg  config.Config
}

func newEnv(t *testing.T) *env {
	db := storetest.Open(t)
	f := fake.New()
	t.Cleanup(f.Close)
	name := storetest.Name(t)
	e := &env{t: t, s: db, f: f, name: name, repo: "t/" + name}
	f.AddRepo(e.repo)
	fields := map[string][]string{"Project": {"Coordinator"}, "Status": {"Backlog", "Todo", "In Progress", "In Review", "Done"}, "Size": {"S", "M", "L"}}
	f.AddProject("P_"+name, name, 7, fields)
	field := func(n string) board.Field {
		opts := map[string]string{}
		for _, v := range fields[n] {
			opts[v] = fake.OptionID(n, v)
		}
		return board.Field{ID: fake.FieldID(n), Options: opts}
	}
	c := &e.cfg
	c.Server.Listen = "127.0.0.1:0"
	c.Store.Postgres.URLEnv = "TEST_DATABASE_URL"
	c.Tracker.GitHub = config.GitHub{APIURL: f.URL(), TokenFile: "unused", Repositories: []string{e.repo},
		PollInterval: d(200 * time.Millisecond),
		Board: board.IDs{Login: name, Number: 7, ProjectID: "P_" + name, ProjectName: "Coordinator",
			Status: field("Status"), Size: field("Size"), Project: field("Project")}}
	co := &c.Coordinator
	co.Leader.Name, co.Leader.TTL, co.Leader.Renew = name, d(2*time.Second), d(100*time.Millisecond)
	co.Intake.Wait = d(time.Millisecond)
	co.Reconcile.Interval, co.Sweeps.Interval, co.Release.Interval = d(200*time.Millisecond), d(200*time.Millisecond), d(200*time.Millisecond)
	e.exec(`insert into leader(name) values($1)`, name)
	t.Cleanup(func() {
		e.exec(`delete from intake_edges where request_id in (select request_id from intake where repo = $1)`, e.repo)
		e.exec(`delete from intake where repo = $1`, e.repo)
		e.exec(`delete from requests where agent = $1`, name)
		e.exec(`delete from outbox where payload->>'repo' = $1 or order_key like $1 || '%'`, e.repo)
		for _, table := range []string{"issues", "pull_requests", "dependencies", "issue_state", "field_writes", "audit_log"} {
			e.exec(`delete from `+table+` where repo = $1`, e.repo)
		}
		e.exec(`delete from board_items where board = $1`, fmt.Sprintf("%s/7", name))
		e.exec(`delete from cursors where repo = $1 or repo = $2`, e.repo, fmt.Sprintf("%s/7", name))
		e.exec(`delete from inbox where source_id like $1 || ':%'`, e.repo)
		e.exec(`delete from leader where name = $1`, name)
	})
	return e
}

func d(v time.Duration) config.Duration { return config.Duration{Duration: v} }

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) query(sql string, dest any, args ...any) {
	e.t.Helper()
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest)
	}); err != nil {
		e.t.Fatal(err)
	}
}

// start builds one instance (configure may set test hooks) and runs its leader parts until the
// returned stop is called; stop waits for run to return.
func (e *env) start(configure func(*app), scopes ...string) (*app, func()) {
	e.t.Helper()
	a, err := build(e.cfg, e.s, github.New("test", github.Options{BaseURL: e.f.URL(), WriteSpacing: time.Millisecond}), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		e.t.Fatal(err)
	}
	a.outbox.Scopes = append(scopes, e.repo) // the shared database: only this test's rows
	a.outbox.Idle = 10 * time.Millisecond
	if configure != nil {
		configure(a)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.run(ctx); close(done) }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			e.t.Fatal("run did not return after its context ended")
		}
	}
	e.t.Cleanup(stop)
	return a, stop
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	// The leader's epoch starts after the mirror's rebuild: seconds.
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			e.t.Fatalf("not within 20 s: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// The whole server, wired as main wires it, against the fake GitHub: a task submitted through
// intake becomes an issue on the board, the poller mirrors it, and a graceful stop leaves the
// leader lease free.
func TestServerTurnsATaskIntoAMirroredIssue(t *testing.T) {
	e := newEnv(t)
	id := uuid()
	a, stop := e.start(nil, "intake:"+id)
	r, err := a.intake.Submit(context.Background(), e.name, intake.Task{RequestID: id, Repository: e.repo,
		Title: "End to end " + id, Goal: "The parts work together", Context: "None.", DoneWhen: "- [ ] Works",
		NotInScope: "Other work", BlockedBy: "none", Type: "chore", Size: "S", Who: "agents may take it"})
	if err != nil || (r.Status != "accepted_pending" && r.Status != "created") {
		t.Fatalf("submit: %+v %v", r, err)
	}
	var n int
	e.eventually("the issue is created and its follow-ups are done", func() bool {
		var number *int
		e.query(`select issue_number from intake where request_id = $1::uuid`, &number, id)
		if number == nil {
			return false
		}
		n = *number
		return e.f.ItemValue("P_"+e.name, e.f.Issue(e.repo, n).NodeID, "Status") != ""
	})
	e.eventually("the poller mirrors the issue", func() bool {
		var c int
		e.query(`select count(*) from issues where repo = $1 and number = $2`, &c, e.repo, n)
		return c == 1
	})
	stop()
	var free bool
	e.query(`select lease_until <= now() from leader where name = $1`, &free, e.name)
	if !free {
		t.Fatal("a graceful stop left the leader lease held")
	}
}

// Two instances on one leader row: one leads; when it stops, the other takes over with a higher
// fence.
func TestSecondInstanceTakesOver(t *testing.T) {
	e := newEnv(t)
	first, stopFirst := e.start(nil)
	e.eventually("an instance leads", func() bool { return first.leading() })
	second, _ := e.start(nil)
	time.Sleep(500 * time.Millisecond) // several renewals
	if !first.leading() || second.leading() {
		t.Fatalf("first %v, second %v: want only the first", first.leading(), second.leading())
	}
	fence := first.lease.Fence()
	stopFirst()
	e.eventually("the second takes over", func() bool { return second.leading() })
	if second.lease.Fence() <= fence {
		t.Fatalf("fence %d after %d", second.lease.Fence(), fence)
	}
}

func (e *env) task(id string) intake.Task {
	return intake.Task{RequestID: id, Repository: e.repo, Title: "Task " + id, Goal: "Works", Context: "None.",
		DoneWhen: "- [ ] Works", NotInScope: "Other work", BlockedBy: "none", Type: "chore", Size: "S", Who: "agents may take it"}
}

// Nothing is written to GitHub before the mirror is rebuilt: while the rebuild's board read hangs, a
// task accepted meanwhile stays undelivered; once the reads return, it is created.
func TestWritersWaitForTheRebuild(t *testing.T) {
	e := newEnv(t)
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	// Only the rebuild's board read hangs; the outbox's own reads (its marker search) do not.
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path == "/graphql" {
			if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "BoardItems") {
				<-gate
			}
		}
	})
	id := uuid()
	a, _ := e.start(nil, "intake:"+id)
	e.eventually("an instance leads", a.leading)
	if r, err := a.intake.Submit(context.Background(), e.name, e.task(id)); err != nil || r.Status != "accepted_pending" {
		t.Fatalf("submit: %+v %v", r, err)
	}
	time.Sleep(time.Second) // the outbox would deliver within milliseconds if it ran
	var created int
	e.query(`select count(*) from outbox where idem_key like 'intake:%' and order_key = $1 and state = 'done'`, &created, "intake:"+id)
	if created != 0 {
		t.Fatal("the outbox delivered before the mirror was rebuilt")
	}
	open()
	e.eventually("the task is created after the rebuild", func() bool {
		var n *int
		e.query(`select issue_number from intake where request_id = $1::uuid`, &n, id)
		return n != nil
	})
}

// Losing the lease ends the epoch: its parts stop, and when the lease is held again a new epoch
// starts from the rebuild, with the new fence.
func TestLeadershipLossStartsANewEpoch(t *testing.T) {
	e := newEnv(t)
	epochs := make(chan int64, 4)
	a, _ := e.start(func(a *app) { a.epochStarted = func(f int64) { epochs <- f } })
	var first int64
	select {
	case first = <-epochs:
	case <-time.After(20 * time.Second):
		t.Fatal("no first epoch")
	}
	// Another instance takes the lease for two seconds.
	e.exec(`update leader set holder = gen_random_uuid(), fence = fence + 1, lease_until = now() + interval '2 seconds'
		where name = $1`, e.name)
	e.eventually("the lease is seen lost", func() bool { return !a.leading() })
	select {
	case second := <-epochs:
		if second <= first+1 {
			t.Fatalf("second epoch's fence %d after %d and the other holder's", second, first)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no new epoch after the lease came back")
	}
}

// usage.dir turns the recorder on, reading that folder at usage.poll; without it there is none
// (every window unknown), and the epoch starts no usage part.
func TestUsageRecorderFollowsTheConfig(t *testing.T) {
	e := newEnv(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := build(e.cfg, e.s, github.New("test", github.Options{BaseURL: e.f.URL()}), nil, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if a.usage != nil {
		t.Fatal("a recorder without usage.dir")
	}
	e.cfg.Usage.Dir, e.cfg.Usage.Poll = "/somewhere/.agent-usage", d(90*time.Second)
	if a, err = build(e.cfg, e.s, github.New("test", github.Options{BaseURL: e.f.URL()}), nil, quiet); err != nil {
		t.Fatal(err)
	}
	src, ok := a.usage.Source.(usage.Dir)
	if a.usage == nil || !ok || src.Path != "/somewhere/.agent-usage" || a.usage.Interval != 90*time.Second || a.usage.Store != e.s {
		t.Fatalf("recorder %+v", a.usage)
	}
}

type silent struct{}

func (silent) Notify(context.Context, notify.Notice) error { return nil }

// coordinator.budget turns the gate on in claim_next; its notices need a notifier too.
func TestBudgetFollowsTheConfig(t *testing.T) {
	e := newEnv(t)
	example, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	gh := github.New("test", github.Options{BaseURL: e.f.URL()})
	a, err := build(e.cfg, e.s, gh, silent{}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if a.claims.Budget != nil || a.budget != nil {
		t.Fatal("a gate without coordinator.budget")
	}
	e.cfg.Coordinator.Budget, e.cfg.Notifier = example.Coordinator.Budget, example.Notifier
	if a, err = build(e.cfg, e.s, gh, nil, quiet); err != nil {
		t.Fatal(err)
	}
	if a.claims.Budget == nil || a.claims.Budget.Providers["codex"].Routine != 65 || a.budget != nil {
		t.Fatalf("budget without a notifier: gate %+v, watch %+v", a.claims.Budget, a.budget)
	}
	if a, err = build(e.cfg, e.s, gh, silent{}, quiet); err != nil {
		t.Fatal(err)
	}
	if a.budget == nil || a.budget.Route != "limits" || a.budget.Policy.Providers["claude"].Routine != 75 {
		t.Fatalf("watch %+v", a.budget)
	}
	if a.auth != nil || a.claims.Budget.Logins != nil {
		t.Fatal("logins watched without coordinator.auth")
	}
	e.cfg.Coordinator.Auth, e.cfg.Usage = example.Coordinator.Auth, example.Usage
	if a, err = build(e.cfg, e.s, gh, silent{}, quiet); err != nil {
		t.Fatal(err)
	}
	if a.ceiling != nil {
		t.Fatal("a ceiling without coordinator.ceiling")
	}
	e.cfg.Coordinator.Ceiling = example.Coordinator.Ceiling
	if a, err = build(e.cfg, e.s, gh, silent{}, quiet); err != nil {
		t.Fatal(err)
	}
	if cs, ok := a.ceiling.Source.(ceiling.Dir); a.ceiling == nil || !ok || cs.Path != example.Usage.Dir ||
		a.ceiling.Limits.BySize["M"] != 8_000_000 || a.ceiling.Claims != a.claims || a.ceiling.Lease != a.lease || a.ceiling.GitHub == nil {
		t.Fatalf("ceiling %+v", a.ceiling)
	}
	src, ok := a.auth.Source.(auth.Dir)
	if a.auth == nil || !ok || src.Path != example.Usage.Dir || a.auth.Route != "logins" || a.auth.Incidents == nil ||
		a.claims.Budget.Logins == nil || a.claims.Budget.Logins.WarnBefore != 5*24*time.Hour {
		t.Fatalf("auth watch %+v, gate logins %+v", a.auth, a.claims.Budget.Logins)
	}
}

// The auth part runs in the leader's epoch: a check in the usage folder reaches auth_checks.
func TestAuthPartRuns(t *testing.T) {
	e := newEnv(t)
	example, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A checked_at this test alone uses: the public schema's auth_checks is otherwise untouched.
	at := time.Now().Add(-time.Duration(1+time.Now().UnixNano()%1000) * time.Second).Unix()
	body := fmt.Sprintf(`{"schema_version":1,"tool":"codex","checked_at":%d,"logged_in":true,"works":true}`, at)
	if err := os.WriteFile(filepath.Join(dir, "auth", "codex.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	e.cfg.Usage.Dir, e.cfg.Coordinator.Auth = dir, example.Coordinator.Auth
	t.Cleanup(func() {
		e.exec(`delete from auth_checks where provider = 'codex' and checked_at = to_timestamp($1)`, at)
	})
	_, stop := e.start(nil)
	defer stop()
	deadline := time.Now().Add(60 * time.Second) // the epoch starts after the mirror's rebuild
	for {
		var n int
		e.query(`select count(*) from auth_checks where provider = 'codex' and checked_at = to_timestamp($1)`, &n, at)
		if n == 1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the auth part did not record the check")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The ceiling part runs in the leader's epoch: a working claim's sessions are counted.
func TestCeilingPartRuns(t *testing.T) {
	e := newEnv(t)
	example, err := config.Load("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	name := e.repo[strings.LastIndex(e.repo, "/")+1:]
	session := func(tokens int64) {
		body := fmt.Sprintf(`{"schema_version":1,"tool":"claude","session_id":"%s","cwd":"/home/me/x","updated_at":%d,
			"tokens":{"input":%d},"worktrees":{"%s-1":{"input":%d,"output":0,"cache_write":0,"cache_read":0,"first_at":%d}}}`,
			name, time.Now().Unix(), tokens, name, tokens, time.Now().Unix())
		if err := os.WriteFile(filepath.Join(dir, "sessions", "claude-"+name+".json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.cfg.Usage.Dir, e.cfg.Coordinator.Ceiling = dir, example.Coordinator.Ceiling
	e.exec(`insert into agents (name, provider, token_hash) values ($1, 'claude', $2)`, e.name, []byte(e.name))
	var id string
	e.query(`with ses as (insert into sessions (agent, provider, started_by, state) values ($1, 'claude', 'owner', 'running') returning id)
		insert into claims (repo, issue, agent, session_id, state, lease_until) select $2, 1, $1, id, 'working', now() + interval '15 minutes' from ses
		returning id::text`, &id, e.name, e.repo)
	session(250) // began in the worktree after the claim opened: all of it is the claim's, in one round
	t.Cleanup(func() {
		e.exec(`delete from claim_session_tokens where claim_id = $1::uuid`, id)
		e.exec(`delete from claims where id = $1::uuid`, id)
		e.exec(`delete from sessions where agent = $1`, e.name)
		e.exec(`delete from agents where name = $1`, e.name)
	})
	e.cfg.Coordinator.Leader.Renew = d(100 * time.Millisecond)
	_, stop := e.start(nil)
	defer stop()
	deadline := time.Now().Add(60 * time.Second) // the epoch starts after the mirror's rebuild
	for {
		var tokens int64
		e.query(`select coalesce(tokens, -1) from claims where id = $1::uuid`, &tokens, id)
		if tokens == 250 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ceiling part did not count the claim's session (tokens %d)", tokens)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
