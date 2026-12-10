package status

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/golive"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
	"github.com/white07S/coordinator-core/internal/switches"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func exec(t *testing.T, s *store.Store, sql string, args ...any) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

var inputs = Inputs{Deployment: "test", LeaderName: "status-test", DispatcherEnabled: true, PollInterval: time.Minute,
	Budget: &budget.Policy{StaleAfter: 20 * time.Minute, Providers: map[string]budget.Limits{
		"claude": {Windows: []string{"5h", "weekly"}, Routine: 75, Urgent: 95},
		"codex":  {Windows: []string{"weekly"}, Routine: 65, Urgent: 95},
	}},
	Logins: &auth.Policy{WarnBefore: 5 * 24 * time.Hour, StaleAfter: 45 * time.Minute}}

// world fills this package's own schema with one of everything the page shows.
func world(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.OpenSchema(t, "test_status")
	exec(t, s, `delete from claims; delete from dispatches; delete from ledger; delete from claim_session_tokens;
		delete from sessions; delete from requests; delete from agents; delete from usage_readings; delete from auth_checks;
		delete from outbox; delete from cursors; delete from runner_syncs; delete from audit_log; delete from issues;
		delete from leader where name = 'status-test'`)
	exec(t, s, `insert into agents (name, provider, token_hash) values ('w-claude', 'claude', 'x')`)
	exec(t, s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ('t/status', 7, 7, 'I_7', 'Status page', '', 'open', '{}', false, now(), now())`)
	exec(t, s, `insert into sessions (id, agent, provider, model, repo, issue, started_by, state, activity, activity_at)
		values ('00000000-0000-0000-0000-000000000001', 'w-claude', 'claude', 'opus', 't/status', 7, 'dispatcher', 'running', 'busy', now())`)
	exec(t, s, `insert into sessions (agent, provider, started_by, state, ended_at, end_reason, created_at)
		values ('w-claude', 'claude', 'dispatcher', 'ended', now() - interval '2 days', 'done', now() - interval '3 days')`)
	exec(t, s, `insert into claims (repo, issue, agent, session_id, state, lease_until, tokens)
		values ('t/status', 7, 'w-claude', '00000000-0000-0000-0000-000000000001', 'working', now() + interval '15 minutes', 1234)`)
	exec(t, s, `insert into claims (repo, issue, agent, state, closed_at, close_reason) values ('t/status', 8, 'w-claude', 'review', now(), 'merged')`)
	exec(t, s, `insert into usage_readings (provider, window_name, used_percent, resets_at, measured_at)
		values ('claude', '5h', 75, now() + interval '2 hours', now() - interval '1 minute'),
		       ('claude', 'weekly', 40, now() + interval '3 days', now() - interval '1 minute'),
		       ('claude', 'weekly', 10, now() + interval '3 days', now() - interval '1 hour')`)
	exec(t, s, `insert into auth_checks (provider, checked_at, logged_in, works) values ('claude', now() - interval '1 minute', true, true)`)
	exec(t, s, `insert into outbox (order_key, idem_key, kind, payload, state) values
		('t/status#7', 'k1', 'comment', '{}', 'pending'), ('t/status#7', 'k2', 'comment', '{}', 'held'),
		('t/status#7', 'k3', 'label', '{}', 'held')`)
	exec(t, s, `insert into outbox (order_key, idem_key, kind, payload, state, attempts, last_error)
		values ('t/status#7', 'k4', 'status', '{}', 'dead', 5, 'GitHub said 422')`)
	exec(t, s, `insert into cursors (repo, stream, updated_at) values ('t/status', 'issues', now()), ('t/status', 'comments', now()),
		('t/status', 'pulls', now() - interval '5 minutes'), ('t/status', 'reviewed-pull:3', now())`)
	exec(t, s, `insert into runner_syncs (runner, at) values ('runner', now())`)
	exec(t, s, `insert into audit_log (actor, action, repo, issue) values ('outbox', 'outbox.dead', 't/status', 7)`)
	exec(t, s, `insert into leader (name, holder, fence, lease_until) values ('status-test', gen_random_uuid(), 3, now() + interval '20 seconds')`)
	return s
}

func TestSnapshot(t *testing.T) {
	s := world(t)
	snap, err := Read(context.Background(), s, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Claims) != 1 || snap.Claims[0].Issue != 7 || snap.Claims[0].Title == nil || *snap.Claims[0].Title != "Status page" ||
		snap.Claims[0].Tokens == nil || *snap.Claims[0].Tokens != 1234 || snap.Claims[0].SessionID == nil || snap.Claims[0].LeaseUntil == nil {
		t.Errorf("claims: %+v", snap.Claims)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].State != "running" || snap.Sessions[0].Activity == nil || *snap.Sessions[0].Activity != "busy" {
		t.Errorf("sessions (open, and ended within a day): %+v", snap.Sessions)
	}
	o := snap.Outbox
	if o.Pending != 1 || o.Held != 2 || o.Dead != 1 || len(o.Failed) != 1 || o.Failed[0].Error == nil || *o.Failed[0].Error != "GitHub said 422" {
		t.Errorf("outbox: %+v", o)
	}
	var claude Provider
	for _, p := range snap.Providers {
		if p.Name == "claude" {
			claude = p
		}
	}
	if len(claude.Windows) != 2 || claude.Routine == nil || *claude.Routine != 75 || !claude.Known || claude.RoutineOK || !claude.UrgentOK ||
		!strings.Contains(claude.Why, "75%") || claude.Login == nil || claude.Login.Health != "ok" {
		t.Errorf("claude: %+v", claude)
	}
	for _, w := range claude.Windows {
		if w.Name == "weekly" && (w.UsedPercent != 40 || !w.Required) {
			t.Errorf("weekly is its latest reading: %+v", w)
		}
	}
	if len(snap.Mirror) != 1 || len(snap.Mirror[0].Streams) != 3 || snap.Mirror[0].Fresh {
		t.Errorf("mirror: pulls polled 5 minutes ago is not fresh within 2m: %+v", snap.Mirror)
	}
	if !snap.Leader.Held || snap.Leader.Fence != 3 || snap.Leader.Holder == nil {
		t.Errorf("leader: %+v", snap.Leader)
	}
	if len(snap.Runners) != 1 || len(snap.Events) != 1 || snap.Events[0].Action != "outbox.dead" {
		t.Errorf("runners %+v events %+v", snap.Runners, snap.Events)
	}
}

// The dispatcher is on only with the configuration's flag and the owner's switch; a missing
// switches table or row is off.
func TestDispatcherSwitch(t *testing.T) {
	s := world(t)
	ctx := context.Background()
	var existed bool
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select to_regclass(format('%I.switches', current_schema())) is not null`).Scan(&existed)
	}); err != nil {
		t.Fatal(err)
	}
	if !existed { // before migration 0023 is merged: the missing table, then one of its shape
		snap, err := Read(ctx, s, inputs)
		if err != nil {
			t.Fatal(err)
		}
		if snap.Dispatcher.SwitchKnown || snap.Dispatcher.On || !snap.Dispatcher.ConfigEnabled {
			t.Errorf("no table: %+v", snap.Dispatcher)
		}
		owner, err := store.Open(ctx, os.Getenv("TEST_DATABASE_URL_MIGRATIONS"))
		if err != nil {
			t.Fatal(err)
		}
		defer owner.Close()
		owner = owner.WithSession(store.Session{Schema: s.Session().Schema})
		exec(t, owner, `create table switches (name text primary key, is_on boolean not null, at timestamptz not null default now(),
			by_whom text not null, reason text not null default ''); select secure_tables()`)
	}
	exec(t, s, `delete from switches where name = 'dispatcher'`)
	if snap, err := Read(ctx, s, inputs); err != nil || snap.Dispatcher.SwitchKnown || snap.Dispatcher.On {
		t.Errorf("no row: %+v %v", snap.Dispatcher, err)
	}
	exec(t, s, `insert into switches (name, is_on, by_whom, reason) values ('dispatcher', true, 'owner', 'go live')`)
	if snap, err := Read(ctx, s, inputs); err != nil || !snap.Dispatcher.SwitchKnown || !snap.Dispatcher.On || snap.Dispatcher.SwitchBy != "owner" {
		t.Errorf("row on: %+v %v", snap.Dispatcher, err)
	}
	off := inputs
	off.DispatcherEnabled = false
	if snap, err := Read(ctx, s, off); err != nil || !snap.Dispatcher.Switch || snap.Dispatcher.On {
		t.Errorf("config off wins: %+v %v", snap.Dispatcher, err)
	}
}

// GET /api/status answers the snapshot as JSON from the store.
func TestEndpoint(t *testing.T) {
	s := world(t)
	h := Handler(func(r *http.Request) (Snapshot, error) { return Read(r.Context(), s, inputs) }, nil, nil, quiet)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"at", "dispatcher", "leader", "providers", "machine", "lanes", "claims", "sessions", "outbox", "mirror", "runners", "events"} {
		if _, ok := got[k]; !ok {
			t.Errorf("no %q in %s", k, rec.Body)
		}
	}
}

// The listener serves the page and the API, and nothing else.
func TestServesOnlyThePageAndTheAPI(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"index.html": "<html>page</html>", "assets/app-1.js": "js"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(*http.Request) (Snapshot, error) { return Snapshot{Deployment: "x"}, nil }
	h := Handler(read, os.DirFS(dir), nil, quiet)
	for _, c := range []struct {
		method, path string
		want         int
		body         string
	}{
		{"GET", "/", 200, "page"},
		{"GET", "/index.html", 301, ""}, // ServeFile sends index.html back to "/"
		{"GET", "/assets/app-1.js", 200, "js"},
		{"GET", "/api/status", 200, `"deployment":"x"`},
		{"HEAD", "/", 200, ""},
		{"GET", "/assets/", 404, ""},
		{"GET", "/assets", 404, ""},
		{"GET", "/mcp", 404, ""},
		{"POST", "/mcp", 405, ""},
		{"GET", "/runner/v1/sync", 404, ""},
		{"GET", "/healthz", 404, ""},
		{"GET", "/api/other", 404, ""},
		{"GET", "/../etc/passwd", 404, ""},
		{"POST", "/api/status", 405, ""},
		{"DELETE", "/", 405, ""},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(c.method, "/", nil)
		req.URL.Path = c.path
		h.ServeHTTP(rec, req)
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.body) {
			t.Errorf("%s %s: %d %q, want %d %q", c.method, c.path, rec.Code, rec.Body, c.want, c.body)
		}
	}
	// Without a built page, only the API answers.
	rec := httptest.NewRecorder()
	Handler(read, nil, nil, quiet).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("no page: %d", rec.Code)
	}
}

// The snapshot cannot write: a step that tries fails the read.
func TestSnapshotIsReadOnly(t *testing.T) {
	s := world(t)
	saved := readSteps
	t.Cleanup(func() { readSteps = saved })
	readSteps = append(append([]func(context.Context, pgx.Tx, Inputs, *Snapshot) error{}, saved...),
		func(ctx context.Context, tx pgx.Tx, _ Inputs, _ *Snapshot) error {
			_, err := tx.Exec(ctx, `insert into runner_syncs (runner, at) values ('sneaky', now())`)
			return err
		})
	// The store retries the refusal until its deadline: a short one here.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := Read(ctx, s, inputs); err == nil {
		t.Fatal("a write in the snapshot went through")
	}
	readSteps = saved
	var n int
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from runner_syncs where runner = 'sneaky'`).Scan(&n)
	}); err != nil || n != 0 {
		t.Fatalf("written: %d %v", n, err)
	}
}

// Fresh as the release sweep has it (all three streams, each within two intervals); the gate's
// own verdict (unknown usage with nobody at work: one session may start); a failed login holds
// the provider back.
func TestFreshVerdictAndLogins(t *testing.T) {
	s := world(t)
	exec(t, s, `update cursors set updated_at = now() where repo = 't/status'`)
	exec(t, s, `insert into auth_checks (provider, checked_at, logged_in, works) values
		('codex', now() - interval '2 minutes', false, false), ('codex', now() - interval '1 minute', false, false)`)
	snap, err := Read(context.Background(), s, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Mirror) != 1 || !snap.Mirror[0].Fresh {
		t.Errorf("all three streams just polled: %+v", snap.Mirror)
	}
	for _, p := range snap.Providers {
		if p.Name == "codex" && (p.RoutineOK || p.UrgentOK || p.Login == nil || p.Login.Health != "failed") {
			t.Errorf("codex with a failed login: %+v %+v", p, p.Login)
		}
	}
	exec(t, s, `delete from auth_checks where provider = 'codex'`)
	exec(t, s, `delete from cursors where stream = 'comments'`)
	snap, err = Read(context.Background(), s, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Mirror[0].Fresh {
		t.Errorf("a stream missing is not fresh: %+v", snap.Mirror)
	}
	for _, p := range snap.Providers {
		if p.Name == "codex" && (p.Known || !p.RoutineOK) {
			t.Errorf("codex unknown with nobody at work: the gate lets one session start: %+v", p)
		}
	}
}

// A theme: its CSS at /theme.css, linked last in <head>, and its attributes on <html>, escaped;
// without one, index.html is served as built and /theme.css is not there.
func TestTheme(t *testing.T) {
	page := fstest.MapFS{"index.html": {Data: []byte("<!doctype html>\n<html lang=\"en\">\n<head><link rel=\"stylesheet\" href=\"/assets/a.css\"></head><body></body></html>")}}
	read := func(*http.Request) (Snapshot, error) { return Snapshot{}, nil }
	get := func(h http.Handler, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	plain := Handler(read, page, nil, quiet)
	if rec := get(plain, "/"); strings.Contains(rec.Body.String(), "theme.css") {
		t.Errorf("no theme, yet: %s", rec.Body)
	}
	if rec := get(plain, "/theme.css"); rec.Code != http.StatusNotFound {
		t.Errorf("/theme.css without a theme: %d", rec.Code)
	}
	h := Handler(read, page, &Theme{CSS: []byte(":root{--bg:#000}"), Attributes: map[string]string{"data-theme": "midnight", "data-x": `"><script>`}}, quiet)
	rec := get(h, "/")
	body := rec.Body.String()
	want := "<html data-theme=\"midnight\" data-x=\"&#34;&gt;&lt;script&gt;\" lang=\"en\">"
	if rec.Code != http.StatusOK || !strings.Contains(body, want) {
		t.Errorf("attributes: %d %s", rec.Code, body)
	}
	if i, j := strings.Index(body, "/assets/a.css"), strings.Index(body, `<link rel="stylesheet" href="/theme.css">`); i < 0 || j < i || !strings.Contains(body[j:], "</head>") {
		t.Errorf("the theme is not linked after the page's CSS: %s", body)
	}
	if rec.Header().Get("Last-Modified") != "" {
		t.Errorf("a themed page with the file's Last-Modified: %q", rec.Header().Get("Last-Modified"))
	}
	if CheckTheme(page, &Theme{}) != nil || CheckTheme(fstest.MapFS{"index.html": {Data: []byte("<p>no head</p>")}}, &Theme{}) == nil {
		t.Error("CheckTheme: a page with <html> and </head> takes a theme, one without does not")
	}
	if rec := get(h, "/theme.css"); rec.Code != http.StatusOK || rec.Body.String() != ":root{--bg:#000}" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("/theme.css: %d %q %s", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
}

// A claim whose changes round ended with the request still on shows the reason recorded then,
// whatever the findings say since.
func TestWaitingAfterAFixRound(t *testing.T) {
	s := world(t)
	exec(t, s, `update claims set state = 'review', lease_until = null, pull_number = 9, changes_requested = true,
		fix_abandoned_at = now() where repo = 't/status' and closed_at is null`)
	for _, why := range []string{"unstarted", "unpushed", "unanswered"} {
		exec(t, s, `update claims set fix_waiting = $1 where repo = 't/status' and closed_at is null`, why)
		snap, err := Read(context.Background(), s, inputs)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Claims) != 1 || snap.Claims[0].Waiting == nil || *snap.Claims[0].Waiting != why {
			t.Fatalf("%s: claims %+v", why, snap.Claims)
		}
	}
}

// A claim in review says why an owed fix round was not started, unless changes are requested.
func TestSkippedFixRound(t *testing.T) {
	s := world(t)
	exec(t, s, `update claims set state = 'review', lease_until = null, pull_number = 9
		where repo = 't/status' and closed_at is null`)
	for _, why := range []string{"conflict", "findings", "checks"} {
		for _, requested := range []bool{false, true} {
			exec(t, s, `update claims set fix_skipped = $1, changes_requested = $2 where repo = 't/status' and closed_at is null`, why, requested)
			snap, err := Read(context.Background(), s, inputs)
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Claims) != 1 {
				t.Fatalf("%s: claims %+v", why, snap.Claims)
			}
			got := snap.Claims[0].Skipped
			if requested && got != nil || !requested && (got == nil || *got != why) {
				t.Fatalf("%s, requested %v: claims %+v", why, requested, snap.Claims)
			}
		}
	}
}

// The deploy hold shows with who set it and why, and nothing starts while it is on; going live
// lifts it.
func TestDeployHoldShownAndLifted(t *testing.T) {
	s := world(t)
	ctx := context.Background()
	if err := golive.SwitchOn(ctx, s, "owner", "go live"); err != nil {
		t.Fatal(err)
	}
	if err := switches.Set(ctx, s, switches.DeployHold, true, "operator", "release"); err != nil {
		t.Fatal(err)
	}
	snap, err := Read(ctx, s, inputs)
	if err != nil {
		t.Fatal(err)
	}
	d := snap.Dispatcher
	if d.Hold == nil || d.Hold.By != "operator" || d.Hold.Reason != "release" || d.Hold.At.IsZero() || d.On || !d.Switch || d.SwitchBy != "owner" {
		t.Fatalf("held: %+v hold %+v", d, d.Hold)
	}
	if err := golive.SwitchOn(ctx, s, "owner", "deployed"); err != nil {
		t.Fatal(err)
	}
	if snap, err = Read(ctx, s, inputs); err != nil || snap.Dispatcher.Hold != nil || !snap.Dispatcher.On {
		t.Fatalf("after go-live: %+v %v", snap.Dispatcher, err)
	}
}
