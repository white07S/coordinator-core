package ceiling

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

func TestTokens(t *testing.T) {
	s := Session{Input: 100, Output: 50, CacheWrite: 30, CacheRead: 1000}
	if s.Tokens() != 280 {
		t.Fatal(s.Tokens())
	}
}

// writeSession writes a session file: what it spent in each worktree (input tokens), first at.
func writeSession(t *testing.T, dir, tool, id string, trees map[string]int64, firstAt time.Time) {
	t.Helper()
	wt := map[string]any{}
	var total int64
	for tree, n := range trees {
		wt[tree] = map[string]any{"input": n, "output": 0, "cache_write": 0, "cache_read": 0, "first_at": firstAt.Unix()}
		total += n
	}
	b, _ := json.Marshal(map[string]any{"schema_version": 1, "tool": tool, "session_id": id, "cwd": "/home/me/" + tool,
		"tokens": map[string]int64{"input": total}, "worktrees": wt, "updated_at": time.Now().Unix()})
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions", tool+"-"+id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDirReadsSessions(t *testing.T) {
	d := t.TempDir()
	b, _ := json.Marshal(map[string]any{"schema_version": 1, "tool": "claude", "session_id": "a", "cwd": "/w", "updated_at": 1795700000,
		"tokens":    map[string]int64{"input": 1, "output": 2, "cache_write": 3, "cache_read": 40},
		"worktrees": map[string]any{"x-1": map[string]any{"input": 1, "output": 2, "cache_write": 3, "cache_read": 40, "first_at": 1795690000}}})
	if err := os.MkdirAll(filepath.Join(d, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "sessions", "claude-a.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"codex-bad.json":   `{"schema_version":2,"tool":"codex","session_id":"b","cwd":"/w/x-1","updated_at":1}`,
		"codex-neg.json":   `{"schema_version":1,"tool":"codex","session_id":"c","cwd":"/w/x-1","updated_at":1,"tokens":{"input":-1}}`,
		"other-tool.json":  `{"schema_version":1,"tool":"gemini","session_id":"d","cwd":"/w/x-1","updated_at":1}`,
		"not-json.json":    `{`,
		"codex-nocwd.json": `{"schema_version":1,"tool":"codex","session_id":"e","updated_at":1}`,
	} {
		if err := os.WriteFile(filepath.Join(d, "sessions", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ss, err := (Dir{Path: d}).Sessions(context.Background())
	if err != nil || len(ss) != 1 {
		t.Fatalf("%v %+v", err, ss)
	}
	if s := ss[0]; s.Key() != "claude-a" || s.Worktrees["x-1"].Tokens() != 10 || s.Worktrees["x-1"].FirstAt.Unix() != 1795690000 ||
		s.Tokens() != 10 || s.UpdatedAt.Unix() != 1795700000 {
		t.Fatalf("%+v", s)
	}
	if _, err := (Dir{Path: filepath.Join(d, "absent")}).Sessions(context.Background()); err == nil {
		t.Fatal("a missing folder must be an error")
	}
}

// pulls is a fake PullFinder: the open pull requests by branch, or an error.
type pulls struct {
	open map[string]int
	err  error
}

func (p *pulls) OpenPullsFromBranch(_ context.Context, _ github.Repo, branch string) ([]github.Pull, error) {
	if p.err != nil {
		return nil, p.err
	}
	if n, ok := p.open[branch]; ok {
		return []github.Pull{{Number: n, State: "open", Body: fmt.Sprintf("Closes #%d", n%1000)}}, nil
	}
	return nil, nil
}

// world is one test's claims on this package's own schema.
type world struct {
	t     *testing.T
	s     *store.Store
	svc   *claims.Service
	repo  string // owner/<name>
	name  string
	usage string // the usage folder
	pulls *pulls
	watch *Watch
}

func newWorld(t *testing.T) *world {
	t.Helper()
	s := storetest.OpenSchema(t, "test_ceiling")
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := fmt.Sprintf("repo%x", b)
	svc := &claims.Service{Store: s, Board: board.IDs{Login: "b" + name, Number: 1, ProjectID: "PVT_test",
		Status: board.Field{ID: "F_Status", Options: map[string]string{"Todo": "O_Todo", "In Progress": "O_IP"}}}}
	w := &world{t: t, s: s, svc: svc, repo: "t/" + name, name: name, usage: t.TempDir(), pulls: &pulls{open: map[string]int{}}}
	w.exec(`insert into leader (name) values ($1)`, name)
	lease := leader.New(s, name, time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); !ok || err != nil {
		t.Fatalf("lease: %v %v", ok, err)
	}
	w.watch = &Watch{Store: s, Claims: svc, Lease: lease, GitHub: w.pulls, Source: Dir{Path: w.usage},
		Limits: Limits{BySize: map[string]int64{"S": 1000, "M": 5000}, Default: 3000, Grace: 15 * time.Minute, Hard: 1.5}}
	return w
}
func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) query(sql string, dest []any, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest...)
	}); err != nil {
		w.t.Fatal(err)
	}
}

// claim makes issue n (with a size, "" for none) and a working claim on it by a new agent of the
// provider, opened `since` ago; it returns the claim's id and fence.
func (w *world) claim(n int, size, provider string, since time.Duration) (string, int64, string) {
	w.t.Helper()
	agent := fmt.Sprintf("%s-%d-%d", w.name, n, time.Now().UnixNano()%100000)
	w.exec(`insert into agents (name, provider, token_hash) values ($1, $2, $3)`, agent, provider, []byte(agent))
	w.exec(`insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, $2::int, $2::int, 'I_' || $1 || $2::text, 'x', '', 'open', '{}', false, now(), now())
		on conflict do nothing`, w.repo, n)
	fields := map[string]any{"Status": map[string]any{"Name": "In Progress"}}
	if size != "" {
		fields["Size"] = map[string]any{"Name": size}
	}
	fb, _ := json.Marshal(fields)
	w.exec(`insert into board_items (board, item_id, repo, number, fields, position, updated_at)
		values ($1, 'PVTI_' || $2 || $3::text, $2, $3::int, $4, 1, now()) on conflict do nothing`, w.svc.BoardKey(), w.repo, n, string(fb))
	var id string
	var fence int64
	w.query(`with ses as (insert into sessions (agent, provider, started_by, state) values ($1, $2, 'owner', 'running') returning id)
		insert into claims (repo, issue, agent, session_id, state, lease_until, opened_at, branch)
		select $3, $4, $1, id, 'working', now() + interval '15 minutes', now() - make_interval(secs => $5), $6 from ses
		returning id::text, fence`, []any{&id, &fence}, agent, provider, w.repo, n, since.Seconds(), fmt.Sprintf("%d-branch", n))
	return id, fence, agent
}

// session writes what a tool session spent in issue n's worktree; it began there long ago (before
// any claim) unless began says otherwise.
func (w *world) session(tool, id string, n int, tokens int64, began ...time.Time) {
	first := time.Now().Add(-48 * time.Hour)
	if len(began) > 0 {
		first = began[0]
	}
	writeSession(w.t, w.usage, tool, id, map[string]int64{fmt.Sprintf("%s-%d", w.name, n): tokens}, first)
}

func (w *world) round() {
	w.t.Helper()
	if err := w.watch.Round(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) state(id string) (tokens int64, wrapUp bool, closed string) {
	w.t.Helper()
	var tk *int64
	var wu *time.Time
	var reason *string
	w.query(`select tokens, wrap_up_at, close_reason from claims where id = $1::uuid`, []any{&tk, &wu, &reason}, id)
	if tk != nil {
		tokens = *tk
	}
	if reason != nil {
		closed = *reason
	}
	return tokens, wu != nil, closed
}

func (w *world) comments(n int) []string {
	w.t.Helper()
	var out []string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select payload->'args'->>'body' from outbox where payload->>'repo' = $1
			and (payload->>'issue')::int = $2 and kind = 'comment' order by id`, w.repo, n)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b string
			if err := rows.Scan(&b); err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

// A claim is charged what its sessions used since it first saw them; at its ceiling it is told
// to wrap up once (a comment, the heartbeat, a deadline not restarted), and after the grace it is
// stopped, the session ended, with a comment naming its branch.
func TestCeilingWrapUpThenStop(t *testing.T) {
	w := newWorld(t)
	id, fence, agent := w.claim(1, "S", "claude", time.Hour)
	w.session("claude", "a", 1, 900_000) // a long session: what it used before is not this claim's
	w.session("codex", "c", 1, 999_999)  // another provider's
	w.round()
	if tokens, wrap, closed := w.state(id); tokens != 0 || wrap || closed != "" {
		t.Fatalf("first sight: %d %v %q", tokens, wrap, closed)
	}
	w.session("claude", "a", 1, 900_400)
	w.session("claude", "b", 1, 300) // a second session of the claim
	w.round()
	w.session("claude", "b", 1, 350)
	w.round()
	if tokens, wrap, _ := w.state(id); tokens != 450 || wrap {
		t.Fatalf("under: %d %v", tokens, wrap)
	}
	if b, err := w.svc.Heartbeat(context.Background(), agent, id, fence); err != nil || b.WrapUp != "" {
		t.Fatalf("heartbeat under: %+v %v", b, err)
	}
	w.session("claude", "a", 1, 901_100)
	w.round()
	var first, second time.Time
	w.query(`select wrap_up_at from claims where id = $1::uuid`, []any{&first}, id)
	w.round()
	w.query(`select wrap_up_at from claims where id = $1::uuid`, []any{&second}, id)
	if tokens, wrap, closed := w.state(id); tokens != 1150 || !wrap || closed != "" || !second.Equal(first) {
		t.Fatalf("at the ceiling: %d %v %q; wrap-up %s then %s", tokens, wrap, closed, first, second)
	}
	if c := w.comments(1); len(c) != 1 || !strings.Contains(c[0], "0.00115M of the 0.001M weighted tokens for size S") ||
		!strings.Contains(c[0], "stopped in 15 minutes") {
		t.Fatalf("comments %q", c)
	}
	if b, err := w.svc.Heartbeat(context.Background(), agent, id, fence); err != nil || !strings.Contains(b.WrapUp, "wrap up now") {
		t.Fatalf("heartbeat at the ceiling: %+v %v", b, err)
	}
	w.exec(`update claims set wrap_up_at = now() - interval '21 minutes' where id = $1::uuid`, id)
	w.round()
	if _, _, closed := w.state(id); closed != "token ceiling" {
		t.Fatalf("after the grace: %q", closed)
	}
	var sessionState string
	w.query(`select s.state from sessions s join claims c on c.session_id = s.id where c.id = $1::uuid`, []any{&sessionState}, id)
	if c := w.comments(1); sessionState != "ended" || len(c) != 2 || !strings.Contains(c[1], "Stopped at the token ceiling") ||
		!strings.Contains(c[1], "`1-branch`") {
		t.Fatalf("session %s, comments %q", sessionState, c)
	}
	if _, err := w.svc.Heartbeat(context.Background(), agent, id, fence); err == nil {
		t.Fatal("the stopped claim's heartbeat was accepted")
	}
	// The next claim of the issue is not charged the stopped session's total.
	next, _, _ := w.claim(1, "S", "claude", 0)
	w.session("claude", "a", 1, 901_200)
	w.round()
	if tokens, wrap, closed := w.state(next); tokens != 0 || wrap || closed != "" {
		t.Fatalf("the next claim: %d %v %q", tokens, wrap, closed)
	}
}

// Past hard × the ceiling the claim is stopped at once, wrapped up or not; an issue without a size
// has the default ceiling; claims in review and claims with no sessions are left alone.
func TestCeilingHardDefaultAndLeftAlone(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(2, "", "codex", time.Hour)
	w.session("codex", "a", 2, 0)
	w.round()
	w.session("codex", "a", 2, 4600) // past 1.5 × 3000 in one step
	w.round()
	if _, _, closed := w.state(id); closed != "token ceiling" {
		t.Fatalf("past hard: %q", closed)
	}
	review, _, _ := w.claim(3, "S", "claude", time.Hour)
	w.exec(`update claims set state = 'review', lease_until = null where id = $1::uuid`, review)
	w.session("claude", "r", 3, 0)
	w.round()
	w.session("claude", "r", 3, 99999)
	w.round()
	quiet, _, _ := w.claim(4, "S", "claude", time.Hour)
	w.round()
	for _, c := range []string{review, quiet} {
		if tokens, wrap, closed := w.state(c); tokens != 0 || wrap || closed != "" {
			t.Fatalf("%s: %d %v %q", c, tokens, wrap, closed)
		}
	}
}

// An open pull request (one the mirror may not show yet) keeps the claim; so does any doubt
// about it; a deadline is kept when no readings come; a round that is not the leader's decides
// nothing.
func TestCeilingStopsOnlyWhenSure(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(5, "S", "claude", time.Hour)
	w.session("claude", "a", 5, 0)
	w.round()
	w.session("claude", "a", 5, 1100)
	w.round()
	w.exec(`update claims set wrap_up_at = now() - interval '21 minutes' where id = $1::uuid`, id)
	w.pulls.open["5-branch"] = 1005 // its body says "Closes"
	w.round()
	if _, _, closed := w.state(id); closed != "" {
		t.Fatalf("closed with its pull request open: %q", closed)
	}
	delete(w.pulls.open, "5-branch")
	w.pulls.err = errors.New("GitHub down")
	if err := w.watch.Round(context.Background()); err == nil {
		t.Fatal("the failed check must be reported")
	}
	if _, _, closed := w.state(id); closed != "" {
		t.Fatalf("closed while GitHub could not say: %q", closed)
	}
	w.pulls.err = nil
	if err := os.RemoveAll(filepath.Join(w.usage, "sessions")); err != nil { // no readings any more
		t.Fatal(err)
	}
	other := *w.watch
	other.Lease = leader.New(w.s, w.name+"-other", time.Minute) // never acquired
	if err := other.Round(context.Background()); err == nil {
		t.Fatal("a round without the lease must fail")
	}
	if _, _, closed := w.state(id); closed != "" {
		t.Fatalf("closed by a round that was not the leader's: %q", closed)
	}
	w.round()
	if _, _, closed := w.state(id); closed != "token ceiling" {
		t.Fatalf("the deadline without readings: %q", closed)
	}
}
func TestLimitsCheck(t *testing.T) {
	good := Limits{BySize: map[string]int64{"S": 1}, Default: 1, Grace: time.Minute, Hard: 1.5}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]Limits{
		"zero size":  {BySize: map[string]int64{"S": 0}, Default: 1, Grace: time.Minute, Hard: 1},
		"odd size":   {BySize: map[string]int64{"m": 1}, Default: 1, Grace: time.Minute, Hard: 1},
		"no default": {Grace: time.Minute, Hard: 1},
		"no grace":   {Default: 1, Hard: 1},
		"hard < 1":   {Default: 1, Grace: time.Minute, Hard: 0.5},
	} {
		if l.Check() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Counts only grow: a lower reading (a file read half-written) charges nothing when it recovers.
// A session that began in the worktree after the claim opened is charged from zero, however late
// it is first seen.
func TestCeilingDipsAndLateSight(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(7, "M", "claude", time.Hour)
	w.session("claude", "a", 7, 10_000)
	w.round()
	w.session("claude", "a", 7, 9_600)
	w.round()
	w.session("claude", "a", 7, 10_000)
	w.round()
	if tokens, _, _ := w.state(id); tokens != 0 {
		t.Fatalf("a dip was charged: %d", tokens)
	}
	w.session("claude", "late", 7, 2_000, time.Now().Add(-30*time.Minute)) // began after the claim
	w.round()
	if tokens, _, _ := w.state(id); tokens != 2_000 {
		t.Fatalf("a late-seen session: %d", tokens)
	}
}

// A pull request from the branch that does not close the issue does not keep the claim.
func TestCeilingPullMustCloseTheIssue(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(8, "S", "claude", time.Hour)
	w.session("claude", "a", 8, 0)
	w.round()
	w.session("claude", "a", 8, 1100)
	w.round()
	w.exec(`update claims set wrap_up_at = now() - interval '21 minutes' where id = $1::uuid`, id)
	w.pulls.open["8-branch"] = 1077 // its body says "Closes"
	w.round()
	if _, _, closed := w.state(id); closed != "token ceiling" {
		t.Fatalf("kept by a PR that does not close it: %q", closed)
	}
}

// A fix round (a claim in review with a fix under way) has the size's ceiling of its own,
// counted from the claim's tokens when it began: at it the fix session is ended with a comment,
// and the claim stays in review.
func TestCeilingFixRound(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(5, "S", "claude", time.Hour)
	w.session("claude", "f", 5, 0)
	w.round()
	w.session("claude", "f", 5, 600) // the first round's work
	w.round()
	w.exec(`update claims set state = 'review', lease_until = null, fix_base_sha = 'aaa', fix_tokens_from = 600 where id = $1::uuid`, id)
	w.session("claude", "f", 5, 1500) // 900 in the fix round: under S's 1000
	w.round()
	var state string
	w.query(`select s.state from sessions s join claims c on c.session_id = s.id where c.id = $1::uuid`, []any{&state}, id)
	if tokens, wrap, closed := w.state(id); tokens != 1500 || wrap || closed != "" || state != "running" {
		t.Fatalf("under its ceiling: %d %v %q %s", tokens, wrap, closed, state)
	}
	w.session("claude", "f", 5, 1600) // 1000 in the fix round
	w.round()
	w.query(`select s.state from sessions s join claims c on c.session_id = s.id where c.id = $1::uuid`, []any{&state}, id)
	_, _, closed := w.state(id)
	if c := w.comments(5); state != "ended" || closed != "" || len(c) != 1 || !strings.Contains(c[0], "fix round") {
		t.Fatalf("at its ceiling: session %s, closed %q, comments %q", state, closed, c)
	}
}

// A claim paused for urgent work has no session at work: the ceiling leaves it alone.
func TestCeilingLeavesPausedClaims(t *testing.T) {
	w := newWorld(t)
	id, _, _ := w.claim(7, "S", "claude", time.Hour)
	w.exec(`update claims set paused_at = now(), wrap_up_at = now() - interval '1 hour' where id = $1::uuid`, id)
	w.session("claude", "p", 7, 0)
	w.round()
	w.session("claude", "p", 7, 99999)
	w.round()
	if _, _, closed := w.state(id); closed != "" {
		t.Fatalf("a paused claim stopped: %q", closed)
	}
}
