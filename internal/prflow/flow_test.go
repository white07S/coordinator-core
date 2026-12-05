package prflow

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

type checkedHandler struct {
	poller.Handler
	active *atomic.Bool
}

func (h checkedHandler) Handle(ctx context.Context, tx pgx.Tx, e poller.Event) error {
	h.active.Store(true)
	defer h.active.Store(false)
	return h.Handler.Handle(ctx, tx, e)
}

type world struct {
	t                 *testing.T
	s                 *store.Store
	f                 *fake.GitHub
	p                 *poller.Poller
	svc               *claims.Service
	worker            *outbox.Worker
	repo, name, agent string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	s := storetest.Open(t)
	name := storetest.Name(t)
	f := fake.New()
	t.Cleanup(f.Close)
	w := &world{t: t, s: s, f: f, name: name, repo: "t/" + name, agent: name}
	f.AddRepo(w.repo)
	statuses := []string{"Todo", "In Progress", "In Review", "Done"}
	f.AddProject("PVT_test", name, 1, map[string][]string{"Status": statuses})
	ids := board.IDs{Login: name, Number: 1, ProjectID: "PVT_test", Status: board.Field{ID: fake.FieldID("Status"), Options: map[string]string{}}}
	for _, status := range statuses {
		ids.Status.Options[status] = fake.OptionID("Status", status)
	}
	w.svc = &claims.Service{Store: s, Board: ids}
	w.exec(`insert into leader(name) values($1)`, name)
	w.exec(`insert into agents(name,provider,token_hash) values($1,'codex',$2)`, w.agent, []byte(name))
	lease := leader.New(s, name, 5*time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); err != nil || !ok {
		t.Fatalf("leader: %v %v", ok, err)
	}
	client := github.New("fake", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond})
	w.p = &poller.Poller{Store: s, GitHub: client, Leader: lease, Config: poller.Config{Repositories: []github.Repo{github.Repo(w.repo)}, BoardLogin: name, BoardNumber: 1}}
	Register(w.p, w.svc)
	// Fail a flow test if a handler tries to read GitHub inside its transaction. Poll also
	// checks that all writes remain queued until drain runs after the transaction commits.
	active := &atomic.Bool{}
	for kind, h := range w.p.Handlers {
		w.p.Handlers[kind] = checkedHandler{h, active}
	}
	f.BeforeRead(func(*http.Request) {
		if active.Load() {
			t.Error("GitHub read inside PR handler transaction")
		}
	})
	w.worker = &outbox.Worker{Store: s, GitHub: client, Leader: lease, Scopes: []string{w.repo + "#"}}
	t.Cleanup(func() {
		for _, table := range []string{"claims", "audit_log", "issues", "pull_requests", "dependencies", "field_writes", "issue_state"} {
			w.exec(`delete from `+table+` where repo=$1`, w.repo)
		}
		w.exec(`delete from requests where agent=$1`, w.agent)
		w.exec(`delete from sessions where agent=$1`, w.agent)
		w.exec(`delete from agents where name=$1`, w.agent)
		w.exec(`delete from outbox where order_key like $1||'#%'`, w.repo)
		w.exec(`delete from inbox where source_id like $1||':%'`, w.repo)
		w.exec(`delete from cursors where repo=$1 or repo=$2`, w.repo, name+"/1")
		w.exec(`delete from board_items where board=$1`, name+"/1")
		w.exec(`delete from leader where name=$1`, name)
	})
	w.poll() // empty-stream baseline: later PRs are live events
	return w
}

func (w *world) exec(q string, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, q, args...); return err }); err != nil {
		w.t.Fatal(err)
	}
}
func (w *world) count(want int, q string, args ...any) {
	w.t.Helper()
	var n int
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, q, args...).Scan(&n) }); err != nil {
		w.t.Fatal(err)
	}
	if n != want {
		w.t.Fatalf("count %d, want %d: %s", n, want, q)
	}
}
func (w *world) poll() {
	w.t.Helper()
	before := w.f.WriteRequests()
	if err := w.p.Poll(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	if w.f.WriteRequests() != before {
		w.t.Fatal("poller made a GitHub write instead of enqueueing it")
	}
}
func (w *world) drain() {
	w.t.Helper()
	for range 100 {
		did, err := w.worker.DeliverOne(context.Background())
		if err != nil {
			w.t.Fatal(err)
		}
		if !did {
			w.count(0, `select count(*) from outbox where order_key like $1||'#%' and state<>'done'`, w.repo)
			return
		}
	}
	w.t.Fatal("outbox did not drain")
}
func (w *world) issue() int {
	w.t.Helper()
	n := w.f.AddIssue(w.repo, "Implement PR flow", "owner:"+w.agent)
	is := w.f.Issue(w.repo, n)
	ctx := context.Background()
	item, _, err := w.p.GitHub.AddToBoard(ctx, "PVT_test", is.NodeID)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err = w.p.GitHub.SetSingleSelect(ctx, "PVT_test", item, fake.FieldID("Status"), fake.OptionID("Status", "Todo")); err != nil {
		w.t.Fatal(err)
	}
	w.poll()
	return n
}
func (w *world) claim(n int) *claims.Claim {
	w.t.Helper()
	var req string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select gen_random_uuid()::text`).Scan(&req)
	}); err != nil {
		w.t.Fatal(err)
	}
	next, err := w.svc.ClaimNext(context.Background(), w.agent, "", req)
	if err != nil || next.Claim == nil || next.Claim.Issue != n {
		w.t.Fatalf("claim: %+v %v", next, err)
	}
	w.exec(`update sessions set worktree='/test/worktree' where id=$1::uuid`, next.SessionID)
	w.drain()
	return next.Claim
}
func (w *world) pull(body, branch string) int {
	n := w.f.AddIssue(w.repo, "PR")
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) { is.IsPR = true; is.Body = body; is.HeadRef = branch; is.HeadRepo = w.repo })
	return n
}
func (w *world) status(n int, want string) {
	w.t.Helper()
	if got := w.f.ItemValue("PVT_test", w.f.Issue(w.repo, n).NodeID, "Status"); got != want {
		w.t.Fatalf("Status = %q, want %q", got, want)
	}
}
func (w *world) finish(pr int, merged bool) {
	at := time.Now().UTC()
	w.f.EditIssue(w.repo, pr, func(is *fake.Issue) {
		is.State = "closed"
		is.UpdatedAt = at
		if merged {
			is.MergedAt = &at
		}
	})
	w.poll()
	w.poll()
	w.drain()
}
func (w *world) requested(c *claims.Claim, want bool) {
	w.t.Helper()
	w.count(1, `select count(*) from claims where id=$1::uuid and changes_requested=$2 and state='review' and lease_until is null and closed_at is null`, c.ID, want)
}

func TestClosingIssues(t *testing.T) {
	for _, tt := range []struct {
		body string
		want []int
	}{
		{"Closes #1\nFIXES #2; resolves #3", []int{1, 2, 3}},
		{"close #1, closed #2, fix #3, fixed #4, resolve #5, resolved #6", []int{1, 2, 3, 4, 5, 6}},
		{"Closes: #7\nFixes A/B#8\nResolves https://github.com/a/b/issues/9", []int{7, 8, 9}},
		{"Closes other/repo#1\nFixes https://github.com/other/repo/issues/2", nil},
		{"Related #1; recloses #2; closes #0; closes #3abc; closes #9999999999999999999999", nil},
		{"Closes #1\nFixes #1", []int{1}},
		{"```go\nCloses #1\n```\nFixes #2", []int{2}},
		{"~~~~\nCloses #1\n~~~\nFixes #2\n~~~~\nResolves #3", []int{3}},
		{"`Closes #1 please` and ``Fixes #2 with ` inside``; resolves #3", []int{3}},
		{"  > Closes #1\n> Fixes #2\nResolves #3", []int{3}},
		{"`Closes\n#1 please`\nFixes #2", []int{2}},
		{"An unmatched `, then Closes #1", []int{1}},
		{"```Closes #1 please``` and Fixes #2", []int{2}},
		{"Closes\n```go\nexample\n```\n#1", nil},
		{"Closes\n> example\n#1", nil},
	} {
		if got := closingIssues("a/b", tt.body); !slices.Equal(got, tt.want) {
			t.Errorf("%q: %v want %v", tt.body, got, tt.want)
		}
	}
}

func TestOpenedClaimGoesToReview(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.exec(`update claims set paused_at=now() where id=$1::uuid`, c.ID) // paused for urgent work
	pr := w.pull(fmt.Sprintf("cLoSeS #%d", n), c.Branch)
	w.poll()
	w.poll()
	w.drain()
	w.requested(c, false)
	w.status(n, "In Review")
	w.count(1, `select count(*) from claims where id=$1::uuid and paused_at is null`, c.ID) // its pull request ends the pause
	w.count(1, `select count(*) from claims where id=$1::uuid and pull_number=$2 and session_id=$3::uuid`, c.ID, pr, c.SessionID)
	w.count(1, `select count(*) from sessions where id=$1::uuid and state='running' and ended_at is null`, c.SessionID)
	if _, err := w.svc.Heartbeat(context.Background(), w.agent, c.ID, c.Fence); err != claims.ErrReleased {
		t.Fatalf("heartbeat in review: %v", err)
	}
}

// The title and issue are identical across claims; only the fence separates their branches.
func TestPRFromStaleBranchNotLinked(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	old := w.claim(n)
	if err := w.svc.Release(context.Background(), w.agent, old.ID, old.Fence, w.requestID(), "retry"); err != nil {
		t.Fatal(err)
	}
	w.drain()
	w.exec(`update claims set closed_at=now()-interval '3 hours' where id=$1::uuid`, old.ID)
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = []string{"owner:" + w.agent}
		is.UpdatedAt = time.Now().UTC()
	})
	w.poll()
	c := w.claim(n)
	if old.Branch == c.Branch {
		t.Fatal("successive claims of the same issue reused a branch")
	}
	pr := w.pull(fmt.Sprintf("Fixes #%d", n), old.Branch)
	w.poll()
	w.poll()
	w.drain()
	w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and pull_number is null and lease_until is not null and closed_at is null`, c.ID)
	w.status(n, "In Progress")
	comments := w.f.Issue(w.repo, pr).Comments
	if len(comments) != 1 || !strings.Contains(comments[0].Body, "not from the current claim's branch") {
		t.Fatalf("PR comments: %+v", comments)
	}
	if got := len(w.f.Issue(w.repo, n).Comments); got != 3 {
		t.Fatalf("wrong-branch warning must go on PR, got %d issue comments", got)
	}
	w.finish(pr, true)
	w.status(n, "In Progress")
	w.count(1, `select count(*) from claims where id=$1::uuid and closed_at is null`, c.ID)
	w.count(0, `select count(*) from audit_log where repo=$1`, w.repo)
}

func TestForkPRWithSameBranchNotLinked(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprint(merged), func(t *testing.T) {
			w := newWorld(t)
			n := w.issue()
			c := w.claim(n)
			pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
			w.f.EditIssue(w.repo, pr, func(is *fake.Issue) { is.HeadRepo = "fork/" + w.name })
			w.poll()
			w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and pull_number is null`, c.ID)
			w.finish(pr, merged)
			w.status(n, "In Progress")
			w.count(1, `select count(*) from claims where id=$1::uuid and closed_at is null`, c.ID)
			w.count(0, `select count(*) from audit_log where repo=$1`, w.repo)
			w.count(4, `select count(*) from outbox where order_key like $1||'#%'`, w.repo)
		})
	}
}

func TestPRWithoutClaimLeavesStatusAlone(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprint(merged), func(t *testing.T) {
			w := newWorld(t)
			n := w.issue()
			pr := w.pull(fmt.Sprintf("Resolves #%d", n), "owner-branch")
			w.f.EventDelivery(true, true)
			w.poll()
			w.poll()
			w.drain()
			w.status(n, "Todo")
			w.finish(pr, merged)
			w.status(n, "Todo") // GitHub's Done automation is outside the fake/PR flow.
			w.count(0, `select count(*) from claims where repo=$1`, w.repo)
			w.count(0, `select count(*) from outbox where order_key like $1||'#%'`, w.repo)
		})
	}
}

func TestPREventHandledOnce(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.f.EventDelivery(true, true)
	w.poll()
	w.poll()
	w.drain()
	w.status(n, "In Review")
	w.count(2, `select count(*) from outbox where order_key=$1 and field='board:Status'`, fmt.Sprintf("%s#%d", w.repo, n))
	w.count(1, `select count(*) from inbox where source='pull_opened' and source_id=$1`, fmt.Sprintf("%s:pr:%d:pull_opened", w.repo, pr))
	w.finish(pr, true)
	w.status(n, "Done")
	w.count(3, `select count(*) from outbox where order_key=$1 and field='board:Status'`, fmt.Sprintf("%s#%d", w.repo, n))
	w.count(1, `select count(*) from audit_log where repo=$1`, w.repo)
}

func (w *world) requestID() string {
	w.t.Helper()
	var id string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select gen_random_uuid()::text`).Scan(&id)
	}); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func TestEditedClosingReferenceLinksClaim(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull("Description without a closing reference", c.Branch)
	w.poll()
	w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and pull_number is null`, c.ID)
	w.f.EditIssue(w.repo, pr, func(is *fake.Issue) {
		is.Body = fmt.Sprintf("Closes #%d", n)
		is.UpdatedAt = time.Now().UTC()
	})
	w.poll()
	w.poll()
	w.drain()
	w.requested(c, false)
	w.status(n, "In Review")
	w.count(1, `select count(*) from claims where id=$1::uuid and pull_number=$2`, c.ID, pr)
	w.count(2, `select count(*) from outbox where order_key=$1 and field='board:Status'`, fmt.Sprintf("%s#%d", w.repo, n))
}

func TestPRWithoutClosingReferenceDoesNothing(t *testing.T) {
	for i, body := range []string{"Related to #%d", "Closes someone/else#%d"} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			w := newWorld(t)
			n := w.issue()
			c := w.claim(n)
			pr := w.pull(fmt.Sprintf(body, n), c.Branch)
			w.poll()
			w.drain()
			w.finish(pr, true)
			w.status(n, "In Progress")
			w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and closed_at is null`, c.ID)
			w.count(4, `select count(*) from outbox where order_key like $1||'#%'`, w.repo)
		})
	}
}

func TestChangesRequestedLabelAppearsAndDisappears(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.drain()
	at := time.Now().UTC()
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) { is.Labels = append(is.Labels, "changes-requested"); is.UpdatedAt = at })
	w.poll()
	w.poll()
	w.requested(c, true)
	// An older absent-label snapshot cannot erase an accepted request.
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) { is.Labels = []string{"owner:" + w.agent}; is.UpdatedAt = at.Add(-time.Minute) })
	w.poll()
	w.requested(c, true)
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) { is.UpdatedAt = at.Add(time.Second) })
	w.poll()
	w.poll()
	w.requested(c, false)
	w.count(1, `select count(*) from sessions where id=$1::uuid and state='running' and ended_at is null`, c.SessionID)
	w.count(5, `select count(*) from outbox where order_key like $1||'#%'`, w.repo)
}

func TestLabelRequestsChangesThenMerge(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.drain()
	at := time.Now().UTC()
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = append(is.Labels, "changes-requested")
		is.UpdatedAt = at
	})
	w.f.EditIssue(w.repo, pr, func(is *fake.Issue) {
		is.Body = "Updated description"
		is.UpdatedAt = at
	})
	w.poll()
	w.poll()
	w.requested(c, true)
	w.count(0, `select count(*) from outbox where order_key=$1 and field='label:changes-requested'`, fmt.Sprintf("%s#%d", w.repo, n))
	w.finish(pr, true)
	w.status(n, "Done")
	w.count(1, `select count(*) from claims where id=$1::uuid and close_reason='merged' and closed_at is not null and lease_until is null and not changes_requested`, c.ID)
	w.count(1, `select count(*) from audit_log where repo=$1 and action='worktree.cleanup_requested'
  and detail->>'claim_id'=$2 and detail->>'session_id'=$3 and detail->>'worktree'='/test/worktree' and (detail->>'pull_number')::int=$4`, w.repo, c.ID, c.SessionID, pr)
	w.count(1, `select count(*) from sessions where id=$1::uuid and state='running' and ended_at is null and repo is null and issue is null`, c.SessionID)
	if slices.Contains(w.f.Issue(w.repo, n).Labels, "changes-requested") {
		t.Fatal("merged claim left the review-round label behind")
	}
	// Later reviews cannot resurrect the merged claim.
	w.f.EditIssue(w.repo, pr, func(is *fake.Issue) {
		is.Reviews = append(is.Reviews, fake.Review{ID: 11, State: "CHANGES_REQUESTED", SubmittedAt: at.Add(time.Second)})
		is.UpdatedAt = at.Add(2 * time.Second)
	})
	w.poll()
	w.count(0, `select count(*) from claims where repo=$1 and closed_at is null`, w.repo)
	w.count(1, `select count(*) from audit_log where repo=$1`, w.repo)
}

func TestClosedWithoutMergeReleasesClaim(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.drain()
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = append(is.Labels, "changes-requested")
		is.UpdatedAt = time.Now().UTC()
	})
	w.poll()
	w.requested(c, true)
	w.finish(pr, false)
	w.status(n, "Todo")
	w.count(1, `select count(*) from claims where id=$1::uuid and close_reason='released' and closed_at is not null and lease_until is null`, c.ID)
	is := w.f.Issue(w.repo, n)
	if slices.Contains(is.Labels, "changes-requested") || slices.Contains(is.Labels, "owner:"+w.agent) || len(is.Comments) != 2 || !strings.Contains(is.Comments[1].Body, "closed without merging") {
		t.Fatalf("release effects: %+v", is)
	}
	w.count(0, `select count(*) from audit_log where repo=$1`, w.repo)
	w.count(1, `select count(*) from sessions where id=$1::uuid and state='running' and ended_at is null`, c.SessionID)
}

func TestPRTransactionRollsBackAndRetries(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	option := w.svc.Board.Status.Options["In Review"]
	delete(w.svc.Board.Status.Options, "In Review")
	if err := w.p.Poll(context.Background()); err == nil {
		t.Fatal("missing board option should fail the handler")
	}
	w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and pull_number is null`, c.ID)
	w.count(0, `select count(*) from inbox where source='pull_opened' and source_id like $1||':%'`, w.repo)
	w.count(4, `select count(*) from outbox where order_key like $1||'#%'`, w.repo)
	w.svc.Board.Status.Options["In Review"] = option
	w.poll()
	w.drain()
	w.requested(c, false)
	w.status(n, "In Review")
}

func TestTerminalPRFirstObserved(t *testing.T) {
	for _, merged := range []bool{false, true} {
		t.Run(fmt.Sprint(merged), func(t *testing.T) {
			w := newWorld(t)
			n := w.issue()
			c := w.claim(n)
			pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
			w.finish(pr, merged)
			if merged {
				w.status(n, "Done")
			} else {
				w.status(n, "Todo")
			}
			w.count(0, `select count(*) from claims where repo=$1 and closed_at is null`, w.repo)
		})
	}
}

func TestChangesRequestedOnWorkingClaimWaitsForReview(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = append(is.Labels, "changes-requested")
		is.UpdatedAt = time.Now().UTC()
	})
	w.poll()
	w.count(1, `select count(*) from claims where id=$1::uuid and state='working' and not changes_requested`, c.ID)
	w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.requested(c, true)
}

func TestUnrelatedReviewsAndCloseCannotChangeClaim(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.drain()
	bad := w.pull(fmt.Sprintf("Closes #%d", n), "stale-branch")
	at := time.Now().UTC()
	w.f.EditIssue(w.repo, bad, func(is *fake.Issue) {
		is.Reviews = []fake.Review{{ID: 20, State: "CHANGES_REQUESTED", SubmittedAt: at, UpdatedAt: at}}
	})
	w.poll()
	w.drain()
	w.requested(c, false)
	w.finish(bad, false)
	w.requested(c, false)
	w.status(n, "In Review")
}

func TestReviewsDoNotRequestChanges(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	at := time.Now().UTC()
	w.f.EditIssue(w.repo, pr, func(is *fake.Issue) {
		is.Reviews = []fake.Review{{ID: 29, State: "CHANGES_REQUESTED", SubmittedAt: at, UpdatedAt: at}, {ID: 30, State: "APPROVED", SubmittedAt: at, UpdatedAt: at}, {ID: 31, State: "COMMENTED", SubmittedAt: at, UpdatedAt: at}}
	})
	w.poll()
	w.drain()
	w.requested(c, false)
	w.count(0, `select count(*) from outbox where order_key like $1||'#%' and field='label:changes-requested'`, w.repo)
}

// Observe the first actual advisory lock in each handler, holding the first handler
// there until the second tries the overlapping issue. No scheduling sleeps are needed.
type lockObservedTx struct {
	pgx.Tx
	attempted chan<- string
	held      chan<- struct{}
	release   <-chan struct{}
	seen      bool
}

func (tx *lockObservedTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	first := !tx.seen && strings.Contains(sql, "pg_advisory_xact_lock")
	if first {
		tx.seen = true
		tx.attempted <- args[0].(string)
	}
	tag, err := tx.Tx.Exec(ctx, sql, args...)
	if first && err == nil && tx.held != nil {
		tx.held <- struct{}{}
		select {
		case <-tx.release:
		case <-ctx.Done():
			return tag, ctx.Err()
		}
	}
	return tag, err
}

func TestOverlappingPRHandlersLockIssuesInOrder(t *testing.T) {
	w := newWorld(t)
	n1, n2 := w.issue(), w.issue()
	c1, c2 := w.claim(n1), w.claim(n2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, second := make(chan string, 1), make(chan string, 1)
	held, release := make(chan struct{}, 1), make(chan struct{}, 1)
	defer close(release)
	results := make(chan error, 2)
	var attempts atomic.Int32
	run := func(number int, branch, body string, attempted chan<- string, pause bool) {
		results <- w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			attempts.Add(1)
			observed := &lockObservedTx{Tx: tx, attempted: attempted}
			if pause {
				observed.held, observed.release = held, release
			}
			pr := github.Pull{Number: number, State: "open", Body: body}
			pr.Head.Ref, pr.Head.Repo.FullName = branch, w.repo
			return (&handler{claims: w.svc}).Handle(ctx, observed, poller.Event{
				Kind: poller.PullOpened, Repo: github.Repo(w.repo), Number: number,
				SourceID: fmt.Sprintf("overlap:%d", number), Pull: &pr})
		})
	}
	go run(100, c1.Branch, fmt.Sprintf("Closes #%d; fixes #%d", n1, n2), first, true)
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("first handler did not take its issue lock")
	}
	go run(101, c2.Branch, fmt.Sprintf("Closes #%d; fixes #%d", n2, n1), second, false)
	want := fmt.Sprintf("claim-issue:%s#%d", w.repo, n1)
	for _, attempted := range []<-chan string{first, second} {
		select {
		case got := <-attempted:
			if got != want {
				t.Errorf("first lock = %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("handler never attempted its first issue lock")
		}
	}
	// A token releases the first handler; deferred close also unblocks failure paths.
	release <- struct{}{}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if attempts.Load() != 2 {
		t.Fatalf("handlers needed %d attempts (possible hidden deadlock retry)", attempts.Load())
	}
	w.requested(c1, false)
	w.requested(c2, false)
}

// A merge takes the agent's owner label off too: merged into a branch other than the default, the
// issue stays open, and it must not stay assigned to a claim that has ended.
func TestMergeRemovesTheAgentsLabel(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.poll()
	w.drain()
	if !slices.Contains(w.f.Issue(w.repo, n).Labels, "owner:"+w.agent) {
		t.Fatal("setup: the claim's label is not there")
	}
	w.finish(pr, true)
	if slices.Contains(w.f.Issue(w.repo, n).Labels, "owner:"+w.agent) {
		t.Fatal("the agent's label stayed after the merge")
	}
}

// `changes-requested` on a claim still working is the owner's label, waiting for the review: a
// release of that claim leaves it.
func TestReleaseOfAWorkingClaimLeavesTheOwnersLabel(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = append(is.Labels, "changes-requested")
		is.UpdatedAt = time.Now().UTC()
	})
	w.poll()
	if err := w.svc.Release(context.Background(), w.agent, c.ID, c.Fence, w.requestID(), ""); err != nil {
		t.Fatal(err)
	}
	w.drain()
	if !slices.Contains(w.f.Issue(w.repo, n).Labels, "changes-requested") {
		t.Fatal("the owner's changes-requested was removed with a working claim")
	}
}

// The PR opened, had changes requested and closed between two polls: the claim never looked like
// it was in review here, yet the round is over, so `changes-requested` goes with the claim.
func TestPRClosedBetweenPollsRemovesChangesRequested(t *testing.T) {
	w := newWorld(t)
	n := w.issue()
	c := w.claim(n)
	w.f.EditIssue(w.repo, n, func(is *fake.Issue) {
		is.Labels = append(is.Labels, "changes-requested")
		is.UpdatedAt = time.Now().UTC()
	})
	pr := w.pull(fmt.Sprintf("Closes #%d", n), c.Branch)
	w.finish(pr, false) // first seen already closed
	if slices.Contains(w.f.Issue(w.repo, n).Labels, "changes-requested") {
		t.Fatal("changes-requested stayed after the claim's PR closed")
	}
	w.count(1, `select count(*) from claims where id=$1::uuid and closed_at is not null`, c.ID)
}
