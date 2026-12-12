package budget

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/auth"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
	"github.com/white07S/coordinator-core/internal/usage"
)

var example = Policy{StaleAfter: 20 * time.Minute, Providers: map[string]Limits{
	"claude": {Windows: []string{"5h", "weekly"}, Routine: 75, Urgent: 95},
	"codex":  {Windows: []string{"weekly"}, Routine: 65, Urgent: 95, OrchestrationWarn: 75, OrchestrationStop: 85, WarnUnknownAfter: 2 * time.Hour},
}}

// db is this package's own schema (readings are one per provider: they cannot be kept apart by
// key), emptied of readings, claims and agents for each test.
func db(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.OpenSchema(t, "test_budget")
	exec(t, s, `delete from usage_readings; delete from claims; delete from sessions; delete from requests; delete from agents`)
	return s
}

func exec(t *testing.T, s *store.Store, sql string, args ...any) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// reading stores one window's figure, measured age ago, resetting in resets (0: not reported).
func reading(t *testing.T, s *store.Store, provider, window string, used float64, age, resets time.Duration) {
	t.Helper()
	minutes := map[string]int{"5h": 300, "weekly": 10080}[window]
	var r *time.Time
	if resets != 0 {
		v := time.Now().Add(resets)
		r = &v
	}
	exec(t, s, `insert into usage_readings (provider, window_name, window_minutes, used_percent, resets_at, measured_at)
		values ($1, $2, $3, $4, $5, now() - make_interval(secs => $6))`, provider, window, minutes, used, r, age.Seconds())
}

func evaluate(t *testing.T, s *store.Store, p Policy, provider string) (st State) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
		st, err = p.Evaluate(ctx, tx, provider)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func decide(t *testing.T, s *store.Store, provider string) (d Decision) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
		d, err = example.Decide(ctx, tx, provider)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return d
}

// Known only when every window the provider must report is fresh and has not reset since; the
// figure is the highest of them.
func TestEvaluate(t *testing.T) {
	s := db(t)
	if st := evaluate(t, s, example, "claude"); st.Known || strings.Join(st.Unknown, ",") != "5h,weekly" {
		t.Fatalf("no readings: %+v", st)
	}
	reading(t, s, "claude", "weekly", 40, time.Minute, 48*time.Hour)
	if st := evaluate(t, s, example, "claude"); st.Known || strings.Join(st.Unknown, ",") != "5h" {
		t.Fatalf("5h missing: %+v", st)
	}
	reading(t, s, "claude", "5h", 55, time.Minute, time.Hour)
	if st := evaluate(t, s, example, "claude"); !st.Known || st.Used != 55 || st.Window != "5h" {
		t.Fatalf("both: %+v", st)
	}
	reading(t, s, "claude", "weekly", 66, 0, 48*time.Hour) // the later window is the higher
	if st := evaluate(t, s, example, "claude"); !st.Known || st.Used != 66 || st.Window != "weekly" {
		t.Fatalf("weekly higher: %+v", st)
	}
	reading(t, s, "claude", "5h", 20, 31*time.Minute, time.Hour) // older than the last: not the latest
	reading(t, s, "claude", "weekly", 80, 31*time.Minute, 48*time.Hour)
	if st := evaluate(t, s, example, "claude"); !st.Known || st.Used != 66 {
		t.Fatalf("older rows must not count: %+v", st)
	}
	exec(t, s, `delete from usage_readings`)
	reading(t, s, "claude", "weekly", 40, 31*time.Minute, 48*time.Hour) // stale
	reading(t, s, "claude", "5h", 10, time.Minute, -time.Second)        // reset since
	if st := evaluate(t, s, example, "claude"); st.Known || strings.Join(st.Unknown, ",") != "5h,weekly" {
		t.Fatalf("stale and reset: %+v", st)
	}
	if st := evaluate(t, s, example, "other"); !st.Known || st.Used != 0 {
		t.Fatalf("a provider without limits: %+v", st)
	}
}

func TestAllows(t *testing.T) {
	codex := func(used float64) State { return State{Provider: "codex", Known: true, Used: used, Window: "weekly"} }
	for _, c := range []struct {
		st    State
		class Class
		ok    bool
	}{
		{codex(64.9), Routine, true}, {codex(65), Routine, false}, {codex(65), Urgent, true},
		{codex(94), Urgent, true}, {codex(95), Urgent, false},
		{codex(84), Orchestration, true}, {codex(85), Orchestration, false},
		{State{Provider: "codex", Unknown: []string{"weekly"}}, Urgent, false},
		{State{Provider: "other", Known: true, Used: 100}, Routine, true},
	} {
		if ok, why := example.Allows(c.st, c.class); ok != c.ok || ok == (why != "") {
			t.Errorf("%+v class %d: %v %q", c.st, c.class, ok, why)
		}
	}
	// A known window over the limit is the reason, though another is unknown.
	partly := State{Provider: "claude", Used: 97, Window: "weekly", Unknown: []string{"5h"}, Why: []string{"5h: no reading"}}
	if ok, why := example.Allows(partly, Urgent); ok || !strings.Contains(why, "claude at 97% of its weekly window") {
		t.Errorf("partly known: %v %q", ok, why)
	}
}

func TestPolicyCheck(t *testing.T) {
	if err := example.Check(); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]Policy{
		"no staleness":  {Providers: example.Providers},
		"no providers":  {StaleAfter: time.Minute},
		"negative warn": {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Windows: []string{"weekly"}, Routine: 65, Urgent: 95, WarnUnknownAfter: -time.Minute}}},
		"unknown tool":  {StaleAfter: time.Minute, Providers: map[string]Limits{"gemini": example.Providers["codex"]}},
		"no windows":    {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Routine: 65, Urgent: 95}}},
		"odd window":    {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Windows: []string{"1d"}, Routine: 65, Urgent: 95}}},
		"urgent < rout": {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Windows: []string{"weekly"}, Routine: 55, Urgent: 50}}},
		"over 100":      {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Windows: []string{"weekly"}, Routine: 55, Urgent: 101}}},
		"orch order":    {StaleAfter: time.Minute, Providers: map[string]Limits{"codex": {Windows: []string{"weekly"}, Routine: 65, Urgent: 95, OrchestrationWarn: 86, OrchestrationStop: 83}}},
	} {
		if err := p.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func agent(t *testing.T, s *store.Store, provider string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := fmt.Sprintf("b-%x", b)
	exec(t, s, `insert into agents (name, provider, token_hash) values ($1, $2, $3)`, name, provider, b)
	return name
}

// working gives the agent a session holding a working claim.
func working(t *testing.T, s *store.Store, agent string) {
	exec(t, s, `with ses as (insert into sessions (agent, provider, started_by, state)
		select name, provider, 'owner', 'running' from agents where name = $1 returning id)
		insert into claims (repo, issue, agent, session_id, state, lease_until)
		select 't/budget', (random() * 1000000)::int, $1, id, 'working', now() + interval '15 minutes' from ses`, agent)
}

// Unknown usage: one session of the provider works at a time.
func TestDecideUnknownAllowsOneSession(t *testing.T) {
	s := db(t)
	if d := decide(t, s, "claude"); !d.Routine || !d.Urgent {
		t.Fatalf("nobody working: %+v", d)
	}
	a := agent(t, s, "claude")
	working(t, s, a)
	exec(t, s, `update claims set state = 'review', lease_until = null where agent = $1`, a)
	if d := decide(t, s, "claude"); !d.Routine {
		t.Fatalf("a claim in review is not working: %+v", d)
	}
	exec(t, s, `update claims set fix_base_sha = 'aaa' where agent = $1`, a)
	if d := decide(t, s, "claude"); d.Routine || !strings.Contains(d.Reason, "one claude session at a time") {
		t.Fatalf("a fix under way is a session at work: %+v", d)
	}
	exec(t, s, `update claims set fix_base_sha = null where agent = $1`, a)
	exec(t, s, `update claims set state = 'working', lease_until = now() + interval '1 hour', paused_at = now() where agent = $1`, a)
	if d := decide(t, s, "claude"); d.Routine {
		t.Fatalf("a claim paused for urgent work counts until its session is gone: %+v", d)
	}
	exec(t, s, `update sessions set gone_at = now() where agent = $1`, a)
	if d := decide(t, s, "claude"); !d.Routine {
		t.Fatalf("a paused claim whose session is gone has no session at work: %+v", d)
	}
	exec(t, s, `update claims set state = 'review', lease_until = null, paused_at = null where agent = $1`, a)
	working(t, s, agent(t, s, "claude"))
	d := decide(t, s, "claude")
	if d.Routine || d.Urgent || !strings.Contains(d.Reason, "one claude session at a time") {
		t.Fatalf("one working: %+v", d)
	}
	working(t, s, agent(t, s, "codex")) // another provider's work does not count
	reading(t, s, "codex", "weekly", 10, time.Minute, 48*time.Hour)
	if d := decide(t, s, "codex"); !d.Routine {
		t.Fatalf("codex known and low: %+v", d)
	}
}

// At the routine limit only urgent work; at the urgent limit none. Issues that prefer the other
// provider are left to it while it has budget.
func TestDecideLimitsAndPrefers(t *testing.T) {
	s := db(t)
	reading(t, s, "codex", "weekly", 72, time.Minute, 48*time.Hour)
	reading(t, s, "claude", "weekly", 10, time.Minute, 48*time.Hour)
	reading(t, s, "claude", "5h", 10, time.Minute, time.Hour)
	d := decide(t, s, "codex")
	if d.Routine || !d.Urgent || !strings.Contains(d.Reason, "codex at 72% of its weekly window (routine limit 65%)") || d.PrefersElsewhere != "claude" {
		t.Fatalf("codex at 72: %+v", d)
	}
	if d := decide(t, s, "claude"); !d.Routine || d.PrefersElsewhere != "" {
		t.Fatalf("claude while codex is at its limit: %+v", d)
	}
	reading(t, s, "codex", "weekly", 97, 0, 48*time.Hour)
	if d := decide(t, s, "codex"); d.Routine || d.Urgent || !strings.Contains(d.Reason, "urgent limit 95%") {
		t.Fatalf("codex at 97: %+v", d)
	}
	exec(t, s, `delete from usage_readings where provider = 'codex'`) // unknown: its preference stands
	if d := decide(t, s, "claude"); d.PrefersElsewhere != "codex" {
		t.Fatalf("claude while codex is unknown: %+v", d)
	}
	if d := decide(t, s, "other"); !d.Routine || !d.Urgent || d.PrefersElsewhere != "" {
		t.Fatalf("an agent of no provider: %+v", d)
	}
}

// A known window over a limit counts even while another window is unknown: no one-session
// allowance then (the reviews' case: weekly fresh past its urgent limit, 5h stale, nobody working).
func TestDecidePartlyKnownOverLimit(t *testing.T) {
	s := db(t)
	reading(t, s, "claude", "weekly", 97, time.Minute, 48*time.Hour)
	d := decide(t, s, "claude")
	if d.Routine || d.Urgent || !strings.Contains(d.Reason, "claude at 97% of its weekly window (urgent limit 95%)") {
		t.Fatalf("weekly 97, 5h unknown: %+v", d)
	}
	reading(t, s, "claude", "weekly", 80, 0, 48*time.Hour)
	if d := decide(t, s, "claude"); d.Routine || !d.Urgent {
		t.Fatalf("weekly 80, 5h unknown: %+v", d)
	}
	reading(t, s, "codex", "weekly", 10, time.Minute, 48*time.Hour)
	if d := decide(t, s, "codex"); d.PrefersElsewhere != "" {
		t.Fatalf("claude's issues are not kept for it while a known window is over its limit: %+v", d)
	}
	reading(t, s, "claude", "weekly", 20, -time.Second, 48*time.Hour)
	d = decide(t, s, "claude") // weekly fine, 5h unknown: the one-session allowance, with the reason
	if !d.Routine {
		t.Fatalf("weekly 20, 5h unknown, nobody working: %+v", d)
	}
	working(t, s, agent(t, s, "claude"))
	if d := decide(t, s, "claude"); d.Routine || !strings.Contains(d.Reason, "claude usage unknown (5h: no reading)") {
		t.Fatalf("reason: %+v", d)
	}
	// Weekly between routine and urgent, 5h unknown: urgent work only, and one session at a
	// time (the unknown window may be past urgent).
	reading(t, s, "claude", "weekly", 75, -2*time.Second, 48*time.Hour)
	if d := decide(t, s, "claude"); d.Routine || d.Urgent || !strings.Contains(d.Reason, "one claude session at a time") {
		t.Fatalf("weekly 75, 5h unknown, one working: %+v", d)
	}
	exec(t, s, `delete from claims`)
	if d := decide(t, s, "claude"); d.Routine || !d.Urgent {
		t.Fatalf("weekly 75, 5h unknown, nobody working: %+v", d)
	}
}

// The gate is serialised per provider: with an unknown reading, of 16 concurrent decisions that
// each start work at once, exactly one may (DESIGN §2, TestBudgetGateSerialised in claims runs
// the same through claim_next).
func TestDecideIsSerialised(t *testing.T) {
	s := db(t)
	agents := make([]string, 16)
	for i := range agents {
		agents[i] = agent(t, s, "claude")
	}
	var mu sync.Mutex
	allowed := 0
	var wg sync.WaitGroup
	for _, a := range agents {
		wg.Go(func() {
			err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				d, err := example.Decide(ctx, tx, "claude")
				if err != nil || !d.Routine {
					return err
				}
				_, err = tx.Exec(ctx, `with ses as (insert into sessions (agent, provider, started_by, state)
					values ($1, 'claude', 'owner', 'running') returning id)
					insert into claims (repo, issue, agent, session_id, state, lease_until)
					select 't/budget', (random() * 1000000)::int, $1, id, 'working', now() + interval '15 minutes' from ses`, a)
				if err == nil {
					mu.Lock()
					allowed++
					mu.Unlock()
				}
				return err
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if allowed != 1 {
		t.Fatalf("%d sessions started with an unknown reading", allowed)
	}
}

type recorder struct {
	mu   sync.Mutex
	sent []notify.Notice
}

func (r *recorder) Notify(_ context.Context, n notify.Notice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, n)
	return nil
}

// A notice while a provider is at a limit (warning at routine, critical at urgent), ended when it
// is under again; nothing for an unknown reading.
func TestWatchNotices(t *testing.T) {
	s := db(t)
	rec := &recorder{}
	quiet := Policy{StaleAfter: example.StaleAfter, Providers: map[string]Limits{}} // no unknown-usage warning here
	for k, v := range example.Providers {
		v.WarnUnknownAfter = 0
		quiet.Providers[k] = v
	}
	w := &Watch{Store: s, Policy: quiet, Incidents: &notify.Incidents{Notifier: rec}, Route: "daily"}
	ctx := context.Background()
	round := func() []notify.Notice {
		t.Helper()
		rec.sent = nil
		if err := w.Round(ctx); err != nil {
			t.Fatal(err)
		}
		return rec.sent
	}
	if n := round(); len(n) != 0 {
		t.Fatalf("unknown readings: %+v", n)
	}
	reading(t, s, "codex", "weekly", 66, time.Minute, 48*time.Hour)
	n := round()
	if len(n) != 1 || n[0].Incident != "budget-codex" || n[0].Severity != "warning" || n[0].Route != "daily" ||
		!strings.Contains(n[0].Title, "codex at 66% of its weekly window") || !n[0].Until.After(time.Now()) {
		t.Fatalf("at routine: %+v", n)
	}
	reading(t, s, "codex", "weekly", 96, 0, 48*time.Hour)
	// Another severity is another alert for the notifier: the warning is ended, the critical posted.
	if n := round(); len(n) != 2 || n[0].Severity != "warning" || n[0].Until.After(time.Now()) ||
		n[1].Severity != "critical" || !n[1].Until.After(time.Now()) {
		t.Fatalf("at urgent: %+v", n)
	}
	reading(t, s, "codex", "weekly", 5, -time.Second, 7*24*time.Hour) // the window reset
	n = round()
	if len(n) != 1 || n[0].Incident != "budget-codex" || n[0].Until.After(time.Now()) {
		t.Fatalf("under again: %+v", n)
	}
	if n := round(); len(n) != 0 {
		t.Fatalf("ended once: %+v", n)
	}
	// A known window over the limit is noticed though another window is unknown, as a limit (not
	// as unknown usage, however long the other window has been missing).
	reading(t, s, "claude", "weekly", 80, -time.Second, 48*time.Hour)
	if n := round(); len(n) != 1 || n[0].Incident != "budget-claude" {
		t.Fatalf("claude weekly 80, 5h unknown: %+v", n)
	}
}

// No reading of any window for warn_unknown_after: a warning,
// ended when a figure arrives. Claude has none set: its quiet nights are no fault.
func TestWatchUnknownForLong(t *testing.T) {
	s := db(t)
	rec := &recorder{}
	w := &Watch{Store: s, Policy: example, Incidents: &notify.Incidents{Notifier: rec}, Route: "ops"}
	ctx := context.Background()
	if err := w.Round(ctx); err != nil || len(rec.sent) != 1 || rec.sent[0].Incident != "budget-unknown-codex" ||
		!strings.Contains(rec.sent[0].Title, "No codex usage reading for ever") || !strings.Contains(rec.sent[0].Body, "weekly: no reading") {
		t.Fatalf("never read: %v %+v", err, rec.sent)
	}
	rec.sent = nil
	reading(t, s, "codex", "weekly", 10, 121*time.Minute, 48*time.Hour)
	reading(t, s, "claude", "weekly", 10, 25*time.Hour, 48*time.Hour)
	if err := w.Round(ctx); err != nil || len(rec.sent) != 1 || !strings.Contains(rec.sent[0].Title, "No codex usage reading for 2h1m") {
		t.Fatalf("an hour old: %v %+v", err, rec.sent)
	}
	rec.sent = nil
	reading(t, s, "codex", "weekly", 10, 40*time.Minute, 48*time.Hour) // stale for the gate, recent enough here
	if err := w.Round(ctx); err != nil || len(rec.sent) != 1 || rec.sent[0].Incident != "budget-unknown-codex" || rec.sent[0].Until.After(time.Now()) {
		t.Fatalf("read 40 minutes ago: %v %+v", err, rec.sent)
	}
}

// A provider whose login failed gets no new work, and its Prefers issues go to the other
// provider; an unknown login holds nothing back.
func TestDecideFailedLogin(t *testing.T) {
	s := db(t)
	exec(t, s, `delete from auth_checks`)
	p := example
	p.Logins = &auth.Policy{WarnBefore: 5 * 24 * time.Hour, StaleAfter: 45 * time.Minute}
	reading(t, s, "codex", "weekly", 10, time.Minute, 48*time.Hour)
	reading(t, s, "claude", "weekly", 10, time.Minute, 48*time.Hour)
	reading(t, s, "claude", "5h", 10, time.Minute, time.Hour)
	run := func(provider string) (d Decision) {
		t.Helper()
		if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
			d, err = p.Decide(ctx, tx, provider)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := run("claude"); !d.Routine || d.PrefersElsewhere != "codex" {
		t.Fatalf("no checks: %+v", d)
	}
	exec(t, s, `insert into auth_checks (provider, checked_at, logged_in) values ('claude', now() - interval '16 minutes', false)`)
	if d := run("claude"); !d.Routine {
		t.Fatalf("one check saying logged out: %+v", d)
	}
	exec(t, s, `insert into auth_checks (provider, checked_at, logged_in) values ('claude', now() - interval '1 minute', false)`)
	if d := run("claude"); d.Routine || d.Urgent || !strings.Contains(d.Reason, "login: claude: logged out, twice running; no new work for claude") {
		t.Fatalf("claude logged out: %+v", d)
	}
	if d := run("codex"); !d.Routine || d.PrefersElsewhere != "" {
		t.Fatalf("codex while claude's login failed: %+v", d)
	}
}

func TestBudgetFollowsStatusLineInOnePoll(t *testing.T) {
	s := db(t)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	measured := at.Add(-30 * time.Minute)
	d := usage.Dir{Path: t.TempDir(), Now: func() time.Time { return measured }}
	rec := usage.Recorder{Store: s, Source: d}
	redraw := func(used float64) {
		t.Helper()
		input := fmt.Sprintf(`{"session_id":"a","rate_limits":{
			"five_hour":{"used_percentage":%g,"resets_at":%d},
			"seven_day":{"used_percentage":5,"resets_at":%d}}}`, used, at.Add(time.Hour).Unix(), at.Add(24*time.Hour).Unix())
		if err := d.WriteStatusLine([]byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() State {
		t.Helper()
		if err := rec.Record(t.Context()); err != nil {
			t.Fatal(err)
		}
		return evaluate(t, s, example, "claude")
	}
	redraw(90)
	if st := poll(); st.Known || len(st.Unknown) != 2 {
		t.Fatalf("before confirmation, both windows should be stale: %+v", st)
	}
	measured = at
	other := fmt.Sprintf(`{"schema_version":1,"tool":"codex","updated_at":%d,
		"windows":{"weekly":{"used_percent":30,"window_minutes":10080}}}`, at.Unix())
	if err := os.WriteFile(filepath.Join(d.Path, "codex.json"), []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	redraw(90) // same percentages and reset times, fresh measurement
	if st := poll(); !st.Known || !example.OverLimit(st, Routine) {
		t.Fatalf("before reset: %+v", st)
	}
	redraw(10.5) // same reset and same second
	if st := poll(); !st.Known || st.Used != 10.5 || example.OverLimit(st, Routine) {
		t.Fatalf("after reset: %+v", st)
	}
	if err := os.Remove(filepath.Join(d.Path, "claude.json")); err != nil {
		t.Fatal(err)
	}
	redraw(10.5) // idle
	if st := poll(); st.Known || st.Window != "" || len(st.Unknown) != 2 {
		t.Fatalf("after clear: %+v", st)
	}
	if st := evaluate(t, s, example, "codex"); !st.Known || st.Used != 30 {
		t.Fatalf("cleared the other provider: %+v", st)
	}
	redraw(12)
	if st := poll(); st.Known || st.Used != 12 || strings.Join(st.Unknown, ",") != "weekly" {
		t.Fatalf("only the short window changed: %+v", st)
	}
	at = at.Add(time.Minute) // both reset times change
	measured = at
	redraw(12)
	if st := poll(); !st.Known || st.Used != 12 {
		t.Fatalf("after new reading: %+v", st)
	}
}
