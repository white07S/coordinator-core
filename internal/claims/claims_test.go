package claims

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/faultproxy"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// world is one test's repository, board and agents on the shared coordinator_test; its rows are
// kept apart by the repository name and the board key.
type world struct {
	t    *testing.T
	s    *store.Store
	svc  *Service
	repo string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldOn(t, storetest.Open(t))
}

// newWorldOn is a world on a given store (the budget tests use a schema of their own).
func newWorldOn(t *testing.T, s *store.Store) *world {
	t.Helper()
	name := storetest.Name(t)
	w := &world{t: t, s: s, repo: "t/" + name, svc: &Service{Store: s, Board: board.IDs{
		Login: name, Number: 1, ProjectID: "PVT_test",
		Status: board.Field{ID: "F_Status", Options: map[string]string{"Todo": "O_Todo", "In Progress": "O_IP", "In Review": "O_IR"}},
	}}}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			for _, q := range []string{
				`delete from claims where repo = $1`,
				`delete from outbox where order_key like $1 || '#%'`,
				`delete from issue_state where repo = $1`,
				`delete from issues where repo = $1`,
			} {
				if _, err := tx.Exec(ctx, q, w.repo); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `delete from board_items where board = $1`, w.svc.boardKey()); err != nil {
				return err
			}
			for _, q := range []string{
				`delete from claims where agent like $1 || '%'`,
				`delete from sessions where agent like $1 || '%'`,
				`delete from requests where agent like $1 || '%'`,
				`delete from agents where name like $1 || '%'`,
			} {
				if _, err := tx.Exec(ctx, q, w.agentPrefix()); err != nil {
					return err
				}
			}
			return nil
		})
	})
	return w
}

func (w *world) agentPrefix() string { return "c" + w.repo[len(w.repo)-8:] }

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// agent makes an agent with a unique name.
func (w *world) agent(provider string) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	name := fmt.Sprintf("%s-%x", w.agentPrefix(), b)
	w.exec(`insert into agents (name, provider, token_hash) values ($1, $2, $3)`, name, provider, b)
	return name
}

// issue puts an issue on the mirror and the board: Status, labels, its place, and how long ago
// its Status last changed.
func (w *world) issue(n int, status string, statusAge time.Duration, position int, labels ...string) {
	w.t.Helper()
	if labels == nil {
		labels = []string{}
	}
	w.exec(`insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, $2::int, $2::int, 'I_' || $1 || '_' || $2::text, 'Issue ' || $2::text, '', 'open', $3, false, now() - interval '1 day', now())`,
		w.repo, n, labels)
	fields, _ := json.Marshal(map[string]any{"Status": map[string]any{"Name": status, "UpdatedAt": time.Now().Add(-statusAge)}})
	w.exec(`insert into board_items (board, item_id, repo, number, fields, position, updated_at)
		values ($1, 'PVTI_' || $2 || '_' || $3::text, $2, $3::int, $4, $5, now())`, w.svc.boardKey(), w.repo, n, string(fields), position)
}

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func (w *world) claim(agent string) Next {
	w.t.Helper()
	next, err := w.svc.ClaimNext(context.Background(), agent, "", uuid())
	if err != nil {
		w.t.Fatal(err)
	}
	return next
}

func (w *world) count(sql string, args ...any) int {
	w.t.Helper()
	var n int
	err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&n)
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

const old = 3 * time.Hour // past the grace (30 min)

// Eligibility and order as designed: urgent first, then the agent's own assignment,
// then the board's order; never blocked, human-only, someone else's, in grace, not Todo, closed
// or a pull request.
func TestEligibilityAndOrder(t *testing.T) {
	w := newWorld(t)
	me, other := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 2)                      // unassigned, past grace: third
	w.issue(2, "Todo", time.Minute, 5, "owner:"+me) // mine: second, grace does not apply
	w.issue(3, "Todo", old, 9, "urgent")            // urgent: first
	w.issue(4, "Todo", 10*time.Minute, 1)           // unassigned, in grace: never
	w.issue(5, "Todo", old, 1, "blocked")           // blocked: never
	w.issue(6, "Todo", old, 1, "who:human-only")    // human only: never
	w.issue(7, "In Progress", old, 1)               // not Todo: never
	w.issue(8, "Todo", old, 1, "owner:"+other)      // someone else's: never
	w.issue(9, "Todo", old, 1)                      // closed, below: never
	w.issue(10, "Todo", old, 1)                     // a pull request, below: never
	w.exec(`update issues set state = 'closed' where repo = $1 and number = 9`, w.repo)
	w.exec(`update issues set is_pr = true where repo = $1 and number = 10`, w.repo)

	var got []int
	for range 4 {
		if c := w.claim(me).Claim; c != nil {
			got = append(got, c.Issue)
		}
	}
	if fmt.Sprint(got) != "[3 2 1]" {
		t.Fatalf("claimed %v, want [3 2 1]", got)
	}
	// For the other agent is its own assignment; after it, nothing is left.
	if c := w.claim(other).Claim; c == nil || c.Issue != 8 {
		t.Fatalf("the other agent got %+v, want its own #8", c)
	}
	if c := w.claim(other).Claim; c != nil {
		t.Fatalf("the other agent got #%d after its own", c.Issue)
	}
}

// Many claim_next at once over fewer issues: no issue is given twice (DESIGN §2).
func TestClaimNextConcurrent(t *testing.T) {
	w := newWorld(t)
	agent := w.agent("claude")
	for n := 1; n <= 20; n++ {
		w.issue(n, "Todo", old, n)
	}
	var mu sync.Mutex
	seen := map[int]int{}
	nothing := 0
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, err := w.svc.ClaimNext(context.Background(), agent, "", uuid())
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				t.Error(err)
			case next.Claim == nil:
				nothing++
			default:
				seen[next.Claim.Issue]++
			}
		}()
	}
	wg.Wait()
	for n, k := range seen {
		if k > 1 {
			t.Errorf("issue %d given %d times", n, k)
		}
	}
	if len(seen) != 20 || nothing != 44 {
		t.Fatalf("%d issues claimed, %d calls found nothing; want 20 and 44", len(seen), nothing)
	}
	if n := w.count(`select count(*) from claims where repo = $1 and closed_at is null`, w.repo); n != 20 {
		t.Fatalf("%d open claims", n)
	}
}

// A released session's token is refused for everything, and its attempts change nothing, after
// another session took the issue (DESIGN §2, fencing).
func TestStaleTokenRefused(t *testing.T) {
	w := newWorld(t)
	w.svc.Grace = time.Second // a release restarts the grace; wait it out below
	a, b := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 1)
	ca := w.claim(a).Claim
	if err := w.svc.Release(context.Background(), a, ca.ID, ca.Fence, uuid(), "test"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	cb := w.claim(b).Claim
	if cb == nil || cb.Issue != 1 || cb.Fence <= ca.Fence {
		t.Fatalf("b's claim %+v after a's %+v", cb, ca)
	}
	rows := w.count(`select count(*) from outbox where order_key = $1 || '#1'`, w.repo)
	ctx := context.Background()
	if _, err := w.svc.Heartbeat(ctx, a, ca.ID, ca.Fence); !errors.Is(err, ErrReleased) {
		t.Errorf("a's heartbeat: %v", err)
	}
	if err := w.svc.Release(ctx, a, ca.ID, ca.Fence, uuid(), ""); !errors.Is(err, ErrReleased) {
		t.Errorf("a's release: %v", err)
	}
	// Mixed tokens: a's claim with b's fence, b's claim with a's fence, b's claim as agent a.
	for _, tok := range []struct {
		agent, id string
		fence     int64
	}{{a, ca.ID, cb.Fence}, {b, cb.ID, ca.Fence}, {a, cb.ID, cb.Fence}, {b, "not-a-uuid", cb.Fence}} {
		if _, err := w.svc.Heartbeat(ctx, tok.agent, tok.id, tok.fence); !errors.Is(err, ErrReleased) {
			t.Errorf("token %+v: %v", tok, err)
		}
	}
	if n := w.count(`select count(*) from outbox where order_key = $1 || '#1'`, w.repo); n != rows {
		t.Fatalf("refused actions enqueued %d writes", n-rows)
	}
	if _, err := w.svc.Heartbeat(ctx, b, cb.ID, cb.Fence); err != nil {
		t.Fatalf("b's own heartbeat: %v", err)
	}
}

// A heartbeat after the lease ran out is refused, not resurrected.
func TestLateHeartbeatRefused(t *testing.T) {
	w := newWorld(t)
	w.svc.Lease = time.Second
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	c := w.claim(a).Claim
	if _, err := w.svc.Heartbeat(context.Background(), a, c.ID, c.Fence); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := w.svc.Heartbeat(context.Background(), a, c.ID, c.Fence); !errors.Is(err, ErrReleased) {
		t.Fatalf("a late heartbeat: %v", err)
	}
	if err := w.svc.Release(context.Background(), a, c.ID, c.Fence, uuid(), ""); !errors.Is(err, ErrReleased) {
		t.Fatalf("a late release: %v", err)
	}
}

// A retry with the same request id returns the first answer and does nothing again.
func TestRequestIDReturnsTheFirstAnswer(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	ctx := context.Background()
	req := uuid()
	first, err := w.svc.ClaimNext(ctx, a, "", req)
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.svc.ClaimNext(ctx, a, "", req)
	if err != nil || again.Claim == nil || *again.Claim != *first.Claim {
		t.Fatalf("retry gave %+v (%v), first %+v", again.Claim, err, first.Claim)
	}
	if n := w.count(`select count(*) from claims where repo = $1`, w.repo); n != 1 {
		t.Fatalf("%d claims after a retried claim_next", n)
	}
	rel := uuid()
	for range 2 {
		if err := w.svc.Release(ctx, a, first.Claim.ID, first.Claim.Fence, rel, ""); err != nil {
			t.Fatalf("release (and its retry): %v", err)
		}
	}
	if _, err := w.svc.ClaimNext(ctx, a, "", rel); !errors.Is(err, ErrRequestReused) {
		t.Fatalf("a request id reused for another call: %v", err)
	}
	if err := w.svc.Release(ctx, a, first.Claim.ID, first.Claim.Fence, rel, "another reason"); !errors.Is(err, ErrRequestReused) {
		t.Fatalf("a request id reused with other arguments: %v", err)
	}
	if _, err := w.svc.ClaimNext(ctx, a, "", "not-a-uuid"); err == nil {
		t.Fatal("a request id that is not a uuid was accepted")
	}
}

// Concurrent calls with the same request id: one claim, the same answer for all.
func TestConcurrentRetriesOfOneRequest(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	for n := 1; n <= 5; n++ {
		w.issue(n, "Todo", old, n)
	}
	req := uuid()
	var wg sync.WaitGroup
	answers := make(chan Next, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, err := w.svc.ClaimNext(context.Background(), a, "", req)
			if err != nil {
				t.Error(err)
			}
			answers <- next
		}()
	}
	wg.Wait()
	close(answers)
	var issue int
	for n := range answers {
		if n.Claim == nil || (issue != 0 && n.Claim.Issue != issue) {
			t.Fatalf("answers differ: %+v", n)
		}
		issue = n.Claim.Issue
	}
	if n := w.count(`select count(*) from claims where repo = $1`, w.repo); n != 1 {
		t.Fatalf("%d claims for one request", n)
	}
}

// A claim enqueues owner label, Status In Progress, the comment and the branch; a release gives
// the issue back the same way (DESIGN §3).
func TestClaimAndReleaseEnqueueTheirWrites(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(7, "Todo", old, 1)
	c := w.claim(a).Claim
	if c.Branch != fmt.Sprintf("7-issue-7-f%d-%s", c.Fence, strings.ReplaceAll(c.ID, "-", "")[:12]) {
		t.Errorf("branch %q", c.Branch)
	}
	if err := w.svc.Release(context.Background(), a, c.ID, c.Fence, uuid(), "too big"); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select kind || ':' || coalesce(payload->'args'->>'value', payload->'args'->>'option_name',
			payload->'args'->>'body', payload->'args'->>'name', '') from outbox where order_key = $1 || '#7' order by id`, w.repo)
		if err != nil {
			return err
		}
		kinds, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint([]string{"label:owner:" + a, "board_field:In Progress", "comment:Claimed by " + a,
		// no changes-requested removal: the claim was working, not in review
		"linked_branch:" + c.Branch, "label:owner:" + a, "board_field:Todo", "comment:Released by " + a + ": too big"})
	if fmt.Sprint(kinds) != want {
		t.Fatalf("outbox\n got %v\nwant %v", kinds, want)
	}
}

// One issue at a time per session; ending the session releases the issue it was working on.
func TestOneIssuePerSessionAndEndSession(t *testing.T) {
	w := newWorld(t)
	a, b := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	ctx := context.Background()
	c := w.claim(a).Claim
	if _, err := w.svc.ClaimNext(ctx, a, c.SessionID, uuid()); !errors.Is(err, ErrSessionClaim) {
		t.Fatalf("a second issue for one session: %v", err)
	}
	if _, err := w.svc.ClaimNext(ctx, b, c.SessionID, uuid()); !errors.Is(err, ErrNotYours) {
		t.Fatalf("another agent's session: %v", err)
	}
	if err := w.svc.EndSession(ctx, b, c.SessionID, c.ID, c.Fence, uuid()); !errors.Is(err, ErrNotYours) {
		t.Fatalf("ending another agent's session: %v", err)
	}
	if err := w.svc.EndSession(ctx, a, c.SessionID, "", 0, uuid()); !errors.Is(err, ErrReleased) {
		t.Fatalf("ending a session with a working claim, without its token: %v", err)
	}
	if err := w.svc.EndSession(ctx, a, c.SessionID, c.ID, c.Fence, uuid()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and close_reason = 'session-ended'`, c.ID); n != 1 {
		t.Fatal("ending the session did not release its issue")
	}
	if n := w.count(`select count(*) from sessions where id = $1::uuid and state = 'ended' and ended_at is not null`, c.SessionID); n != 1 {
		t.Fatal("the session is not ended")
	}
	if _, err := w.svc.Heartbeat(ctx, a, c.ID, c.Fence); !errors.Is(err, ErrReleased) {
		t.Fatalf("a heartbeat after the session ended: %v", err)
	}
}

func TestBranchName(t *testing.T) {
	for title, want := range map[string]string{
		"Store: schema and migrations with row security": "12-store-schema-and-migrations-with-row-sec-f42-6f1d2c3a0b4e",
		"  ???  ":           "12-f42-6f1d2c3a0b4e",
		"Ünïcode & Ümlauts": "12-n-code-mlauts-f42-6f1d2c3a0b4e",
	} {
		if got := branchName(12, title, 42, "6f1d2c3a-0b4e-4c5d-9e8f-7a6b5c4d3e2f"); got != want {
			t.Errorf("%q → %q, want %q", title, got, want)
		}
	}
	// A fence number handed out again (a lossy failover) still gives another branch: the claim id differs.
	if branchName(12, "x", 42, "aaaaaaaa-0000-4000-8000-000000000000") == branchName(12, "x", 42, "aaaaaaaa-0001-4000-8000-000000000000") {
		t.Fatal("two claims with one fence number got the same branch")
	}
}

// end_session is fenced like every action on a claim: a late request from an earlier claim of the
// same session cannot end the current one; after the lease ran out it ends the session only.
func TestEndSessionIsFenced(t *testing.T) {
	w := newWorld(t)
	w.svc.Lease = 2 * time.Second
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	ctx := context.Background()
	first := w.claim(a).Claim
	if err := w.svc.Release(ctx, a, first.ID, first.Fence, uuid(), ""); err != nil {
		t.Fatal(err)
	}
	second, err := w.svc.ClaimNext(ctx, a, first.SessionID, uuid()) // the same session, the next issue
	if err != nil || second.Claim == nil {
		t.Fatalf("second claim: %+v %v", second, err)
	}
	if err := w.svc.EndSession(ctx, a, first.SessionID, first.ID, first.Fence, uuid()); !errors.Is(err, ErrReleased) {
		t.Fatalf("a late end_session with the first claim's token: %v", err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and closed_at is null`, second.Claim.ID); n != 1 {
		t.Fatal("the late request touched the current claim")
	}
	time.Sleep(2200 * time.Millisecond) // the second claim's lease runs out
	if err := w.svc.EndSession(ctx, a, first.SessionID, second.Claim.ID, second.Claim.Fence, uuid()); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and closed_at is null`, second.Claim.ID); n != 1 {
		t.Fatal("an expired claim was closed by end_session; it is the release sweep's")
	}
	if n := w.count(`select count(*) from sessions where id = $1::uuid and state = 'ended'`, first.SessionID); n != 1 {
		t.Fatal("the session did not end")
	}
}

// Concurrent repeats of one request id, for every call, all get the first call's answer.
func TestConcurrentRepeatsGetTheSameAnswer(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	for n := 1; n <= 3; n++ {
		w.issue(n, "Todo", old, n)
	}
	ctx := context.Background()
	repeat := func(name string, call func() error) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() { defer wg.Done(); errs <- call() }()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("%s: a repeat answered %v", name, err)
			}
		}
	}
	c := w.claim(a).Claim
	rel := uuid()
	repeat("release", func() error { return w.svc.Release(ctx, a, c.ID, c.Fence, rel, "") })
	req := uuid()
	repeat("claim_next with a session", func() error { _, err := w.svc.ClaimNext(ctx, a, c.SessionID, req); return err })
	if n := w.count(`select count(*) from claims where session_id = $1::uuid and closed_at is null`, c.SessionID); n != 1 {
		t.Fatalf("%d open claims for the session", n)
	}
	var cur Claim
	next, _ := w.svc.ClaimNext(ctx, a, c.SessionID, req)
	cur = *next.Claim
	end := uuid()
	repeat("end_session", func() error { return w.svc.EndSession(ctx, a, c.SessionID, cur.ID, cur.Fence, end) })
}

// Two owner labels mean nobody's: not even the agent named in one of them claims it.
func TestTwoOwnersIsNobodys(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1, "owner:"+a, "owner:me")
	w.issue(2, "Todo", old, 2, "owner:"+a, "owner:codex")
	if c := w.claim(a).Claim; c != nil {
		t.Fatalf("claimed #%d, which has two owners", c.Issue)
	}
}

// More eligible issues than a page, and as many callers: every issue is claimed, none of the
// callers is told "nothing eligible" while one is left.
func TestMoreThanAPageUnderContention(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	const n = 60
	for i := 1; i <= n; i++ {
		w.issue(i, "Todo", old, i)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	nothing := 0
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next, err := w.svc.ClaimNext(context.Background(), a, "", uuid())
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			} else if next.Claim == nil {
				nothing++
			}
		}()
	}
	wg.Wait()
	if got := w.count(`select count(*) from claims where repo = $1 and closed_at is null`, w.repo); got != n || nothing != 0 {
		t.Fatalf("%d of %d claimed, %d told nothing eligible", got, n, nothing)
	}
}

// A heartbeat extends the lease (by database time) and marks the session seen: the claim lives
// past its first deadline.
func TestHeartbeatExtendsTheLease(t *testing.T) {
	w := newWorld(t)
	w.svc.Lease = 2 * time.Second
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	c := w.claim(a).Claim
	ctx := context.Background()
	for range 3 { // 3 × 1.2 s = 3.6 s, well past the first 2 s deadline
		time.Sleep(1200 * time.Millisecond)
		if _, err := w.svc.Heartbeat(ctx, a, c.ID, c.Fence); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and lease_until > now() + interval '1 second'`, c.ID); n != 1 {
		t.Fatal("the lease was not extended")
	}
	if n := w.count(`select count(*) from sessions where id = $1::uuid and last_seen_at > now() - interval '1 second'`, c.SessionID); n != 1 {
		t.Fatal("the session was not marked seen")
	}
}

// The connection is lost while COMMIT reaches the server (it committed): the retry with the same
// request id returns the same claim, and nothing is done twice (DESIGN §2, §5).
func TestLostCommitClaimsOnce(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	appURL := os.Getenv("TEST_DATABASE_URL")
	p := faultproxy.New(t, faultproxy.Upstream(t, appURL))
	viaProxy, err := store.Open(context.Background(), p.URL(t, appURL))
	if err != nil {
		t.Fatal(err)
	}
	defer viaProxy.Close()
	svc := *w.svc
	svc.Store = viaProxy
	p.CutAfterCommit.Store(true)
	next, err := svc.ClaimNext(context.Background(), a, "", uuid())
	if err != nil || next.Claim == nil {
		t.Fatalf("claim through a lost COMMIT: %+v %v", next, err)
	}
	if !p.CommitSeen.Load() || p.Cuts.Load() != 1 {
		t.Fatal("the fault was not injected")
	}
	if n := w.count(`select count(*) from claims where repo = $1`, w.repo); n != 1 {
		t.Fatalf("%d claims after a lost COMMIT", n)
	}
	if n := w.count(`select count(*) from outbox where order_key like $1 || '#%' and kind = 'comment'`, w.repo); n != 1 {
		t.Fatalf("%d claim comments enqueued", n)
	}
	p.CutAfterCommit.Store(true)
	if err := svc.Release(context.Background(), a, next.Claim.ID, next.Claim.Fence, uuid(), ""); err != nil {
		t.Fatalf("release through a lost COMMIT: %v", err)
	}
	if n := w.count(`select count(*) from outbox where order_key like $1 || '#%' and kind = 'comment'`, w.repo); n != 2 {
		t.Fatalf("%d comments after claim and release", n)
	}
}

// A call that finds nothing keeps no session it registered for itself; an idle session the owner
// started is reused, not piled up.
func TestSessionsDoNotPileUp(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	for range 3 {
		next := w.claim(a)
		if next.Claim != nil || next.SessionID != "" {
			t.Fatalf("on an empty board: %+v", next)
		}
	}
	if n := w.count(`select count(*) from sessions where agent = $1`, a); n != 0 {
		t.Fatalf("%d sessions after three calls that found nothing", n)
	}
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	first := w.claim(a)
	if err := w.svc.Release(context.Background(), a, first.Claim.ID, first.Claim.Fence, uuid(), ""); err != nil {
		t.Fatal(err)
	}
	second := w.claim(a) // no session id: the idle one is reused
	if second.Claim == nil || second.SessionID != first.SessionID {
		t.Fatalf("second call: %+v, first session %s", second, first.SessionID)
	}
	if n := w.count(`select count(*) from sessions where agent = $1`, a); n != 1 {
		t.Fatalf("%d sessions, want 1", n)
	}
}

// After a release the grace starts again, for everyone; and the agent's own label, still on its
// way off, is not an assignment to it.
func TestReleaseRestartsTheGrace(t *testing.T) {
	w := newWorld(t)
	a, b := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 1)
	c := w.claim(a).Claim
	if err := w.svc.Release(context.Background(), a, c.ID, c.Fence, uuid(), ""); err != nil {
		t.Fatal(err)
	}
	if got := w.claim(b).Claim; got != nil {
		t.Fatalf("b took #%d right after a released it", got.Issue)
	}
	// The mirror still shows a's label (the removal is in the outbox): not a's assignment.
	w.exec(`update issues set labels = array['owner:' || $2] where repo = $1 and number = 1`, w.repo, a)
	if got := w.claim(a).Claim; got != nil {
		t.Fatalf("a took #%d back on its own lagging label", got.Issue)
	}
	// The owner assigns it to b: b may take it at once.
	w.exec(`update issues set labels = array['owner:' || $2] where repo = $1 and number = 1`, w.repo, b)
	if got := w.claim(b).Claim; got == nil || got.Issue != 1 {
		t.Fatalf("b's assignment: %+v", got)
	}
}

// The fence decides within one agent too: one claim's id with another claim's fence is refused.
func TestFenceWithinOneAgent(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	x, y := w.claim(a).Claim, w.claim(a).Claim
	ctx := context.Background()
	if _, err := w.svc.Heartbeat(ctx, a, x.ID, y.Fence); !errors.Is(err, ErrReleased) {
		t.Errorf("x's id with y's fence: %v", err)
	}
	if err := w.svc.Release(ctx, a, y.ID, x.Fence, uuid(), ""); !errors.Is(err, ErrReleased) {
		t.Errorf("y's id with x's fence: %v", err)
	}
	if n := w.count(`select count(*) from claims where repo = $1 and closed_at is null`, w.repo); n != 2 {
		t.Fatalf("%d open claims, want both", n)
	}
}

// Only the configured board's items are eligible; `urgent` orders but does not skip the grace.
func TestBoardAndUrgentGrace(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.exec(`update board_items set board = 'someone-else/9' where repo = $1 and number = 1`, w.repo)
	w.issue(2, "Todo", 10*time.Minute, 2, "urgent")
	defer w.exec(`delete from board_items where board = 'someone-else/9' and repo = $1`, w.repo)
	if got := w.claim(a).Claim; got != nil {
		t.Fatalf("claimed #%d: another board's item, or urgent in its grace", got.Issue)
	}
}

// Mutation target: replace pg_try_advisory_xact_lock with a blocking acquisition, or
// ignore its false result. A PR handler holding the first candidate must not block claim_next.
func TestClaimNextSkipsIssueLockedByPRHandler(t *testing.T) {
	w := newWorld(t)
	a := w.agent("codex")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockIssue(ctx, tx, w.repo, 1); err != nil {
			return err
		}
		next, err := w.svc.ClaimNext(ctx, a, "", uuid())
		if err != nil {
			return err
		}
		if next.Claim == nil || next.Claim.Issue != 2 {
			t.Errorf("busy candidate should be skipped, got %+v", next)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("claim_next waited on a PR handler: %v", err)
	}
}

// A claim in review ended by the owner's edit takes its review round's `changes-requested` with
// it; one still working does not.
func TestOwnerEditCloseOfAReviewClaim(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	review, working := w.claim(a).Claim, w.claim(a).Claim
	w.exec(`update claims set state = 'review', lease_until = null, changes_requested = true where id = $1::uuid`, review.ID)
	labelRows := func(n int) int {
		return w.count(`select count(*) from outbox where order_key = $1 || '#' || $2::text and field = 'label:changes-requested'`, w.repo, n)
	}
	for _, c := range []*Claim{review, working} {
		if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return w.svc.CloseForOwnerEdit(ctx, tx, c.ID, "owner took it")
		}); err != nil {
			t.Fatal(err)
		}
	}
	if labelRows(review.Issue) != 1 || labelRows(working.Issue) != 0 {
		t.Fatalf("label rows: review claim %d (want 1), working claim %d (want 0)", labelRows(review.Issue), labelRows(working.Issue))
	}
	if w.count(`select count(*) from claims where id = $1::uuid and changes_requested`, review.ID) != 0 {
		t.Fatal("the closed claim keeps its changes-requested flag")
	}
}

// With Fresh set, work comes only from a repository whose mirror was polled lately: after an
// outage the mirror may still show issues the owner has closed or taken since.
func TestStaleMirrorHandsOutNoWork(t *testing.T) {
	w := newWorld(t)
	t.Cleanup(func() { w.exec(`delete from cursors where repo = $1`, w.repo) })
	w.svc.Fresh = 90 * time.Second
	w.issue(1, "Todo", old, 1)
	agent := w.agent("claude")
	if next := w.claim(agent); next.Claim != nil {
		t.Fatalf("no poll yet, but %+v", next.Claim)
	}
	for _, stream := range []string{"issues", "comments", "pulls"} {
		w.exec(`insert into cursors (repo, stream, updated_at) values ($1, $2, now() - interval '10 minutes')`, w.repo, stream)
	}
	if next := w.claim(agent); next.Claim != nil {
		t.Fatalf("polled 10 minutes ago, but %+v", next.Claim)
	}
	w.exec(`update cursors set updated_at = now() where repo = $1 and stream <> 'pulls'`, w.repo)
	if next := w.claim(agent); next.Claim != nil {
		t.Fatalf("one stream still stale, but %+v", next.Claim)
	}
	w.exec(`update cursors set updated_at = now() where repo = $1`, w.repo)
	if next := w.claim(agent); next.Claim == nil || next.Claim.Issue != 1 {
		t.Fatalf("fresh mirror: %+v", next)
	}
}

// Inside a write scope with a label, only the issues carrying it are handed out.
func TestClaimsStayInsideTheWriteScope(t *testing.T) {
	w := newWorld(t)
	w.svc.Store = w.s.WithSession(store.Session{Deployment: "test",
		WriteScope: `[{"repository": "` + w.repo + `", "only_label": "e2e-test"}]`})
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2, "e2e-test")
	if next := w.claim(w.agent("claude")); next.Claim == nil || next.Claim.Issue != 2 {
		t.Fatalf("want the test issue #2, got %+v", next)
	}
	if next := w.claim(w.agent("claude")); next.Claim != nil {
		t.Fatalf("an issue outside the scope was handed out: %+v", next.Claim)
	}
}

// A candidate is checked again, with every rule, once it is locked: a change the poller makes
// between the read and the claim (here the Status leaves Todo) is seen.
func TestCandidateIsCheckedAgainUnderLock(t *testing.T) {
	w := newWorld(t)
	w.issue(1, "Todo", old, 1)
	w.svc.beforeRecheck = func() {
		fields := `{"Status": {"Name": "Backlog", "UpdatedAt": "2020-01-01T00:00:00Z"}}`
		w.exec(`update board_items set fields = $1 where board = $2 and repo = $3 and number = 1`, fields, w.svc.boardKey(), w.repo)
	}
	if next := w.claim(w.agent("claude")); next.Claim != nil {
		t.Fatalf("claimed an issue that had left Todo: %+v", next.Claim)
	}
}

// A claim paused for urgent work: its session's calls are refused (heartbeat, release), and
// the session's end_session ends the session but leaves the claim open for the dispatcher.
func TestPausedClaimRefusesItsSession(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", old, 1)
	ctx := context.Background()
	c := w.claim(a).Claim
	w.exec(`update claims set paused_at = now() where id = $1::uuid`, c.ID)
	if _, err := w.svc.Heartbeat(ctx, a, c.ID, c.Fence); !errors.Is(err, ErrReleased) {
		t.Fatalf("heartbeat: %v", err)
	}
	if err := w.svc.Release(ctx, a, c.ID, c.Fence, uuid(), "x"); !errors.Is(err, ErrReleased) {
		t.Fatalf("release: %v", err)
	}
	if err := w.svc.EndSession(ctx, a, c.SessionID, "", 0, uuid()); err != nil {
		t.Fatalf("end_session: %v", err)
	}
	if n := w.count(`select count(*) from claims where id = $1::uuid and closed_at is null`, c.ID); n != 1 {
		t.Fatal("the paused claim was released")
	}
}

// An issue moved to Todo with the owner's approval (/ready, submit_task's ready) is claimed
// at once, once its Status write is delivered and every write of the issue is; one moved to
// Todo otherwise still waits for the grace, and so does one moved again by hand after the mark;
// a mark older than the last release does not skip the grace after it.
func TestReadySkipsTheGrace(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	w.issue(1, "Todo", time.Minute, 1) // moved a minute ago, by hand
	if got := w.claim(a).Claim; got != nil {
		t.Fatalf("took #%d within the grace", got.Issue)
	}
	w.issue(2, "Todo", 0, 2) // moved by /ready: the board shows it just after the mark
	key := "field:" + w.repo + "#2:board:Status:1"
	w.exec(`insert into outbox (order_key, idem_key, kind, field, payload, state) values ($1 || '#2', $2, 'board_field', 'board:Status', '{}', 'pending')`, w.repo, key)
	w.exec(`insert into ready_marks (repo, issue, via, ref, at, outbox_key) values ($1, 2, 'ready-command', '', now() - interval '5 seconds', $2)`, w.repo, key)
	t.Cleanup(func() { w.exec(`delete from ready_marks where repo = $1`, w.repo) })
	if got := w.claim(a).Claim; got != nil {
		t.Fatalf("took #%d before its Status write was delivered", got.Issue)
	}
	w.exec(`update outbox set state = 'done', done_at = now() where idem_key = $1`, key)
	// Another write of the issue still on its way (a label): not yet.
	w.exec(`insert into outbox (order_key, idem_key, kind, payload) values ($1 || '#2', $1 || '-label', 'label', '{}')`, w.repo)
	if got := w.claim(a).Claim; got != nil {
		t.Fatalf("took #%d before all its writes were delivered", got.Issue)
	}
	w.exec(`update outbox set state = 'done', done_at = now() where idem_key = $1 || '-label'`, w.repo)
	c := w.claim(a).Claim
	if c == nil || c.Issue != 2 {
		t.Fatalf("the ready issue not taken at once: %+v", c)
	}
	if err := w.svc.Release(context.Background(), a, c.ID, c.Fence, uuid(), ""); err != nil {
		t.Fatal(err)
	}
	if got := w.claim(w.agent("codex")).Claim; got != nil {
		t.Fatalf("took #%d right after a release, on an older mark", got.Issue)
	}
	// A move by hand well after the approved one: the mark does not count for it.
	w.issue(3, "Todo", 0, 3)
	key3 := "field:" + w.repo + "#3:board:Status:1"
	w.exec(`insert into outbox (order_key, idem_key, kind, field, payload, state, done_at)
		values ($1 || '#3', $2, 'board_field', 'board:Status', '{}', 'done', now() - interval '1 hour')`, w.repo, key3)
	w.exec(`insert into ready_marks (repo, issue, via, ref, at, outbox_key) values ($1, 3, 'ready-command', '', now() - interval '61 minutes', $2)`, w.repo, key3)
	if got := w.claim(w.agent("codex")).Claim; got != nil {
		t.Fatalf("took #%d moved by hand after its mark", got.Issue)
	}
	// A Status write overtaken before it was sent, or an open blocker: no approval counts.
	w.issue(4, "Todo", 0, 4)
	w.issue(5, "Todo", 0, 5)
	w.issue(6, "Backlog", old, 6) // blocker, open
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue) values ($1, 5, $1, 6)`, w.repo)
	t.Cleanup(func() { w.exec(`delete from dependencies where repo = $1`, w.repo) })
	for n, result := range map[int]string{4: `{"superseded": true}`, 5: `{}`} {
		k := fmt.Sprintf("field:%s#%d:board:Status:1", w.repo, n)
		w.exec(`insert into outbox (order_key, idem_key, kind, field, payload, state, done_at, result)
			values ($1 || '#' || $3::text, $2, 'board_field', 'board:Status', '{}', 'done', now(), $4::jsonb)`, w.repo, k, n, result)
		w.exec(`insert into ready_marks (repo, issue, via, ref, at, outbox_key) values ($1, $3, 'ready-command', '', now() - interval '5 seconds', $2)`, w.repo, k, n)
	}
	if got := w.claim(w.agent("codex")).Claim; got != nil {
		t.Fatalf("took #%d: superseded, or blocked", got.Issue)
	}
}

// One refactor issue of the weekly sweep in progress per repository: while one is claimed,
// another waits; other work does not.
func TestOneSweepRefactorAtATime(t *testing.T) {
	w := newWorld(t)
	a, b := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 1)
	w.issue(2, "Todo", old, 2)
	w.issue(3, "Todo", old, 3)
	w.exec(`update issues set body = 'Refactor sweep fingerprint: ' || number where repo = $1 and number in (1, 2)`, w.repo)
	if c := w.claim(a).Claim; c == nil || c.Issue != 1 {
		t.Fatalf("first: %+v", c)
	}
	if c := w.claim(b).Claim; c == nil || c.Issue != 3 {
		t.Fatalf("a second refactor beside the first, or nothing: %+v", c)
	}
}

// In a public repository a claim's label is the neutral one, which takes the place of an
// assigned agent's own; the release takes it off. Comments name no agent.
func TestClaimAndReleaseInAPublicRepository(t *testing.T) {
	w := newWorld(t)
	w.svc.Public = func(repo string) bool { return repo == w.repo }
	a := w.agent("claude")
	w.issue(7, "Todo", old, 1, "owner:"+a) // assigned to a by the owner
	c := w.claim(a).Claim
	if err := w.svc.Release(context.Background(), a, c.ID, c.Fence, uuid(), "too big"); err != nil {
		t.Fatal(err)
	}
	var kinds []string
	err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select kind || ':' || coalesce(payload->'args'->>'value', payload->'args'->>'option_name',
			payload->'args'->>'body', payload->'args'->>'name', '') || ':' || coalesce(payload->'args'->>'present', '')
			  from outbox where order_key = $1 || '#7' and kind in ('label', 'comment') order by id`, w.repo)
		if err != nil {
			return err
		}
		kinds, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint([]string{"label:owner:agent:true", "comment:Claimed: work on this issue has started.:",
		"label:owner:" + a + ":false", "label:owner:agent:false", "comment:Released by the agent: too big:"})
	if fmt.Sprint(kinds) != want {
		t.Fatalf("outbox\n got %v\nwant %v", kinds, want)
	}
	if w.svc.PublicOwnerLabel = "owner:bot"; w.svc.OwnerLabel(w.repo, a) != "owner:bot" || w.svc.OwnerLabel("acme/other", a) != "owner:"+a {
		t.Fatal("OwnerLabel")
	}
}

// The neutral label of public claims is nobody's: an issue left with it alone is open to any
// agent after the grace, and beside an /assign label it does not hide that assignment.
func TestNeutralOwnerLabelIsNobodys(t *testing.T) {
	w := newWorld(t)
	w.svc.Public = func(repo string) bool { return repo == w.repo }
	a, b := w.agent("claude"), w.agent("codex")
	w.issue(1, "Todo", old, 2, "owner:agent")             // left behind: anyone's
	w.issue(2, "Todo", old, 5, "owner:agent", "owner:"+b) // b's own, beside a leftover
	w.issue(3, "Todo", time.Minute, 1, "owner:agent")     // in grace: never
	if c := w.claim(a).Claim; c == nil || c.Issue != 1 {
		t.Fatalf("a got %+v, want #1", c)
	}
	if c := w.claim(a).Claim; c != nil {
		t.Fatalf("a got %+v, want nothing (#2 is b's, #3 in grace)", c)
	}
	if c := w.claim(b).Claim; c == nil || c.Issue != 2 {
		t.Fatalf("b got %+v, want its own #2", c)
	}
}

// An issue made by hand is held to the form: never Size L, never while it waits for a maintainer
// (needs-template, possible-duplicate), and its body's own "Who" and "Blocked by" answers count.
// An issue made through intake is held to "Who" by its label only; its text's "Blocked by" counts.
func TestHandMadeIssuesFollowTheForm(t *testing.T) {
	w := newWorld(t)
	a := w.agent("claude")
	body := func(n int, b string) {
		w.exec(`update issues set body = $3 where repo = $1 and number = $2`, w.repo, n, b)
	}
	free := func(n int) {
		w.issue(n, "Done", old, n)
		w.exec(`update issues set state = 'closed' where repo = $1 and number = $2`, w.repo, n)
	}
	w.issue(1, "Todo", old, 1)
	w.exec(`update board_items set fields = jsonb_set(fields, '{Size}', '{"Name": "L"}') where repo = $1 and number = 1`, w.repo)
	w.issue(2, "Todo", old, 2, "needs-template")
	w.issue(3, "Todo", old, 3, "possible-duplicate")
	w.issue(4, "Todo", old, 4)
	body(4, "### Goal\n\nx\n\n### Who\n\nHuman only\n") // in any case
	w.issue(5, "Todo", old, 5)
	body(5, "### Blocked by\n\n#20, acme/elsewhere#3\n") // #20 open, the other not mirrored
	w.issue(20, "Backlog", old, 20)
	w.issue(6, "Todo", old, 6)
	body(6, "### Blocked by\r\n\r\n#21 \r\n") // closed; CRLF
	free(21)
	w.issue(8, "Todo", old, 8)
	body(8, "### Blocked by\n\nacme/elsewhere#3\n") // not in the mirror: held
	w.issue(9, "Todo", old, 9)
	body(9, "### Blocked by\n\nhttps://github.com/"+w.repo+"/issues/20\n") // a link to the open #20
	w.issue(10, "Todo", old, 10)
	body(10, "### Blocked by\n\nacme/elsewhere#4\n") // not mirrored, but the blocker sweep saw it closed
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue, blocker_state) values ($1, 100, 'acme/elsewhere', 4, 'closed')`, w.repo)
	w.issue(11, "Todo", old, 11)
	body(11, "### Blocked by\n\n#11, #9999999999\n") // itself, and a number too long to be one: nothing
	w.issue(12, "Todo", old, 12)
	body(12, "### Who\n\nhuman only\n\n### Who\n\n_No response_\n") // the last heading's answer counts
	w.issue(13, "Todo", old, 13)
	body(13, "### Who\n\nhuman only\n\n### Blocked by\n\n#21\n") // made through intake: "Who" is not read
	req := uuid()
	w.exec(`insert into outbox (order_key, idem_key, kind, payload) values ($1 || '#13', $1 || '-intake-13', 'issue', '{}')`, w.repo)
	w.exec(`insert into requests (request_id, agent, method, result) values ($1::uuid, 'x', 'submit_task', '{}')`, req)
	w.exec(`insert into intake (request_id, repo, task, creation_key, issue_number, followups_enqueued)
		values ($2::uuid, $1, '{}', $1 || '-intake-13', 13, true)`, w.repo, req)
	w.issue(14, "Todo", old, 14)
	body(14, "### Who\n\n### Who\n\nhuman only\n") // an empty section does not hide the next
	w.issue(15, "Todo", old, 15)
	body(15, "### Blocked by\n\nacme/elsewhere#6\n") // seen closed once, open since: the newer counts
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue, blocker_state, blocker_updated_at) values
		($1, 101, 'acme/elsewhere', 6, 'closed', now() - interval '1 day'), ($1, 102, 'acme/elsewhere', 6, 'open', now())`, w.repo)
	t.Cleanup(func() { // before the world's own cleanup: the intake row holds its outbox row
		w.exec(`delete from intake where repo = $1`, w.repo)
		w.exec(`delete from dependencies where repo = $1`, w.repo)
	})
	w.issue(16, "Todo", old, 16)
	body(16, "### Who\n\nhuman only\n\n### Blocked by\n\n#20\n\n### Who\n### Blocked by\n### Goal\n\nx\n") // the last, empty sections count
	w.issue(17, "Todo", old, 17)
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue) values ($1, 17, $1, 20)`, w.repo) // a link, no label yet
	w.issue(18, "Todo", old, 18)
	body(18, "### Blocked by\n\n"+strings.ToUpper(w.repo)+"#21\n") // closed; a repository in any case
	w.issue(7, "Todo", old, 7)
	body(7, "An example: ### Who human only\n\n### Who\n\nagents may take it\n\n### Blocked by\n\nnone\n")
	var got []int
	for range 10 {
		if c := w.claim(a).Claim; c != nil {
			got = append(got, c.Issue)
		}
	}
	if fmt.Sprint(got) != "[6 7 10 11 12 13 16 18]" {
		t.Fatalf("claimed %v, want [6 7 10 11 12 13 16 18]", got)
	}
}
