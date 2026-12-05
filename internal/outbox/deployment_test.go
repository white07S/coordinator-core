package outbox

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

func (e *env) state(idem string) string {
	e.t.Helper()
	var st string
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select state from outbox where idem_key = $1`, idem).Scan(&st)
	}); err != nil {
		e.t.Fatal(err)
	}
	return st
}

// The case it guards against: a live server (holding a real token) runs on the test suite's
// database and takes a row the suite had written. A worker sends only its own deployment's rows:
// the suite's row, and a row with no deployment, stay where they are, and the live worker logs
// that it refuses them.
func TestAnotherDeploymentsRowsAreNeverSent(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "An existing issue")
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:suite-row", Payload: Comment{Body: "from the test suite"}})
	suite := e.s
	e.s = suite.WithSession(store.Session{}) // an unstamped row
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:unstamped", Payload: Comment{Body: "no deployment"}})
	e.s = suite

	var logs bytes.Buffer
	live := *e.w
	live.Store = suite.WithSession(store.Session{Deployment: "main-e2e"})
	live.Log = slog.New(slog.NewTextHandler(&logs, nil))
	if did, err := live.DeliverOne(context.Background()); did || err != nil {
		t.Fatalf("the live worker took a row: did %v, err %v", did, err)
	}
	live.reportForeign(context.Background())
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 0 {
		t.Fatalf("%d comments reached GitHub from another deployment's rows", len(c))
	}
	if e.state("test:suite-row") != "pending" || e.state("test:unstamped") != "pending" {
		t.Fatal("the live worker changed rows that are not its own")
	}
	out := logs.String()
	if !strings.Contains(out, "refusing rows of another deployment") || !strings.Contains(out, "deployment=test") ||
		!strings.Contains(out, "deployment=(none)") {
		t.Fatalf("the refusal was not logged:\n%s", out)
	}
	// The suite's own worker still delivers its row (the unstamped one is no one's).
	exec(t, e.s, `delete from outbox where idem_key = 'test:unstamped'`)
	e.drain()
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 1 || !strings.Contains(c[0].Body, "from the test suite") {
		t.Fatalf("comments %v", c)
	}
}

// With a write scope, rows for issues outside it are held (recorded, never sent); inside it they
// are delivered. Only issues carrying the label, or created by the coordinator, are inside.
func TestWritesOutsideTheScopeAreHeld(t *testing.T) {
	e := newEnv(t)
	t.Cleanup(func() { exec(t, e.s, `delete from issues where repo = $1`, e.repo) })
	test := e.f.AddIssue(e.repo, "A test issue")
	real := e.f.AddIssue(e.repo, "A real issue")
	for _, is := range []struct {
		n      int
		labels []string
	}{{test, []string{"e2e-test"}}, {real, []string{"type:feature"}}} {
		exec(t, e.s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
			values ($1, $2::int, $2::int, 'I_' || $2::text, 'x', '', 'open', $3, false, now(), now())`, e.repo, is.n, is.labels)
	}
	scoped := e.s.WithSession(store.Session{Deployment: "test",
		WriteScope: `[{"repository": "` + e.repo + `", "only_label": "e2e-test"}]`})
	e.s, e.w.Store = scoped, scoped
	e.enqueue(
		Write{Repo: e.repo, Issue: test, Key: "test:in-scope", Payload: Comment{Body: "allowed"}},
		Write{Repo: e.repo, Issue: real, Key: "test:out-of-scope", Payload: Comment{Body: "must not be sent"}},
		Write{Repo: e.repo, Issue: real, Key: "test:out-of-scope-label", Payload: Label{Name: "blocked", Present: true}},
	)
	e.drain()
	if c := e.f.Issue(e.repo, test).Comments; len(c) != 1 {
		t.Fatalf("in scope: %d comments", len(c))
	}
	is := e.f.Issue(e.repo, real)
	if len(is.Comments) != 0 || len(is.Labels) != 0 {
		t.Fatalf("outside the scope GitHub got comments %v, labels %v", is.Comments, is.Labels)
	}
	var held, notHeld int
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) filter (where state = 'held'), count(*) filter (where state <> 'held')
			from outbox where payload->>'repo' = $1 and (payload->>'issue')::int = $2`, e.repo, real).Scan(&held, &notHeld)
	}); err != nil {
		t.Fatal(err)
	}
	if held != 2 || notHeld != 0 {
		t.Fatalf("outside the scope: %d rows held, %d otherwise; want 2 and 0", held, notHeld)
	}
	// A repository not listed at all: everything held, even a new issue.
	other := e.s.WithSession(store.Session{Deployment: "test", WriteScope: `[]`})
	e.s, e.w.Store = other, other
	e.enqueue(Write{Repo: e.repo, Issue: test, Key: "test:not-listed", Payload: Comment{Body: "no"}})
	e.drain()
	if e.state("test:not-listed") != "held" {
		t.Fatal("a repository outside the scope was written to")
	}
}

func (e *env) mirror(n int, labels ...string) {
	e.t.Helper()
	if labels == nil {
		labels = []string{}
	}
	is := e.f.Issue(e.repo, n)
	exec(e.t, e.s, `insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, $2, $3, $4, 'x', '', 'open', $5, false, now(), now())
		on conflict (repo, number) do update set labels = excluded.labels`, e.repo, n, is.ID, is.NodeID, labels)
}

func (e *env) scoped() {
	t := e.t
	t.Cleanup(func() { exec(t, e.s, `delete from issues where repo = $1`, e.repo) })
	s := e.s.WithSession(store.Session{Deployment: "test", WriteScope: `[{"repository": "` + e.repo + `", "only_label": "e2e-test"}]`})
	e.s, e.w.Store = s, s
}

// A link changes two issues: both must be inside the scope. A blocker not mirrored yet is waited
// for, not held.
func TestLinksNeedBothIssuesInScope(t *testing.T) {
	e := newEnv(t)
	e.scoped()
	test, real, unknown := e.f.AddIssue(e.repo, "test"), e.f.AddIssue(e.repo, "real"), e.f.AddIssue(e.repo, "not mirrored")
	other := e.f.AddIssue(e.repo, "another test")
	e.mirror(test, "e2e-test")
	e.mirror(other, "e2e-test")
	e.mirror(real)
	e.enqueue(Write{Repo: e.repo, Issue: test, Key: "test:link-real", Payload: BlockedBy{BlockerID: e.f.Issue(e.repo, real).ID}})
	e.drain()
	if len(e.f.Issue(e.repo, test).BlockedBy) != 0 {
		t.Fatal("a link to an issue outside the scope was written")
	}
	e.enqueue(Write{Repo: e.repo, Issue: test, Key: "test:link-unknown", Payload: BlockedBy{BlockerID: e.f.Issue(e.repo, unknown).ID}})
	if did, err := e.w.DeliverOne(context.Background()); did || err != nil {
		t.Fatalf("a link to an unmirrored issue was taken: %v %v", did, err)
	}
	var waiting int
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from outbox where order_key like $1 || '%' and state = 'pending'
			and next_attempt_at > now()`, e.repo).Scan(&waiting)
	}); err != nil {
		t.Fatal(err)
	}
	if waiting != 1 {
		t.Fatal("the link to an unmirrored issue is not waiting")
	}
	exec(t, e.s, `delete from outbox where order_key like $1 || '%' and state = 'pending'`, e.repo)
	e.enqueue(Write{Repo: e.repo, Issue: test, Key: "test:link-other", Payload: BlockedBy{BlockerID: e.f.Issue(e.repo, other).ID}})
	e.drain()
	if len(e.f.Issue(e.repo, test).BlockedBy) != 1 {
		t.Fatal("a link between two test issues was not written")
	}
}

// The scope is checked again just before the write: a label that goes while the row is in
// flight (here: during the comment's marker search) stops the write.
func TestScopeIsRecheckedBeforeTheWrite(t *testing.T) {
	e := newEnv(t)
	e.scoped()
	n := e.f.AddIssue(e.repo, "test")
	e.mirror(n, "e2e-test")
	e.f.BeforeRead(func(*http.Request) { e.mirror(n) }) // the label leaves the mirror
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:recheck", Payload: Comment{Body: "no"}})
	e.drain()
	e.f.BeforeRead(nil)
	if c := e.f.Issue(e.repo, n).Comments; len(c) != 0 {
		t.Fatal("written after the issue left the scope")
	}
	if e.state("test:recheck") != "held" {
		t.Fatalf("state %s, want held", e.state("test:recheck"))
	}
}

// A held row leaves nothing behind for the next one: an issue creation after a held comment is
// judged on its own (it once inherited the held row's issue number).
func TestHeldRowDoesNotLeakIntoTheNext(t *testing.T) {
	e := newEnv(t)
	e.scoped()
	real := e.f.AddIssue(e.repo, "real")
	e.mirror(real)
	e.enqueue(Write{Repo: e.repo, Issue: real, Key: "test:held-first", Payload: Comment{Body: "no"}})
	e.enqueue(Write{Repo: e.repo, OrderKey: e.repo + ":intake:leak", Key: "test:create-after", Payload: CreateIssue{Title: "a new test issue"}})
	e.drain()
	if e.state("test:held-first") != "held" || e.state("test:create-after") != "done" {
		t.Fatalf("held %s, create %s", e.state("test:held-first"), e.state("test:create-after"))
	}
}

// Rows written before deployments existed (no stamp) belong to no one; they do not hold up a
// deployment's own rows for the same issue.
func TestUnstampedRowsDoNotBlockTheIssue(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "x")
	suite := e.s
	e.s = suite.WithSession(store.Session{})
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:old", Payload: Comment{Body: "old"}})
	e.s = suite
	e.enqueue(Write{Repo: e.repo, Issue: n, Key: "test:own", Payload: Comment{Body: "own"}})
	if did, err := e.w.DeliverOne(context.Background()); !did || err != nil {
		t.Fatalf("own row not delivered behind an unstamped one: %v %v", did, err)
	}
	exec(t, e.s, `delete from outbox where idem_key = 'test:old'`)
}

// A link whose other issue never appears in the mirror is held after an hour, rather than waiting
// (and holding up the issue's later writes) for ever.
func TestUnmirroredLinkIsHeldInTheEnd(t *testing.T) {
	e := newEnv(t)
	e.scoped()
	test, gone := e.f.AddIssue(e.repo, "test"), e.f.AddIssue(e.repo, "never mirrored")
	e.mirror(test, "e2e-test")
	e.enqueue(Write{Repo: e.repo, Issue: test, Key: "test:link-gone", Payload: BlockedBy{BlockerID: e.f.Issue(e.repo, gone).ID}})
	exec(t, e.s, `update outbox set created_at = now() - interval '2 hours' where idem_key = 'test:link-gone'`)
	e.drain()
	if e.state("test:link-gone") != "held" || len(e.f.Issue(e.repo, test).BlockedBy) != 0 {
		t.Fatalf("state %s", e.state("test:link-gone"))
	}
}
