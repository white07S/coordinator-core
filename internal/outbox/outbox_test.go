package outbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

// env is one test's world: its own fake GitHub, repository, leader row and outbox scope, on the
// shared coordinator_test.
type env struct {
	t    *testing.T
	s    *store.Store
	f    *fake.GitHub
	repo string
	w    *Worker
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := storetest.Open(t)
	f := fake.New()
	t.Cleanup(f.Close)
	repo := "t/" + storetest.Name(t)
	f.AddRepo(repo)
	f.AddProject("PVT_test", "owner", 7, map[string][]string{"Status": {"Todo", "In Progress"}})
	ctx := context.Background()
	name := storetest.Name(t)
	exec(t, s, `insert into leader (name) values ($1)`, name)
	t.Cleanup(func() {
		exec(t, s, `delete from outbox where order_key like $1 || '%'`, repo)
		exec(t, s, `delete from issue_state where repo = $1`, repo)
		exec(t, s, `delete from field_writes where repo = $1`, repo)
		exec(t, s, `delete from audit_log where repo = $1`, repo)
		exec(t, s, `delete from leader where name = $1`, name)
	})
	lease := leader.New(s, name, 30*time.Second)
	if ok, err := lease.TryAcquire(ctx); !ok || err != nil {
		t.Fatalf("leader: %v %v", ok, err)
	}
	gh := github.New("t", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond, MinPause: 200 * time.Millisecond})
	w := &Worker{Store: s, GitHub: gh, Leader: lease, Settle: 100 * time.Millisecond, Idle: 10 * time.Millisecond, Scopes: []string{repo}}
	w.defaults()
	return &env{t: t, s: s, f: f, repo: repo, w: w}
}

func exec(t *testing.T, s *store.Store, sql string, args ...any) {
	t.Helper()
	err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) enqueue(writes ...Write) {
	e.t.Helper()
	err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return Enqueue(ctx, tx, writes...)
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// drain delivers until every row of the test is done or dead.
func (e *env) drain() {
	e.t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		if _, err := e.w.DeliverOne(ctx); err != nil {
			e.t.Fatal(err)
		}
		if e.open() == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("%d rows still open after 15 s", e.open())
}

func (e *env) open() int {
	var n int
	err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from outbox where order_key like $1 || '%' and state not in ('done', 'dead', 'held')`, e.repo).Scan(&n)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) effects(kind string) []fake.Effect {
	var out []fake.Effect
	for _, ef := range e.f.Effects() {
		if ef.Kind == kind && ef.Repo == e.repo {
			out = append(out, ef)
		}
	}
	return out
}

func TestDeliversEveryKind(t *testing.T) {
	e := newEnv(t)
	n, blocker, parent := e.f.AddIssue(e.repo, "work"), e.f.AddIssue(e.repo, "blocker"), e.f.AddIssue(e.repo, "parent")
	rejected := e.f.AddIssue(e.repo, "rejected")
	is, bl := e.f.Issue(e.repo, n), e.f.Issue(e.repo, blocker)
	e.enqueue(
		Write{Repo: e.repo, Issue: n, Payload: LabelGroup{Prefix: "owner:", Value: "owner:claude"}},
		Write{Repo: e.repo, Issue: n, Payload: Label{Name: "blocked", Present: true}},
		Write{Repo: e.repo, Issue: n, Payload: BoardField{Project: "PVT_test", ContentID: is.NodeID,
			FieldID: fake.FieldID("Status"), FieldName: "Status", OptionID: fake.OptionID("Status", "In Progress"), OptionName: "In Progress"}},
		Write{Repo: e.repo, Issue: n, Key: "test:comment", Payload: Comment{Body: "Claimed by claude"}},
		Write{Repo: e.repo, Issue: n, Key: "test:blocked-by", Payload: BlockedBy{BlockerID: bl.ID}},
		Write{Repo: e.repo, Issue: parent, Key: "test:sub", Payload: SubIssue{SubID: is.ID}},
		Write{Repo: e.repo, Issue: n, Key: "test:branch", Payload: LinkedBranch{IssueNodeID: is.NodeID, Name: fmt.Sprintf("%d-work", n)}},
		Write{Repo: e.repo, OrderKey: e.repo + ":intake:1", Key: "test:create", Payload: CreateIssue{Title: "new", Body: "goal"}},
		Write{Repo: e.repo, Issue: rejected, Key: "test:close", Payload: IssueState{State: "closed", Reason: "not_planned"}},
	)
	e.drain()
	got := e.f.Issue(e.repo, n)
	if !slices.Equal(got.Labels, []string{"blocked", "owner:claude"}) {
		t.Errorf("labels %v", got.Labels)
	}
	if len(got.Comments) != 1 || !strings.Contains(got.Comments[0].Body, Marker("test:comment")) {
		t.Errorf("comments %+v", got.Comments)
	}
	if !slices.Equal(got.BlockedBy, []int64{bl.ID}) || !slices.Contains(e.f.Issue(e.repo, parent).SubIssues, is.ID) {
		t.Errorf("links: blocked by %v", got.BlockedBy)
	}
	if !slices.Equal(got.LinkedBranches, []string{fmt.Sprintf("%d-work", n)}) {
		t.Errorf("branches %v", got.LinkedBranches)
	}
	if v := e.f.ItemValue("PVT_test", is.NodeID, "Status"); v != "In Progress" {
		t.Errorf("Status %q", v)
	}
	if r := e.f.Issue(e.repo, rejected); r.State != "closed" || r.ClosedAt == nil || len(e.effects("issue.state")) != 1 {
		t.Errorf("closed: %s %v %+v", r.State, r.ClosedAt, e.effects("issue.state"))
	}
	if len(e.effects("issue")) != 1 {
		t.Errorf("issues created: %+v", e.effects("issue"))
	}
	var fields int
	exec(t, e.s, `select 1`) // keep the helper simple: count below
	_ = e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from field_writes where repo = $1 and issue = $2`, e.repo, n).Scan(&fields)
	})
	if fields != 3 {
		t.Errorf("%d confirmed field writes, want 3 (owner label, blocked, Status)", fields)
	}
}

// GitHub applies the write and the reply is lost. The retry looks for the marker first: one
// comment, one issue (DESIGN §3).
func TestLostReplyDoesNotDuplicate(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.f.DropNextReplies(1)
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c1", Payload: Comment{Body: "once"}})
	e.drain()
	e.f.DropNextReplies(1)
	e.enqueue(Write{Repo: e.repo, OrderKey: e.repo + ":intake:x", Key: "test:i1", Payload: CreateIssue{Title: "once"}})
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments after a lost reply", len(c))
	}
	if is := e.effects("issue"); len(is) != 1 {
		t.Fatalf("%d issues after a lost reply", len(is))
	}
}

// A 5xx on an idempotent write: resent, applied once.
func TestUnknownOutcomeOnIdempotentWrite(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.f.FailNextWrites(1, 502)
	e.enqueue(Write{Repo: e.repo, Issue: n, Payload: Label{Name: "blocked", Present: true}})
	e.drain()
	if adds := e.effects("label.add"); len(adds) != 1 {
		t.Fatalf("label added %d times", len(adds))
	}
}

// A transaction that enqueues for an issue and commits late must not be overtaken by one that
// enqueued after it and committed first (DESIGN §3, ids follow commit order per issue).
func TestOrderFollowsCommitOrder(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	// The issue already has its issue_state row: then only the row lock orders the two (on a
	// first write, the insert of that row would order them by itself).
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:zero", Payload: Comment{Body: "zero"}})
	e.drain()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = e.w.Run(ctx) }() // delivering all along
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := Enqueue(ctx, tx, Write{Repo: e.repo, Issue: n, Key: "test:first", Payload: Comment{Body: "first"}}); err != nil {
				return err
			}
			time.Sleep(500 * time.Millisecond) // commits late
			return nil
		})
	}()
	time.Sleep(100 * time.Millisecond)
	go func() {
		defer wg.Done()
		e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:second", Payload: Comment{Body: "second"}})
	}()
	wg.Wait()
	for deadline := time.Now().Add(10 * time.Second); e.open() > 0 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	cs := e.f.Issue(e.repo, n).Comments[1:]
	if len(cs) != 2 || !strings.HasPrefix(cs[0].Body, "first") || !strings.HasPrefix(cs[1].Body, "second") {
		t.Fatalf("comments out of order: %+v", cs)
	}
}

// Field writes converge: of three changes to the owner label made before delivery, only the last
// is sent; the older rows are finished without a write.
func TestFieldWritesConverge(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	for _, v := range []string{"owner:claude", "owner:codex", ""} {
		e.enqueue(Write{Repo: e.repo, Issue: n, Payload: LabelGroup{Prefix: "owner:", Value: v}})
	}
	e.drain()
	if adds := e.effects("label.add"); len(adds) != 0 {
		t.Fatalf("superseded values were sent: %+v", adds)
	}
	e.enqueue(Write{Repo: e.repo, Issue: n, Payload: LabelGroup{Prefix: "owner:", Value: "owner:claude"}})
	e.drain()
	e.enqueue(Write{Repo: e.repo, Issue: n, Payload: LabelGroup{Prefix: "owner:", Value: "owner:codex"}})
	e.drain()
	if got := e.f.Issue(e.repo, n).Labels; !slices.Equal(got, []string{"owner:codex"}) {
		t.Fatalf("labels %v, want only owner:codex", got)
	}
}

// The same cause handled twice (a crash, a lost commit) enqueues one row.
func TestSameCauseEnqueuesOnce(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	for range 2 {
		e.enqueue(Write{Repo: e.repo, Issue: n, Key: "cmd:42:reply", Payload: Comment{Body: "done"}})
	}
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments for one cause", len(c))
	}
}

// A secondary limit: the write is not applied, every write pauses, then it goes out once.
func TestSecondaryLimitPausesThenDelivers(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.f.SecondaryLimitNextWrites(1, 0)
	start := time.Now()
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c", Payload: Comment{Body: "after the pause"}})
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments", len(c))
	}
	if time.Since(start) < 200*time.Millisecond {
		t.Fatal("delivered within the pause")
	}
}

// A write GitHub refuses is dead: its issue's later writes wait for the owner; other issues go on.
func TestDeadRowBlocksOnlyItsIssue(t *testing.T) {
	e := newEnv(t)
	a, b := e.f.AddIssue(e.repo, "a"), e.f.AddIssue(e.repo, "b")
	e.f.FailNextWrites(1, 422)
	e.enqueue(Write{Repo: e.repo, Issue: a, Payload: Label{Name: "x", Present: true}})
	e.drain()
	e.enqueue(
		Write{Repo: e.repo, Issue: a, Key: "test:a", Payload: Comment{Body: "a"}},
		Write{Repo: e.repo, Issue: b, Key: "test:b", Payload: Comment{Body: "b"}},
	)
	for range 20 {
		if _, err := e.w.DeliverOne(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(e.f.Issue(e.repo, a).Comments) != 0 || len(e.f.Issue(e.repo, b).Comments) != 1 {
		t.Fatalf("a: %d comments (want 0), b: %d (want 1)", len(e.f.Issue(e.repo, a).Comments), len(e.f.Issue(e.repo, b).Comments))
	}
	var dead int
	_ = e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from audit_log where repo = $1 and action = 'write.dead'`, e.repo).Scan(&dead)
	})
	if dead != 1 {
		t.Fatalf("%d dead writes logged", dead)
	}
}

// The row's lease passes to someone else while the delivery waits before its write: nothing is
// sent. Driven through DeliverOne, so removing the renewal from the delivery makes it fail.
func TestNoSendWithoutTheRowLease(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.enqueue(Write{Repo: e.repo, Issue: n, Payload: Label{Name: "blocked", Present: true}})
	e.w.beforeRenew = func() {
		exec(t, e.s, `update outbox set lease_owner = gen_random_uuid(), lease_until = now() + interval '1 minute'
			where order_key like $1 || '%' and state = 'inflight'`, e.repo)
	}
	if _, err := e.w.DeliverOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := e.f.WriteRequests(); got != 0 {
		t.Fatalf("%d write requests reached GitHub without the row's lease", got)
	}
}

// GitHub applied the comment, then the process died before recording anything. After the row's
// lease, the next attempt finds the marker: one comment.
func TestCrashAfterGitHubAppliedIt(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.w.RowLease = 300 * time.Millisecond
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c", Payload: Comment{Body: "x"}})
	r, err := e.w.take(context.Background())
	if err != nil || r == nil {
		t.Fatalf("take: %v", err)
	}
	ctx := github.WithBeforeWrite(context.Background(), func(ctx context.Context) error { return e.w.renew(ctx, r) })
	if _, err := e.w.deliver(ctx, r); err != nil { // applied on GitHub …
		t.Fatal(err)
	} // … and the process dies here, before done.
	time.Sleep(400 * time.Millisecond)
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments after a crash between the write and its record", len(c))
	}
}

// A lossy failover lost even the row's "possibly sent" marking: the row is pending and says
// nothing, but the comment is on GitHub. The marker is looked for anyway: one comment.
func TestLostMarkingStillFindsTheMarker(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c", Payload: Comment{Body: "x"}})
	if _, _, err := e.w.GitHub.CreateComment(context.Background(), github.Repo(e.repo), n, "x\n\n"+Marker("test:c")); err != nil {
		t.Fatal(err)
	}
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments", len(c))
	}
}

// Two values for one field in one call: the last one is what GitHub ends with.
func TestOneCallTwoValuesKeepsTheLast(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x", "blocked")
	e.enqueue(
		Write{Repo: e.repo, Issue: n, Payload: Label{Name: "blocked", Present: true}},
		Write{Repo: e.repo, Issue: n, Payload: Label{Name: "blocked", Present: false}},
	)
	e.drain()
	if got := e.f.Issue(e.repo, n).Labels; slices.Contains(got, "blocked") {
		t.Fatalf("labels %v: the last value (absent) was lost", got)
	}
}

// The process dies holding a row; after its lease, a new process delivers it once.
func TestRowOfADeadWorkerIsDelivered(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.w.RowLease = 300 * time.Millisecond
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c", Payload: Comment{Body: "x"}})
	if r, err := e.w.take(context.Background()); err != nil || r == nil {
		t.Fatalf("take: %v", err)
	}
	// "Crash": the row stays in flight. A restarted worker (same leader row, new lease).
	time.Sleep(400 * time.Millisecond)
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments", len(c))
	}
}

// Without the leader lease, nothing is taken or sent.
func TestNotLeaderDeliversNothing(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:c", Payload: Comment{Body: "x"}})
	e.w.Leader = leader.New(e.s, "main-does-not-hold", time.Second) // never acquired
	if _, err := e.w.DeliverOne(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("want ErrNotLeader, got %v", err)
	}
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 0 {
		t.Fatal("a non-leader sent a write")
	}
}

func TestEnqueueRefusesBadWrites(t *testing.T) {
	e := newEnv(t)
	for _, w := range []Write{
		{Repo: e.repo, Issue: 1, Payload: Comment{Body: "no key"}},
		{Repo: e.repo, Issue: 1, Key: "k", Payload: "not a payload"},
		{Issue: 1, Key: "k", Payload: Comment{}},
		{Repo: e.repo, Key: "k", Payload: Comment{}},
	} {
		err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return Enqueue(ctx, tx, w)
		})
		if err == nil {
			t.Errorf("accepted %+v", w)
		}
	}
}

// A stop in the middle of a delivery hands the row back: pending, outcome unknown, so the next
// attempt looks for the comment before posting it (DESIGN §6, graceful shutdown).
func TestStopDuringDeliveryHandsTheRowBack(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "Issue")
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:stop", Payload: Comment{Body: "after the stop"}})
	ctx, cancel := context.WithCancel(context.Background())
	e.f.BeforeRead(func(*http.Request) { cancel() }) // the stop comes during the marker search
	did, err := e.w.DeliverOne(ctx)
	if !did || err != nil {
		t.Fatalf("did %v, err %v", did, err)
	}
	var state string
	var unknown bool
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select state, outcome_unknown from outbox where idem_key = 'test:stop'`).Scan(&state, &unknown)
	}); err != nil {
		t.Fatal(err)
	}
	if state != "pending" || !unknown {
		t.Fatalf("state %s, unknown %v: want pending and unknown", state, unknown)
	}
	e.f.BeforeRead(nil)
	exec(t, e.s, `update outbox set next_attempt_at = now() where idem_key = 'test:stop'`)
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("%d comments after the restart, want 1", len(c))
	}
}

// A reply re-enqueued after a lossy failover (its row newer than the comment GitHub already has)
// is still found when its cause's time is given (Comment.Since): no second reply.
func TestReplySinceItsCause(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	cause := time.Now().Add(-40 * time.Minute)
	e.f.AddComment(e.repo, n, "", "answered\n\n"+Marker("test:reply"), time.Now().Add(-30*time.Minute))
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:reply", Payload: Comment{Body: "answered", Since: &cause}})
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 {
		t.Fatalf("replied twice: %+v", c)
	}
}
