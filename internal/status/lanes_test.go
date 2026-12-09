package status

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/store"
)

// todo puts an open issue on the board in Todo at a position, its Status changed `age` ago.
func todo(t *testing.T, s *store.Store, repo string, n, position int, size, body string, age time.Duration, labels ...string) {
	t.Helper()
	exec(t, s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, $2::int, $2::int, $1 || ($2::int)::text, 'issue ' || ($2::int)::text, $3, 'open', $4, false, now(), now())`, repo, n, body, append([]string{}, labels...))
	fields := fmt.Sprintf(`{"Status":{"Name":"Todo","UpdatedAt":%q},"Size":{"Name":%q}}`,
		time.Now().Add(-age).UTC().Format(time.RFC3339), size)
	exec(t, s, `insert into board_items (board, item_id, repo, number, fields, position, updated_at)
		values ('acme/1', $1 || ($2::int)::text, $1, $2::int, $3::jsonb, $4, now())`, repo, n, fields, position)
}

// Two repositories: each lane lists its Todo issues urgent first, then in board order, with the
// dispatcher's reason each waits, and its claims, pull requests and places.
func TestLanes(t *testing.T) {
	s := world(t)
	exec(t, s, `delete from claims; delete from board_items; delete from pull_requests; delete from usage_readings`)
	usage := func(percent int) {
		exec(t, s, `delete from usage_readings`)
		exec(t, s, `insert into usage_readings (provider, window_name, used_percent, resets_at, measured_at)
			values ('claude', 'weekly', $1, now() + interval '3 days', now()), ('claude', '5h', $1, now() + interval '2 hours', now())`, percent)
	}
	usage(10)
	exec(t, s, `update sessions set gone_at = ended_at where ended_at is not null`)
	const a, b = "acme/api", "acme/web"
	old := time.Hour
	touches := func(p string) string { return "### Touches\n\n" + p + "\n" }

	// At work in acme/api, on api/.
	todo(t, s, a, 1, 1, "S", touches("api"), old)
	exec(t, s, `insert into claims (repo, issue, agent, session_id, state, lease_until)
		values ($1, 1, 'w-claude', '00000000-0000-0000-0000-000000000001', 'working', now() + interval '15 minutes')`, a)
	exec(t, s, `update sessions set repo = $1, issue = 1 where id = '00000000-0000-0000-0000-000000000001'`, a)

	todo(t, s, a, 2, 2, "S", touches("api/v2"), old)
	todo(t, s, a, 3, 3, "L", touches("docs"), old)
	todo(t, s, a, 4, 4, "S", touches("docs"), old, "blocked")
	todo(t, s, a, 5, 5, "S", touches("docs"), old, "who:human-only")
	todo(t, s, a, 6, 6, "S", touches("docs"), time.Minute)
	todo(t, s, a, 7, 7, "S", touches("docs"), old)
	todo(t, s, a, 8, 8, "S", touches("docs"), old, "urgent")
	todo(t, s, b, 2, 2, "S", touches("pages"), old)
	todo(t, s, b, 1, 1, "S", touches("pages"), old)

	// Two pull requests in review in acme/web: one passes its gate, one does not; one landed.
	for n, gate := range map[int]string{
		11: `[{"name":"checks green","ok":true,"detail":"success on abc1234","head":"abc1234"}]`,
		12: `[{"name":"checks green","ok":false,"detail":"failure on def5678","head":"def5678"}]`,
	} {
		todo(t, s, b, n, n, "S", touches("assets"), old)
		exec(t, s, `insert into claims (repo, issue, agent, state, pull_number, gate_checks, gate_checked_at, conflict_at)
			values ($1, $2::int, 'w-claude', 'review', $2::int + 100, $3::jsonb, now(), case when $2::int = 12 then now() end)`, b, n, gate)
	}
	exec(t, s, `insert into pull_requests (repo, number, state, head_ref, head_sha, body, updated_at) values
		($1, 111, 'open', 'p', 'abc1234', '', now()), ($1, 112, 'open', 'q', 'def5678', '', now())`, b)
	exec(t, s, `insert into cursors (repo, stream, updated_at) values ($1, 'pulls', now())`, b)
	exec(t, s, `insert into pull_requests (repo, number, state, merged_at, head_ref, body, updated_at) values
		($1, 90, 'closed', now(), 'x', '', now()), ($1, 80, 'closed', now() - interval '2 days', 'y', '', now())`, b)

	in := inputs
	in.Dispatch = &dispatch.Dispatcher{
		Claims:  &claims.Service{Board: board.IDs{Login: "acme", Number: 1}, Budget: in.Budget},
		Workers: map[string]dispatch.Worker{"claude": {Agent: "w-claude"}},
		Places: dispatch.Places{Max: 5, Repo: map[string]map[string]int{a: {"claude": 2}, b: {"claude": 0}},
			Review: map[string]map[string]int{a: {"claude": 1}, b: {"claude": 1}}},
	}
	read := func() Snapshot {
		t.Helper()
		snap, err := Read(context.Background(), s, in)
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Lanes) != 2 || snap.Lanes[0].Repo != a || snap.Lanes[1].Repo != b {
			t.Fatalf("lanes: %+v", snap.Lanes)
		}
		return snap
	}
	queue := func(l Lane) string {
		var out []string
		for _, w := range l.Queue {
			out = append(out, fmt.Sprintf("%d:%s", w.Issue, w.Wait))
		}
		return strings.Join(out, ", ")
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %q, want %q", what, got, want)
		}
	}

	snap := read()
	api, web := snap.Lanes[0], snap.Lanes[1]
	check("api queue", queue(api), "8:, 2:Touches overlap: the claim on #1, 3:size L, 4:blocked, 5:human-only, 6:grace period, 7:")
	check("web queue", queue(web), "1:no place, 2:no place")
	check("api places", fmt.Sprintf("%+v", api.Places), "[{Provider:claude Workers:1 WorkersMax:2 Reviewers:0 ReviewerMax:1}]")
	if len(api.Working) != 1 || api.Working[0].Agent != "w-claude" || api.Working[0].Model == nil || *api.Working[0].Model != "opus" {
		t.Errorf("working: %+v", api.Working)
	}
	if len(web.Ready) != 1 || *web.Ready[0].Pull != 111 || web.Ready[0].Checks != "success on abc1234" {
		t.Errorf("ready: %+v", web.Ready)
	}
	if len(web.Review) != 1 || *web.Review[0].Pull != 112 || !web.Review[0].Conflict || web.Review[0].Rounds != 3 {
		t.Errorf("review: %+v", web.Review)
	}
	if len(web.Landed) != 1 || web.Landed[0].Pull != 90 {
		t.Errorf("landed today: %+v", web.Landed)
	}
	if snap.Machine != (Machine{Sessions: 1, Max: 5}) {
		t.Errorf("machine: %+v", snap.Machine)
	}
	rec := httptest.NewRecorder()
	Handler(func(r *http.Request) (Snapshot, error) { return Read(r.Context(), s, in) }, nil, nil, quiet).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	for _, key := range []string{`"lanes":[`, `"machine":{"sessions":1,"max_sessions":5}`, `"workers_max":2`, `"wait":"size L"`, `"dispatcher":{`, `"providers":[`} {
		if !strings.Contains(rec.Body.String(), key) {
			t.Errorf("/api/status lacks %s", key)
		}
	}

	// A push after the gate was read: the old result does not make the new head ready.
	exec(t, s, `update pull_requests set head_sha = 'fff0000' where number = 111`)
	if web := read().Lanes[1]; len(web.Ready) != 0 || len(web.Review) != 2 {
		t.Errorf("after a push: ready %+v, review %+v", web.Ready, web.Review)
	}
	exec(t, s, `update pull_requests set head_sha = 'abc1234' where number = 111`)
	// Nor while the pulls are not polled: the head may have moved unseen.
	exec(t, s, `update cursors set updated_at = now() - interval '1 hour' where repo = $1`, b)
	if web := read().Lanes[1]; len(web.Ready) != 0 {
		t.Errorf("stale mirror: ready %+v", web.Ready)
	}

	// The queue is not cut short, in this lane or a later one.
	exec(t, s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		select $1, n, n, 'many' || n, 'many', '', 'open', '{}', false, now(), now() from generate_series(1000, 1599) n`, a)
	exec(t, s, `insert into board_items (board, item_id, repo, number, fields, position, updated_at)
		select 'acme/1', 'many' || n, $1, n, '{"Status":{"Name":"Todo"}}'::jsonb, 0, now() from generate_series(1000, 1599) n`, a)
	snap = read()
	if len(snap.Lanes[0].Queue) != 607 || len(snap.Lanes[1].Queue) != 2 {
		t.Errorf("long queue: %d and %d", len(snap.Lanes[0].Queue), len(snap.Lanes[1].Queue))
	}
	exec(t, s, `delete from board_items where item_id like 'many%'`)

	// At the routine limit only urgent work may start.
	usage(80)
	check("over budget", queue(read().Lanes[0]), "8:, 2:Touches overlap: the claim on #1, 3:size L, 4:blocked, 5:human-only, 6:grace period, 7:budget")
}

// A claim with changes requested says what else than a place its fix round waits for.
func TestHeldFix(t *testing.T) {
	s := world(t)
	exec(t, s, `update claims set state = 'review', lease_until = null, pull_number = 9, changes_requested = true
		where repo = 't/status' and closed_at is null`)
	in := inputs
	in.Dispatch = &dispatch.Dispatcher{Claims: &claims.Service{}}
	snap, err := Read(context.Background(), s, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Claims) != 1 || snap.Claims[0].Held == nil || !strings.HasPrefix(*snap.Claims[0].Held, "no dispatcher worker") {
		t.Fatalf("claims %+v", snap.Claims)
	}
}
