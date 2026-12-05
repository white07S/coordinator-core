package digest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/notify"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

type recorder struct {
	sent []notify.Notice
	fail error
}

func (r *recorder) Notify(_ context.Context, n notify.Notice) error {
	if r.fail != nil {
		return r.fail
	}
	r.sent = append(r.sent, n)
	return nil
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

func world(t *testing.T) (*store.Store, *leader.Lease) {
	t.Helper()
	s := storetest.OpenSchema(t, "test_digest")
	exec(t, s, `delete from claims; delete from dispatches; delete from claim_session_tokens; delete from sessions; delete from requests;
		delete from digest_tokens; delete from agents; delete from issues; delete from board_items; delete from usage_readings; delete from digests;
		delete from leader where name = 'digest-test'`)
	exec(t, s, `insert into agents (name, provider, token_hash) values ('w-claude', 'claude', 'x'), ('me', 'claude', 'y')`)
	exec(t, s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at) values
		('t/d', 1, 1, 'I_1', 'Merged work', '', 'closed', '{}', false, now(), now()),
		('t/d', 2, 2, 'I_2', 'Waiting on another', '', 'open', '{blocked}', false, now(), now()),
		('t/d', 3, 3, 'I_3', 'Forgotten', '', 'open', '{}', false, now(), now()),
		('t/d', 4, 4, 'I_4', 'Idle worker', '', 'open', '{}', false, now(), now())`)
	exec(t, s, `insert into sessions (id, agent, provider, model, repo, issue, started_by, state, activity, activity_at) values
		('00000000-0000-0000-0000-0000000000d1', 'w-claude', 'claude', 'sonnet', 't/d', 1, 'dispatcher', 'running', null, null),
		('00000000-0000-0000-0000-0000000000d4', 'w-claude', 'claude', 'opus', 't/d', 4, 'dispatcher', 'running', 'idle', now() - interval '2 hours')`)
	exec(t, s, `insert into claims (repo, issue, agent, session_id, state, closed_at, close_reason, tokens, last_activity_at) values
		('t/d', 1, 'w-claude', '00000000-0000-0000-0000-0000000000d1', 'review', now() - interval '1 hour', 'merged', 2500000, now() - interval '1 hour')`)
	exec(t, s, `insert into claims (repo, issue, agent, state, lease_until, last_activity_at) values
		('t/d', 3, 'me', 'working', now() + interval '1 minute', now() - interval '2 days')`)
	exec(t, s, `insert into claims (repo, issue, agent, session_id, state, lease_until, tokens, last_activity_at) values
		('t/d', 4, 'w-claude', '00000000-0000-0000-0000-0000000000d4', 'working', now() + interval '10 minutes', 400000, now())`)
	exec(t, s, `insert into usage_readings (provider, window_name, used_percent, resets_at, measured_at) values
		('claude', 'weekly', 41, now() + interval '3 days', now()),
		('codex', 'weekly', 99, now() + interval '3 days', now() - interval '7 hours')`)
	exec(t, s, `insert into leader (name) values ('digest-test')`)
	lease := leader.New(s, "digest-test", time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); !ok || err != nil {
		t.Fatalf("lease %v %v", ok, err)
	}
	return s, lease
}

// Before its time nothing; after it, one digest a day with done, blocked, stale and spend;
// a notifier that fails leaves the day unsent, and it is tried again.
func TestDigest(t *testing.T) {
	s, lease := world(t)
	rec := &recorder{}
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(4 * time.Hour)
	d := &Digest{Store: s, Lease: lease, Notifier: rec, Route: "daily", At: 5*time.Hour + 30*time.Minute,
		Now: func() time.Time { return now }}
	if err := d.Round(context.Background()); err != nil || len(rec.sent) != 0 {
		t.Fatalf("before its time: %v %v", err, rec.sent)
	}
	now = now.Add(2 * time.Hour)
	rec.fail = errors.New("down")
	if err := d.Round(context.Background()); err == nil {
		t.Fatal("a failed notice must be an error")
	}
	rec.fail = nil
	if err := d.Round(context.Background()); err != nil || len(rec.sent) != 1 {
		t.Fatalf("due: %v %v", err, rec.sent)
	}
	if err := d.Round(context.Background()); err != nil || len(rec.sent) != 1 {
		t.Fatalf("sent twice: %v %v", err, rec.sent)
	}
	n := rec.sent[0]
	if n.Incident != "daily-digest" || n.Route != "daily" || n.Severity != "info" || n.Until.IsZero() {
		t.Fatalf("notice %+v", n)
	}
	for _, want := range []string{"Done (merged) (1)", "t/d#1 Merged work — w-claude", "Blocked (1)", "t/d#2 Waiting on another",
		"Stale (2)", "t/d#3 Forgotten — me: working, nothing since", "t/d#4 Idle worker — w-claude: session idle since",
		"claude opus: 400k tokens over 1 claim(s)", "claude sonnet: 2.5M tokens over 1 claim(s)", "claude weekly 41%"} {
		if !strings.Contains(n.Body, want) {
			t.Errorf("body lacks %q:\n%s", want, n.Body)
		}
	}
	if strings.Count(n.Body, "t/d#4") != 1 || strings.Contains(n.Body, "codex weekly") {
		t.Errorf("an issue twice, or an old reading:\n%s", n.Body)
	}
	// The next day: due again, with what was spent since (100k more on), not the totals again.
	exec(t, s, `update claims set tokens = tokens + 100000 where repo = 't/d' and issue = 4`)
	now = now.Add(24 * time.Hour)
	if err := d.Round(context.Background()); err != nil || len(rec.sent) != 2 {
		t.Fatalf("the next day: %v %d", err, len(rec.sent))
	}
	if b := rec.sent[1].Body; !strings.Contains(b, "claude opus: 100k tokens over 1 claim(s)") || strings.Contains(b, "2.5M") {
		t.Errorf("spend since the last digest:\n%s", b)
	}
	// Without the lease nothing is recorded (another instance leads now).
	exec(t, s, `update leader set fence = fence + 1, holder = gen_random_uuid() where name = 'digest-test'`)
	now = now.Add(24 * time.Hour)
	if err := d.Round(context.Background()); err == nil {
		t.Fatal("recorded without the lease")
	}
	var days int
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from digests`).Scan(&days)
	}); err != nil || days != 2 {
		t.Fatalf("days recorded: %d %v", days, err)
	}
}

// A body longer than a chat channel shows is cut, keeping spend and usage at the top.
func TestTextCut(t *testing.T) {
	var s Summary
	for i := 0; i < 400; i++ {
		s.Stale = append(s.Stale, Item{Repo: "t/d", Issue: i, Title: strings.Repeat("x", 80), Note: strings.Repeat("y", 80)})
	}
	s.Spend = []Spend{{Provider: "claude", Model: "opus", Tokens: 1, Claims: 1}}
	text := s.Text()
	if len([]rune(text)) > maxBody || !strings.HasPrefix(text, "Spend since the last digest") || !strings.Contains(text, "and 392 more") {
		t.Fatalf("%d runes:\n%s", len([]rune(text)), text[:200])
	}
}
