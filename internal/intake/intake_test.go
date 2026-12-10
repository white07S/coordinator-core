package intake

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/requests"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

func uuid() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type testEnv struct {
	t                  *testing.T
	s                  *Service
	f                  *fake.GitHub
	w                  *outbox.Worker
	agent, repo, other string
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	db := storetest.Open(t)
	f := fake.New()
	t.Cleanup(f.Close)
	name := storetest.Name(t)
	repo := "t/" + name
	other := repo + "-other"
	f.AddRepo(repo)
	f.AddRepo(other)
	fields := map[string][]string{"Project": {"Coordinator", "Shop"}, "Status": {"Backlog", "Todo"}, "Size": {"S", "M", "L"}}
	f.AddProject("P", name, 7, fields)
	field := func(n string) board.Field {
		opts := map[string]string{}
		for _, v := range fields[n] {
			opts[v] = fake.OptionID(n, v)
		}
		return board.Field{ID: fake.FieldID(n), Options: opts}
	}
	service, err := New(db, []string{repo, other}, board.IDs{ProjectID: "P", Login: name, Number: 7, ProjectName: "Coordinator", Project: field("Project"), Status: field("Status"), Size: field("Size"),
		Projects: map[string]string{other: "Shop"}})
	if err != nil {
		t.Fatal(err)
	}
	service.Wait = 0
	e := &testEnv{t: t, s: service, f: f, agent: name, repo: repo, other: other}
	e.exec(`insert into leader(name) values($1)`, name)
	lease := leader.New(db, name, 10*time.Minute)
	if ok, err := lease.TryAcquire(context.Background()); err != nil || !ok {
		t.Fatalf("leader %v %v", ok, err)
	}
	e.w = &outbox.Worker{Store: db, GitHub: github.New("test", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond}), Leader: lease, Settle: time.Millisecond}
	service.GitHub = e.w.GitHub
	t.Cleanup(func() {
		e.exec(`delete from intake_edges where request_id in(select request_id from intake where repo=any($1))`, service.Repositories)
		e.exec(`delete from intake where repo=any($1)`, service.Repositories)
		e.exec(`delete from requests where agent=$1`, name)
		e.exec(`delete from outbox where payload->>'repo'=any($1)`, service.Repositories)
		for _, table := range []string{"dependencies", "issues", "issue_state", "field_writes", "audit_log"} {
			e.exec(`delete from `+table+` where repo=any($1)`, service.Repositories)
		}
		e.exec(`delete from leader where name=$1`, name)
	})
	return e
}
func (e *testEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if err := e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { _, err := tx.Exec(ctx, sql, args...); return err }); err != nil {
		e.t.Fatal(err)
	}
}
func (e *testEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	err := e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error { return tx.QueryRow(ctx, sql, args...).Scan(&n) })
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}
func (e *testEnv) task() Task {
	// A title of its own: tasks alike would now be refused or flagged as duplicates.
	return Task{RequestID: uuid(), Repository: e.repo, Title: "Task " + uuid(), Goal: "Do it", Context: "Why now", DoneWhen: "- [ ] Works", NotInScope: "Other work", BlockedBy: "none", Type: "feature", Size: "M", Who: "agents may take it"}
}
func (e *testEnv) submit(task Task) Result {
	e.t.Helper()
	r, err := e.s.Submit(context.Background(), e.agent, task)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// With ready from an allowed agent, the task is created in Todo, says whose approval it
// was, and its ready mark is bound to its Status write.
func TestReadyTaskCreatedInTodo(t *testing.T) {
	e := newEnv(t)
	e.s.ReadyAgents = []string{e.agent}
	task := e.task()
	task.Ready = &Ready{By: "owner", Via: "planning session", Ref: "https://github.com/o/r/issues/1#issuecomment-1"}
	if r := e.submit(task); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(task.RequestID)
	if err := e.s.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.drainFollowups()
	r := e.submit(task)
	if r.Status != "created" {
		t.Fatal(r)
	}
	is := e.f.Issue(e.repo, r.Number)
	if got := e.f.ItemValue("P", is.NodeID, "Status"); got != "Todo" {
		t.Errorf("Status=%s", got)
	}
	if n := e.count(`select count(*) from ready_marks m join outbox o on o.idem_key = m.outbox_key and o.field = 'board:Status'
		where m.repo = $1 and m.issue = $2 and m.via = 'planning session'`, e.repo, r.Number); n != 1 {
		t.Fatalf("%d ready marks bound to the Status write", n)
	}
	if n := e.count(`select count(*) from outbox where order_key = $1 || '#' || $2::text and kind = 'comment'
		and payload::text like '%approved for Todo by the owner%'`, e.repo, r.Number); n != 1 {
		t.Fatalf("%d approval comments", n)
	}
}

// A task with no Touches is taken, with a warning that empty means everything, kept on a retry;
// one that lists its paths has none.
func TestEmptyTouchesFlagged(t *testing.T) {
	e := newEnv(t)
	for _, empty := range []string{"", "_No response_", "none"} {
		task := e.task()
		task.Touches = empty
		for range 2 {
			if r := e.submit(task); r.Status != "accepted_pending" || !strings.Contains(r.Warning, "means everything") {
				t.Fatalf("Touches %q: %+v", empty, r)
			}
		}
	}
	task := e.task()
	task.Touches = "internal/outbox/"
	if r := e.submit(task); r.Status != "accepted_pending" || r.Warning != "" {
		t.Fatalf("with Touches: %+v", r)
	}
}

// Only the agents allowed to may pass the owner's approval: others refused, nothing created.
func TestReadyFromAWorkerRefused(t *testing.T) {
	e := newEnv(t)
	e.s.ReadyAgents = []string{"a-maintainer"}
	task := e.task()
	task.Ready = &Ready{By: "owner", Via: "lead", Ref: "https://github.com/o/r/issues/1#issuecomment-2"}
	if r := e.submit(task); r.Status != "refused" || !strings.Contains(r.Reason, "may not mark a task ready") {
		t.Fatalf("%+v", r)
	}
}

func (e *testEnv) mirror(repo string, n int) {
	is := e.f.Issue(repo, n)
	e.exec(`insert into issues(repo,number,database_id,node_id,title,body,state,labels,is_pr,created_at,updated_at) values($1,$2,$3,$4,$5,$6,$7,$8,false,$9,$10)`, repo, n, is.ID, is.NodeID, is.Title, is.Body, is.State, []string{}, is.CreatedAt, is.UpdatedAt)
}
func (e *testEnv) deliverCreation(id string) {
	e.t.Helper()
	e.w.Scopes = []string{"intake:" + id}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := e.w.DeliverOne(context.Background()); err != nil {
			e.t.Fatal(err)
		}
		if e.count(`select count(*) from outbox where idem_key=$1 and state='done'`, creationKey(id)) == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatal("creation did not settle")
}
func (e *testEnv) drainFollowups() {
	e.t.Helper()
	e.w.Scopes = []string{e.repo}
	for i := 0; i < 60; i++ {
		did, err := e.w.DeliverOne(context.Background())
		if err != nil {
			e.t.Fatal(err)
		}
		if !did {
			return
		}
	}
	e.t.Fatal("followups did not drain")
}

func TestRefusals(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		name, reason string
		edit         func(*Task)
	}{
		{"repository", "missing required section: Repository", func(t *Task) { t.Repository = "" }},
		{"title", "missing required section: Title", func(t *Task) { t.Title = " " }},
		{"goal", "missing required section: Goal", func(t *Task) { t.Goal = "" }},
		{"context", "missing required section: Context", func(t *Task) { t.Context = "_No response_" }},
		{"done", "missing required section: Done when", func(t *Task) { t.DoneWhen = "" }},
		{"scope", "missing required section: Not in scope", func(t *Task) { t.NotInScope = "" }},
		{"blockers", "missing required section: Blocked by", func(t *Task) { t.BlockedBy = "" }},
		{"type", "missing required section: Type", func(t *Task) { t.Type = "" }},
		{"size", "missing required section: Size", func(t *Task) { t.Size = "" }},
		{"who", "missing required section: Who", func(t *Task) { t.Who = "" }},
		{"checkbox", "at least one checkbox", func(t *Task) { t.DoneWhen = "Works" }},
		{"empty checkbox", "at least one checkbox", func(t *Task) { t.DoneWhen = "- [ ] " }},
		{"large", "size L", func(t *Task) { t.Size = "L" }},
		{"unwatched", "not watched", func(t *Task) { t.Repository = "elsewhere/unwatched" }},
		{"invalid type", "invalid Type", func(t *Task) { t.Type = "typo" }},
		{"invalid size", "invalid Size", func(t *Task) { t.Size = "XL" }},
		{"invalid who", "invalid Who", func(t *Task) { t.Who = "robot" }},
		{"invalid prefers", "invalid Prefers", func(t *Task) { t.Prefers = "typo" }},
		{"invalid status", "invalid Status", func(t *Task) { t.Status = "Done" }},
		{"bad blocker", "invalid issue reference", func(t *Task) { t.BlockedBy = "12" }},
		{"unknown blocker", "not in the mirror", func(t *Task) { t.BlockedBy = "#999" }},
		{"self dependency", "dependency cycle", func(t *Task) { t.BlockedBy = "request:" + t.RequestID }},
		{"bad request ref", "invalid pending task reference", func(t *Task) { t.BlockedBy = "request:no" }},
		{"bad parent", "invalid issue reference", func(t *Task) { t.Parent = "no" }},
		{"unknown child", "not in the mirror", func(t *Task) { t.Size = "L"; t.SubIssues = []string{"#999"} }},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			task := e.task()
			tt.edit(&task)
			r := e.submit(task)
			if r.Status != "refused" || !strings.Contains(r.Reason, tt.reason) {
				t.Fatalf("%+v, want %s", r, tt.reason)
			}
			if again := e.submit(task); again != r {
				t.Fatalf("same retry changed: %+v", again)
			}
			task.Goal = "changed on retry"
			_, err := e.s.Submit(context.Background(), e.agent, task)
			transient := tt.name == "unwatched" || strings.HasPrefix(tt.name, "unknown")
			if transient {
				if err != nil {
					t.Fatal(err)
				}
				if n := e.count(`select count(*) from requests where request_id=$1`, task.RequestID); n != 0 {
					t.Fatal("transient refusal persisted")
				}
			} else if !errors.Is(err, requests.ErrRequestReused) {
				t.Fatalf("changed retry error=%v", err)
			}
		})
	}
	if n := e.count(`select count(*) from intake where repo=$1`, e.repo); n != 0 {
		t.Fatalf("%d refused tasks accepted", n)
	}
	task := e.task()
	task.RequestID = "bad"
	if _, err := e.s.Submit(context.Background(), e.agent, task); err == nil {
		t.Fatal("invalid UUID accepted")
	}
}

func TestCycleAcrossRepositories(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	b.Repository = e.other
	a.BlockedBy = "request:" + b.RequestID
	if r := e.submit(a); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(a.RequestID)
	created := e.submit(a)
	n := e.f.AddIssue(e.other, "Existing cross-repo issue")
	e.mirror(e.other, n)
	// The owner has made the existing issue depend on A while A's link to B is still pending.
	e.exec(`insert into dependencies(repo,issue,blocker_repo,blocker_issue) values($1,$2,$3,$4)`, e.other, n, e.repo, created.Number)
	b.BlockedBy = fmt.Sprintf("#%d", n)
	r := e.submit(b)
	path := fmt.Sprintf("request:%s → %s#%d → %s#%d → request:%s", b.RequestID, e.other, n, e.repo, created.Number, b.RequestID)
	if r.Status != "refused" || r.Reason != "dependency cycle: "+path {
		t.Fatalf("got %+v; want %s", r, path)
	}
}

func TestRacingSubmitsCycleLock(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	b.Repository = e.other
	a.BlockedBy = "request:" + b.RequestID
	b.BlockedBy = "request:" + a.RequestID
	locked, release, lockErr := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		lockErr <- e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	type answer struct {
		result Result
		err    error
	}
	results := make(chan answer, 2)
	var started sync.WaitGroup
	started.Add(2)
	for _, task := range []Task{a, b} {
		go func() {
			started.Done()
			r, err := e.s.Submit(context.Background(), e.agent, task)
			results <- answer{r, err}
		}()
	}
	started.Wait()
	// A submission must wait for the graph lock even if it sees no existing edge yet. Removing
	// FOR UPDATE is detected deterministically here, independently of scheduler luck in the race.
	var early *answer
	select {
	case r := <-results:
		early = &r
	case <-time.After(time.Second):
	}
	close(release)
	if err := <-lockErr; err != nil {
		t.Fatal(err)
	}
	accepted, refused := 0, 0
	answers := []answer{}
	if early != nil {
		answers = append(answers, *early)
	}
	for len(answers) < 2 {
		answers = append(answers, <-results)
	}
	for _, a := range answers {
		if a.err != nil {
			t.Fatal(a.err)
		}
		switch a.result.Status {
		case "accepted_pending":
			accepted++
		case "refused":
			refused++
			if !strings.Contains(a.result.Reason, "dependency cycle") {
				t.Fatal(a.result)
			}
		default:
			t.Fatal(a.result)
		}
	}
	if early != nil {
		t.Errorf("submit passed while graph_lock was held: %+v", early)
	}
	if accepted != 1 || refused != 1 {
		t.Fatalf("accepted=%d refused=%d", accepted, refused)
	}
}

func TestAcceptedTaskAndFollowupsOnceAcrossRestart(t *testing.T) {
	e := newEnv(t)
	parent := e.f.AddIssue(e.repo, "parent")
	child := e.f.AddIssue(e.repo, "child")
	blocker := e.f.AddIssue(e.other, "blocker")
	e.mirror(e.repo, parent)
	e.mirror(e.repo, child)
	e.mirror(e.other, blocker)
	task := e.task()
	task.Size = "L"
	task.Who = "human only"
	task.Parent = fmt.Sprintf("#%d", parent)
	task.SubIssues = []string{fmt.Sprintf("#%d", child)}
	task.BlockedBy = fmt.Sprintf("%s#%d", e.other, blocker)
	task.Prefers = "codex"
	task.Model = "worker-model"
	task.Requirements = "Keep the contract"
	r := e.submit(task)
	if r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(task.RequestID)
	// Restart between creation and followups: no transient callback or handler state is needed.
	restarted, err := New(e.s.Store, e.s.Repositories, e.s.Board)
	if err != nil {
		t.Fatal(err)
	}
	restarted.Wait = 0
	// All scanners select the unfinished row before any processor may lock it.
	arrived, release := make(chan struct{}, 8), make(chan struct{})
	restarted.beforeAdvanceLock = func() { arrived <- struct{}{}; <-release }
	errs := make(chan error, 8)
	for range 8 {
		go func() { errs <- restarted.Advance(context.Background()) }()
	}
	for range 8 {
		<-arrived
	}
	close(release)
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	restarted.beforeAdvanceLock = nil
	if n := e.count(`select count(*) from outbox where payload->>'repo'=any($1)`, e.s.Repositories); n != 10 {
		t.Fatalf("followups repeated: %d rows, want 10", n)
	}
	e.drainFollowups()
	r = e.submit(task)
	if r.Status != "created" || r.Number == 0 {
		t.Fatal(r)
	}
	is := e.f.Issue(e.repo, r.Number)
	for _, label := range []string{"type:feature", "who:human-only"} {
		if !slices.Contains(is.Labels, label) {
			t.Errorf("missing %s: %v", label, is.Labels)
		}
	}
	if !slices.Equal(is.BlockedBy, []int64{e.f.Issue(e.other, blocker).ID}) {
		t.Errorf("blockers %v", is.BlockedBy)
	}
	if !slices.Equal(is.SubIssues, []int64{e.f.Issue(e.repo, child).ID}) {
		t.Errorf("children %v", is.SubIssues)
	}
	if !slices.Equal(e.f.Issue(e.repo, parent).SubIssues, []int64{is.ID}) {
		t.Error("not linked to parent")
	}
	for field, value := range map[string]string{"Project": "Coordinator", "Status": "Backlog", "Size": "L"} {
		if got := e.f.ItemValue("P", is.NodeID, field); got != value {
			t.Errorf("%s=%s", field, got)
		}
	}
	for _, text := range []string{"### Prefers\n\ncodex", "### Model\n\nworker-model", "### Requirements\n\nKeep the contract", outbox.Marker(creationKey(task.RequestID))} {
		if !strings.Contains(is.Body, text) {
			t.Errorf("body missing %q", text)
		}
	}
	if n := e.count(`select count(*) from outbox where payload->>'repo'=any($1) and state<>'done'`, e.s.Repositories); n != 0 {
		t.Fatalf("%d writes unfinished", n)
	}
	// Reservations remain across stale polls until a delivered edge is positively observed.
	if n := e.count(`select count(*) from intake_edges where request_id=$1`, task.RequestID); n != 1 {
		t.Fatal("reservation disappeared before observation")
	}
	e.exec(`insert into dependencies(repo,issue,blocker_repo,blocker_issue) values($1,$2,$3,$4)`, e.repo, r.Number, e.other, blocker)
	if err := restarted.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`select count(*) from intake_edges where request_id=$1`, task.RequestID); n != 0 {
		t.Fatal("observed reservation not retired")
	}
}

func TestSubmitRetryCreatesOnce(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost_reply_%v", lost), func(t *testing.T) {
			e := newEnv(t)
			task := e.task()
			if lost {
				e.f.DropNextReplies(1)
			}
			var wg sync.WaitGroup
			results := make(chan Result, 12)
			errs := make(chan error, 12)
			for range 12 {
				wg.Go(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					r, err := e.s.Submit(ctx, e.agent, task)
					results <- r
					errs <- err
				})
			}
			wg.Wait()
			close(results)
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			for r := range results {
				if r.Status != "accepted_pending" {
					t.Fatal(r)
				}
			}
			if n := e.count(`select count(*) from outbox where idem_key=$1`, creationKey(task.RequestID)); n != 1 {
				t.Fatalf("%d creation writes", n)
			}
			e.deliverCreation(task.RequestID)
			first := e.submit(task)
			task.Title = "retry must not replace the title"
			for range 3 {
				if _, err := e.s.Submit(context.Background(), e.agent, task); !errors.Is(err, requests.ErrRequestReused) {
					t.Fatalf("changed retry error=%v", err)
				}
			}
			if e.f.Issue(e.repo, first.Number).Title == task.Title {
				t.Fatal("retry changed title")
			}
			created := 0
			for _, effect := range e.f.Effects() {
				if effect.Kind == "issue" {
					created++
				}
			}
			if created != 1 {
				t.Fatalf("created %d issues: %v", created, e.f.Effects())
			}
			if _, err := e.s.Submit(context.Background(), "another-agent", task); err == nil {
				t.Fatal("another agent reused request")
			}
		})
	}
}

func TestBoundedWaitReturnsNumber(t *testing.T) {
	e := newEnv(t)
	e.s.Wait = 2 * time.Second
	task := e.task()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.w.Scopes = []string{"intake:" + task.RequestID}
	e.w.Idle = time.Millisecond
	done := make(chan struct{})
	go func() { defer close(done); _ = e.w.Run(ctx) }()
	r, err := e.s.Submit(ctx, e.agent, task)
	cancel()
	<-done
	if err != nil || r.Status != "created" || r.Number <= 0 {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestPendingReferenceResolvesAfterRestart(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	a.BlockedBy = "request:" + b.RequestID
	if r := e.submit(a); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(a.RequestID)
	if err := e.s.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.count(`select count(*) from intake where request_id=$1 and followups_enqueued`, a.RequestID) != 0 {
		t.Fatal("followups ran without blocker's issue id")
	}
	if r := e.submit(b); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(b.RequestID)
	s, _ := New(e.s.Store, e.s.Repositories, e.s.Board)
	if err := s.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.drainFollowups()
	ar, br := e.submit(a), e.submit(b)
	if !slices.Equal(e.f.Issue(e.repo, ar.Number).BlockedBy, []int64{e.f.Issue(e.repo, br.Number).ID}) {
		t.Fatal("pending reference not linked")
	}
}

// Several scanners may select the same unfinished row before any one commits. The locked
// recheck must still suppress every later field generation, even with that stale selection.
func TestFollowupsLockedRecheck(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	e.submit(task)
	e.deliverCreation(task.RequestID)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() { errs <- e.s.advanceOne(context.Background(), task.RequestID) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// One creation, one board add, three fields and one type label.
	if n := e.count(`select count(*) from outbox where payload->>'repo'=$1`, e.repo); n != 6 {
		t.Fatalf("followups allocated extra generations: got %d rows, want 6", n)
	}
}

// A creation can be visible to the mirror while the outbox is still recovering its lost reply.
// A numeric reference to that issue must reach the request's reserved outgoing dependencies.
func TestCycleAfterLostCreationReplyMirrored(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	b.Repository = e.other
	a.BlockedBy = "request:" + b.RequestID
	if r := e.submit(a); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.f.DropNextReplies(1)
	e.w.Scopes = []string{"intake:" + a.RequestID}
	if did, err := e.w.DeliverOne(context.Background()); err != nil || !did {
		t.Fatalf("creation: %v %v", did, err)
	}
	if e.count(`select count(*) from outbox where idem_key=$1 and state='done'`, creationKey(a.RequestID)) != 0 {
		t.Fatal("test needs an unknown creation outcome")
	}
	var number int
	for _, effect := range e.f.Effects() {
		if effect.Kind == "issue" {
			number = effect.Number
		}
	}
	if number == 0 {
		t.Fatal("creation did not reach GitHub")
	}
	e.mirror(e.repo, number)
	b.BlockedBy = fmt.Sprintf("%s#%d", e.repo, number)
	r := e.submit(b)
	if r.Status != "refused" || !strings.Contains(r.Reason, "dependency cycle") {
		t.Fatalf("lost receipt hid a cycle: %+v", r)
	}
}

// An issue gets its own repository's Project value, as the repositories file declares it, not the
// coordinator's; a repository without one gets project_name.
func TestProjectOfRepository(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	task.Repository = e.other
	if r := e.submit(task); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.deliverCreation(task.RequestID)
	r := e.submit(task)
	if r.Status != "created" {
		t.Fatal(r)
	}
	if err := e.s.Advance(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.w.Scopes = []string{e.other}
	for i := 0; i < 60; i++ {
		did, err := e.w.DeliverOne(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	if got := e.f.ItemValue("P", e.f.Issue(e.other, r.Number).NodeID, "Project"); got != "Shop" {
		t.Fatalf("Project=%q", got)
	}
	if got := e.s.Board.ProjectOf(e.repo); got != "Coordinator" {
		t.Fatalf("fallback %q", got)
	}
}

// A repository's Project that the board has no option for is refused at start.
func TestProjectOptionRequired(t *testing.T) {
	ids := board.IDs{ProjectID: "P", ProjectName: "Coordinator", Projects: map[string]string{"o/r": "Nope"},
		Project: board.Field{ID: "F", Options: map[string]string{"Coordinator": "1"}},
		Status:  board.Field{ID: "S", Options: map[string]string{"Backlog": "1", "Todo": "2"}},
		Size:    board.Field{ID: "Z", Options: map[string]string{"S": "1", "M": "2", "L": "3"}}}
	if _, err := New(nil, []string{"o/r"}, ids); err == nil {
		t.Fatal("an unknown Project option accepted")
	}
}
