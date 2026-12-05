package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

var policy = Policy{WarnBefore: 5 * 24 * time.Hour, StaleAfter: 45 * time.Minute}

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Mkdir(filepath.Join(d, "auth"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(d, "auth", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

// The writers' files: Claude with an expiry and no authenticated call, Codex with one.
func TestDirReadsTheChecks(t *testing.T) {
	now := time.Unix(1900000000, 0)
	d := Dir{Path: folder(t, map[string]string{
		"claude.json": `{"schema_version":1,"tool":"claude","source":"claude auth status","checked_at":1899999700,
			"logged_in":true,"auth_method":"claude.ai","expires_at":1902000000,"works":null,"error":null}`,
		"codex.json": `{"schema_version":1,"tool":"codex","source":"codex.app-server","checked_at":1899999400,
			"logged_in":true,"account_type":"chatgpt","expires_at":null,"works":false,"error":"TimeoutError: no reply in time"}`,
	}), Now: func() time.Time { return now }}
	cs, err := d.Checks(context.Background())
	if err != nil || len(cs) != 2 {
		t.Fatalf("%v %+v", err, cs)
	}
	cl, cx := cs[0], cs[1]
	if cl.Provider != "claude" || !*cl.LoggedIn || cl.Works != nil || cl.ExpiresAt.Unix() != 1902000000 || cl.CheckedAt.Unix() != 1899999700 {
		t.Fatalf("claude %+v", cl)
	}
	if cx.Provider != "codex" || *cx.Works || !cx.ExpiresAt.IsZero() || cx.Error != "TimeoutError: no reply in time" {
		t.Fatalf("codex %+v", cx)
	}
	for name, body := range map[string]string{
		"wrong tool": `{"schema_version":1,"tool":"claude","checked_at":1899999400,"logged_in":true}`,
		"version":    `{"schema_version":2,"tool":"codex","checked_at":1899999400,"logged_in":true}`,
		"no time":    `{"schema_version":1,"tool":"codex","logged_in":true}`,
		"future":     `{"schema_version":1,"tool":"codex","checked_at":1900007199,"logged_in":true}`,
		"not json":   `{`,
	} {
		d := Dir{Path: folder(t, map[string]string{"codex.json": body}), Now: func() time.Time { return now }}
		if cs, err := d.Checks(context.Background()); err != nil || len(cs) != 0 {
			t.Errorf("%s: %v %+v", name, err, cs)
		}
	}
	if _, err := (Dir{Path: filepath.Join(t.TempDir(), "absent")}).Checks(context.Background()); err == nil {
		t.Fatal("a missing folder must be an error")
	}
}

func db(t *testing.T) *store.Store {
	t.Helper()
	s := storetest.OpenSchema(t, "test_auth")
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `delete from auth_checks`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

func record(t *testing.T, s *store.Store, cs ...Check) {
	t.Helper()
	if err := Record(context.Background(), s, cs); err != nil {
		t.Fatal(err)
	}
}

func judge(t *testing.T, s *store.Store, provider string) (st Status) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
		st, err = policy.Judge(ctx, tx, provider)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func ago(d time.Duration) time.Time { return time.Now().Add(-d).Truncate(time.Second) }

func TestJudge(t *testing.T) {
	expiresSoon, expired := time.Now().Add(4*24*time.Hour), ago(time.Minute)
	cases := []struct {
		name   string
		checks []Check // oldest first
		want   Health
		reason string
	}{
		{"no check", nil, Unknown, "no login check yet"},
		{"ok", []Check{{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: yes()}}, OK, ""},
		{"logged out once", []Check{{CheckedAt: ago(time.Minute), LoggedIn: no()}}, Unknown, "logged out, once"},
		{"logged out twice", []Check{{CheckedAt: ago(16 * time.Minute), LoggedIn: no()}, {CheckedAt: ago(time.Minute), LoggedIn: no()}}, Failed, "logged out, twice running"},
		{"a first refusal", []Check{{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"}}, Unknown, "once"},
		{"one refusal after a good check", []Check{
			{CheckedAt: ago(11 * time.Minute), LoggedIn: yes(), Works: yes()},
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"}}, Unknown, "once"},
		{"two refusals", []Check{
			{CheckedAt: ago(11 * time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"},
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"}}, Failed, "refused (RuntimeError: error code 401), twice running"},
		{"a stale refusal before a fresh one", []Check{
			{CheckedAt: ago(2 * time.Hour), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"},
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"}}, Unknown, "once"},
		{"the tool would not start, twice", []Check{ // a checker that could not start the tool: works false, logged_in null
			{CheckedAt: ago(11 * time.Minute), Works: no(), Error: "FileNotFoundError"},
			{CheckedAt: ago(time.Minute), Works: no(), Error: "FileNotFoundError"}}, Unknown, "could not tell (FileNotFoundError)"},
		{"expiring", []Check{{CheckedAt: ago(time.Minute), LoggedIn: yes(), ExpiresAt: expiresSoon}}, Expiring, "expires at"},
		{"not yet expiring", []Check{{CheckedAt: ago(time.Minute), LoggedIn: yes(), ExpiresAt: time.Now().Add(6 * 24 * time.Hour)}}, OK, ""},
		{"expired, however old the check", []Check{{CheckedAt: ago(3 * time.Hour), LoggedIn: yes(), ExpiresAt: expired}}, Failed, "expired at"},
		{"an expiry kept through checks that could not tell", []Check{
			{CheckedAt: ago(40 * time.Minute), LoggedIn: yes(), ExpiresAt: expired},
			{CheckedAt: ago(20 * time.Minute), Error: "TimeoutExpired"},
			{CheckedAt: ago(time.Minute), Error: "TimeoutExpired"}}, Failed, "expired at"},
		{"renewed", []Check{
			{CheckedAt: ago(40 * time.Minute), LoggedIn: yes(), ExpiresAt: expired},
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), ExpiresAt: time.Now().Add(30 * 24 * time.Hour)}}, OK, ""},
		{"stale", []Check{{CheckedAt: ago(61 * time.Minute), LoggedIn: yes()}}, Unknown, "the last login check was 1h"},
		{"two timeouts are no refusal", []Check{
			{CheckedAt: ago(11 * time.Minute), LoggedIn: yes(), Works: no(), Error: "TimeoutError: no reply in time"},
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "TimeoutError: no reply in time"}}, OK, ""},
		{"stale but expiring", []Check{{CheckedAt: ago(61 * time.Minute), LoggedIn: yes(), ExpiresAt: time.Now().Add(24 * time.Hour)}}, Expiring, ""},
		{"a check dated ahead of the clock is ignored", []Check{
			{CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: yes()},
			{CheckedAt: time.Now().Add(10 * time.Minute).Truncate(time.Second), LoggedIn: no()},
			{CheckedAt: time.Now().Add(11 * time.Minute).Truncate(time.Second), LoggedIn: no()}}, OK, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := db(t)
			for i := range c.checks {
				c.checks[i].Provider = "codex"
			}
			record(t, s, c.checks...)
			st := judge(t, s, "codex")
			if st.Health != c.want || !strings.Contains(st.Reason, c.reason) {
				t.Fatalf("got %s %q", st.Health, st.Reason)
			}
		})
	}
}

// One row per check, however often the same file is read; old checks go.
func TestRecordOnce(t *testing.T) {
	s := db(t)
	c := Check{Provider: "claude", CheckedAt: ago(time.Minute), LoggedIn: yes()}
	record(t, s, c, c)
	record(t, s, c, Check{Provider: "claude", CheckedAt: ago(31 * 24 * time.Hour), LoggedIn: yes()})
	var n int
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from auth_checks`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
}

type fixed []Check

func (f fixed) Checks(context.Context) ([]Check, error) { return f, nil }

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

// A warning from warn_before ahead of an expiry until it is renewed (past the expiry too, beside the
// critical), a critical while a login fails twice running, a warning while the login is not being
// checked; each ended when resolved, and one post per round while it lasts.
func TestWatchNotices(t *testing.T) {
	s := db(t)
	rec := &recorder{}
	w := &Watch{Store: s, Policy: policy, Incidents: &notify.Incidents{Notifier: rec}, Route: "ops"}
	ctx := context.Background()
	round := func(checks ...Check) map[string]notify.Notice {
		t.Helper()
		rec.sent = nil
		w.Source = fixed(checks)
		if err := w.Round(ctx); err != nil {
			t.Fatal(err)
		}
		out := map[string]notify.Notice{}
		for _, n := range rec.sent {
			if _, dup := out[n.Incident]; dup {
				t.Fatalf("posted twice in a round: %+v", rec.sent)
			}
			out[n.Incident] = n
		}
		return out
	}
	live := func(n notify.Notice) bool { return n.Until.After(time.Now()) }
	ok := func(p string, at time.Duration) Check {
		return Check{Provider: p, CheckedAt: ago(at), LoggedIn: yes(), Works: yes()}
	}
	n := round()
	if len(n) != 2 || !live(n["auth-unchecked-claude"]) || !live(n["auth-unchecked-codex"]) {
		t.Fatalf("no checks yet: %+v", n)
	}
	soon := time.Now().Add(5 * 24 * time.Hour)
	n = round(Check{Provider: "claude", CheckedAt: ago(3 * time.Minute), LoggedIn: yes(), ExpiresAt: soon}, ok("codex", 3*time.Minute))
	e := n["auth-expiry-claude"]
	if len(n) != 3 || !live(e) || e.Severity != "warning" || e.Route != "ops" || !strings.Contains(e.Title, "expires in 4 days") ||
		!strings.Contains(e.Body, "`claude auth login`") || !strings.Contains(e.Body, "no new work") ||
		live(n["auth-unchecked-claude"]) || live(n["auth-unchecked-codex"]) {
		t.Fatalf("expiring: %+v", n)
	}
	// It expires: the warning stays (now "has expired"), the critical joins it.
	exec := func(sql string) {
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`update auth_checks set expires_at = now() - interval '1 minute' where provider = 'claude'`)
	exec(`update auth_checks set checked_at = checked_at - interval '2 hours' where provider = 'claude'`) // and its checker stopped
	n = round()
	if len(n) != 3 || !live(n["auth-unchecked-claude"]) || !live(n["auth-expiry-claude"]) || !strings.Contains(n["auth-expiry-claude"].Title, "has expired") ||
		n["auth-failed-claude"].Severity != "critical" || !live(n["auth-failed-claude"]) || !strings.Contains(n["auth-failed-claude"].Body, "`claude auth login`") {
		t.Fatalf("expired: %+v", n)
	}
	// Renewed: both end.
	n = round(Check{Provider: "claude", CheckedAt: ago(time.Minute), LoggedIn: yes(), ExpiresAt: time.Now().Add(30 * 24 * time.Hour)})
	if len(n) != 3 || live(n["auth-expiry-claude"]) || live(n["auth-failed-claude"]) || live(n["auth-unchecked-claude"]) {
		t.Fatalf("renewed: %+v", n)
	}
	// Codex refused twice running: critical; works again: ended.
	n = round(Check{Provider: "codex", CheckedAt: ago(2 * time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"})
	if len(n) != 0 {
		t.Fatalf("one refusal: %+v", n)
	}
	n = round(Check{Provider: "codex", CheckedAt: ago(time.Minute), LoggedIn: yes(), Works: no(), Error: "RuntimeError: error code 401"})
	if len(n) != 1 || !live(n["auth-failed-codex"]) || !strings.Contains(n["auth-failed-codex"].Body, "`codex login`") {
		t.Fatalf("two refusals: %+v", n)
	}
	if n := round(ok("codex", 0)); len(n) != 1 || live(n["auth-failed-codex"]) {
		t.Fatalf("codex works again: %+v", n)
	}
	if n := round(); len(n) != 0 {
		t.Fatalf("nothing left: %+v", n)
	}
}

func TestInWords(t *testing.T) {
	for d, want := range map[time.Duration]string{5*24*time.Hour + time.Hour: "5 days", 47 * time.Hour: "47 hours", 90 * time.Minute: "90 minutes", -time.Minute: "0 minutes"} {
		if got := inWords(d); got != want {
			t.Errorf("%s: %q", d, got)
		}
	}
}
