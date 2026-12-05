package sweeps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

const validBody = "### Goal\n\nDo it\n\n### Context\n\nWhy\n\n### Requirements\n\n_No response_\n\n### Done when\n\n- [ ] Done\n\n### Not in scope\n\nNone\n\n### Blocked by\n\nnone\n\n### Type\n\nfeature\n\n### Size\n\nM\n\n### Who\n\nagents may take it\n\n### Prefers\n\nany\n\n### Model\n\n_No response_"

type env struct {
	t      *testing.T
	s      *store.Store
	f      *fake.GitHub
	lease  *leader.Lease
	client *github.Client
	name   string
	repos  []github.Repo
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, s: storetest.Open(t), f: fake.New(), name: storetest.Name(t)}
	t.Cleanup(e.f.Close)
	e.repos = []github.Repo{github.Repo(e.name + "/a"), github.Repo(e.name + "/b")}
	for _, repo := range e.repos {
		e.f.AddRepo(string(repo))
	}
	e.f.AddProject("PVT_test", e.name, 1, map[string][]string{"Status": {"Todo"}})
	e.client = github.New("test", github.Options{BaseURL: e.f.URL(), WriteSpacing: time.Millisecond})
	e.exec(`insert into leader(name) values($1)`, e.name)
	e.lease = leader.New(e.s, e.name, 5*time.Minute)
	if ok, err := e.lease.TryAcquire(context.Background()); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	t.Cleanup(func() {
		for _, table := range []string{"sweep_baselines", "sweep_decisions", "issues", "dependencies", "issue_state", "field_writes", "pull_requests", "audit_log"} {
			e.exec(`delete from `+table+` where repo like $1 || '/%'`, e.name)
		}
		e.exec(`delete from outbox where order_key like $1 || '/%'`, e.name)
		e.exec(`delete from cursors where repo like $1 || '/%'`, e.name)
		e.exec(`delete from inbox where source_id like $1 || '/%'`, e.name)
		e.exec(`delete from board_items where board=$1`, e.name+"/1")
		e.exec(`delete from leader where name=$1`, e.name)
	})
	e.sweep() // Establish the first-run floor before these tests create browser issues.
	return e
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) count(want int, sql string, args ...any) {
	e.t.Helper()
	var got int
	if err := e.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(&got)
	}); err != nil {
		e.t.Fatal(err)
	}
	if got != want {
		e.t.Fatalf("count=%d want %d: %s", got, want, sql)
	}
}

func (e *env) add(repo github.Repo, body string, labels ...string) issueRef {
	n := e.f.AddIssue(string(repo), "Task", labels...)
	e.f.EditIssue(string(repo), n, func(is *fake.Issue) { is.Body = body })
	return issueRef{string(repo), n}
}

func (e *env) edit(ref issueRef, fn func(*fake.Issue)) { e.f.EditIssue(ref.repo, ref.number, fn) }

func (e *env) link(ref issueRef, blockers ...issueRef) {
	ids := []int64{}
	for _, b := range blockers {
		ids = append(ids, e.f.Issue(b.repo, b.number).ID)
	}
	e.edit(ref, func(is *fake.Issue) { is.BlockedBy = ids })
}

// A new poller deliberately rebuilds every time, including after the sweep decision.
func (e *env) poll() {
	e.t.Helper()
	p := &poller.Poller{Store: e.s, Leader: e.lease, GitHub: e.client, Config: poller.Config{
		Repositories: e.repos, BoardLogin: e.name, BoardNumber: 1}}
	if err := p.Poll(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) sweeper() *Sweeper { return &Sweeper{Store: e.s, Leader: e.lease, Repositories: e.repos} }
func (e *env) sweep() {
	e.t.Helper()
	if err := e.sweeper().Sweep(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) drain() {
	e.t.Helper()
	w := &outbox.Worker{Store: e.s, Leader: e.lease, GitHub: e.client, Scopes: []string{e.name + "/"}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		did, err := w.DeliverOne(ctx)
		if err != nil {
			e.t.Fatal(err)
		}
		if !did {
			break
		}
	}
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%' and state<>'done'`, e.name)
}

func TestSweepsOnceAcrossRaceRestartAndReread(t *testing.T) {
	for _, kind := range []string{"unblocked", "cycle", "needs-template"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			target := e.add(e.repos[0], validBody, "owner:me", "urgent")
			var other issueRef
			rows := 2
			needle := "missing Task form sections:"
			switch kind {
			case "unblocked":
				other = e.add(e.repos[1], validBody)
				e.edit(other, func(is *fake.Issue) { is.State = "closed"; closed := time.Now(); is.ClosedAt = &closed })
				e.link(target, other)
				e.edit(target, func(is *fake.Issue) { is.Labels = append(is.Labels, "blocked") })
				needle = "Unblocked by " + other.String()
			case "cycle":
				other = e.add(e.repos[1], validBody)
				e.link(target, other)
				e.link(other, target)
				rows = 1
				needle = target.String() + " → " + other.String() + " → " + target.String()
			case "needs-template":
				e.edit(target, func(is *fake.Issue) { is.Body = "A browser issue without sections" })
			}
			e.poll()
			e.poll() // Dependency list must be newer than the cross-repository closure observation.
			start := make(chan struct{})
			errs := make(chan error, 2)
			for range 2 {
				go func() { <-start; errs <- e.sweeper().Sweep(context.Background()) }()
			}
			close(start)
			for range 2 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			// Recreated sweeper objects have no in-memory recollection of the decision.
			e.sweep()
			e.sweep()
			e.count(rows, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
			e.count(1, `select count(*) from sweep_decisions where repo like $1 || '/%'`, e.name)
			if len(e.f.Effects()) != 0 {
				t.Fatal("sweep called GitHub before outbox delivery")
			}
			e.drain()
			got := e.f.Issue(target.repo, target.number)
			if len(got.Comments) != 1 || !strings.Contains(got.Comments[0].Body, needle) || !strings.Contains(got.Comments[0].Body, "<!-- coordinator:sweep:") {
				t.Fatalf("comments: %+v", got.Comments)
			}
			if !slices.Contains(got.Labels, "owner:me") || !slices.Contains(got.Labels, "urgent") || slices.Contains(got.Labels, "blocked") {
				t.Fatalf("labels: %v", got.Labels)
			}
			if slices.Contains(got.Labels, "needs-template") != (kind == "needs-template") {
				t.Fatalf("labels: %v", got.Labels)
			}
			if kind == "cycle" && len(e.f.Issue(other.repo, other.number).Comments) != 0 {
				t.Fatal("cycle reported on multiple issues")
			}
			effects := len(e.f.Effects())
			// Retention of done outbox rows is not the once mechanism. Even after they are
			// removed and the mirror is rebuilt, a decision must never enqueue another row.
			e.exec(`delete from outbox where order_key like $1 || '/%'`, e.name)
			if kind == "cycle" {
				e.link(target)
				e.poll()
				e.sweep()
				e.link(target, other)
			}
			e.edit(target, func(is *fake.Issue) {
				is.UpdatedAt = time.Now().Add(time.Second)
				switch kind {
				case "unblocked":
					is.Labels = append(is.Labels, "blocked") // reread of pre-delivery state
				case "needs-template":
					is.Labels = []string{"owner:me", "urgent"}
					is.Body = "Changed, still missing sections"
				}
			})
			e.poll()
			e.sweep()
			e.sweep()
			e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
			e.drain()
			if len(e.f.Effects()) != effects {
				t.Fatal("repeat sweep wrote again")
			}
		})
	}
}

func TestUnblockWaitsForEveryKnownClosedBlocker(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], validBody, "blocked")
	b := e.add(e.repos[1], validBody)
	c := e.add(e.repos[1], validBody)
	e.edit(b, func(is *fake.Issue) { is.State = "closed"; closed := time.Now(); is.ClosedAt = &closed })
	e.link(a, b, c)
	e.poll()
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	// Without an issue row, the edge still records this blocker as open.
	e.exec(`delete from issues where repo=$1 and number=$2`, c.repo, c.number)
	e.sweep()
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.edit(c, func(is *fake.Issue) {
		is.State = "closed"
		closed := time.Now()
		is.ClosedAt = &closed
		is.UpdatedAt = time.Now().Add(time.Second)
	})
	e.poll()
	e.poll()
	e.sweep()
	e.sweep()
	// Two causes, two comments, but a single convergent label write.
	e.count(3, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.drain()
	got := e.f.Issue(a.repo, a.number)
	if slices.Contains(got.Labels, "blocked") || len(got.Comments) != 2 {
		t.Fatalf("issue: %+v", got)
	}
	for _, b := range []issueRef{b, c} {
		if !slices.ContainsFunc(got.Comments, func(c fake.Comment) bool { return strings.HasPrefix(c.Body, "Unblocked by "+b.String()+"\n") }) {
			t.Errorf("missing cause %s", b)
		}
	}
}

func TestTemplateExclusionsAndScope(t *testing.T) {
	e := newEnv(t)
	e.add(e.repos[0], validBody)
	e.add(e.repos[0], "intake body\n"+outbox.Marker("intake:example"))
	closed := e.add(e.repos[0], "no sections", "blocked")
	e.edit(closed, func(is *fake.Issue) { is.State = "closed"; closed := time.Now(); is.ClosedAt = &closed })
	pr := e.add(e.repos[0], "PR without sections", "blocked")
	e.edit(pr, func(is *fake.Issue) { is.IsPR = true; is.HeadRef = "branch" })
	e.add(e.repos[1], "outside watched scope")
	positive := e.add(e.repos[0], "browser issue without sections")
	e.poll()
	s := e.sweeper()
	s.Repositories = e.repos[:1]
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.count(2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.drain()
	got := e.f.Issue(positive.repo, positive.number)
	if !slices.Contains(got.Labels, "needs-template") || len(got.Comments) != 1 ||
		!strings.Contains(got.Comments[0].Body, "then remove the needs-template label") {
		t.Fatalf("positive control: %+v", got)
	}
}

func TestNotLeaderDecidesNothing(t *testing.T) {
	e := newEnv(t)
	e.add(e.repos[0], "missing sections")
	e.poll()
	// An acquired but expired lease exercises the database guard, not just fence==0.
	e.exec(`update leader set lease_until=now()-interval '1 second' where name=$1`, e.name)
	if err := e.sweeper().Sweep(context.Background()); !errors.Is(err, leader.ErrNotLeader) {
		t.Fatalf("error: %v", err)
	}
	e.count(0, `select count(*) from sweep_decisions where repo like $1 || '/%'`, e.name)
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
}

func TestDecisionRollsBackWithEnqueue(t *testing.T) {
	e := newEnv(t)
	a := e.add(e.repos[0], "missing sections")
	e.poll()
	// The field generation cannot be advanced: fail after recording the cause, inside Enqueue.
	e.exec(`insert into issue_state(repo,issue,generation) values($1,$2,9223372036854775807)`, a.repo, a.number)
	if err := e.sweeper().Sweep(context.Background()); err == nil {
		t.Fatal("expected generation overflow")
	}
	e.count(0, `select count(*) from sweep_decisions where repo like $1 || '/%'`, e.name)
	e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
	e.exec(`update issue_state set generation=0 where repo=$1 and issue=$2`, a.repo, a.number)
	e.sweep()
	e.drain()
	if len(e.f.Issue(a.repo, a.number).Comments) != 1 {
		t.Fatal("retry lost its decision")
	}
}

func TestTaskSectionsMatchForm(t *testing.T) {
	// The repository's own Task form; the newer sections are optional, in order (Layer only matters
	// where a project is split into a core and a site).
	form, err := os.ReadFile("../../.github/ISSUE_TEMPLATE/task.yml")
	if err != nil {
		t.Fatal(err)
	}
	var sections []string
	for _, match := range regexp.MustCompile(`(?m)^      label: (.+)$`).FindAllStringSubmatch(string(form), -1) {
		sections = append(sections, match[1])
	}
	want := slices.Clone(taskSections)
	for _, n := range newerSections {
		if slices.Contains(sections, n) {
			want = append(want, n)
		}
	}
	if !slices.Equal(sections, want) || !slices.Contains(sections, "Touches") {
		t.Fatalf("form sections %v differ from sweep %v", sections, want)
	}
}

func TestMissingSections(t *testing.T) {
	if got := missingSections(validBody); len(got) != 0 {
		t.Fatal(got)
	}
	for _, section := range taskSections {
		t.Run(section, func(t *testing.T) {
			body := strings.Replace(validBody, "### "+section+"\n", "### Wrong heading\n", 1)
			if got := missingSections(body); !slices.Equal(got, []string{section}) {
				t.Fatal(got)
			}
		})
	}
	for _, fence := range []string{"```", "~~~~"} {
		if got := missingSections(fence + "markdown\n" + validBody + "\n" + fence); !slices.Equal(got, taskSections) {
			t.Fatal(got)
		}
	}
}

func TestCyclesGroupMembersAndIgnoreTails(t *testing.T) {
	ref := func(n int) issueRef { return issueRef{"o/r", n} }
	makeIssue := func(n int, next ...int) issue {
		is := issue{ref: ref(n)}
		for _, b := range next {
			is.blockers = append(is.blockers, blocker{ref: ref(b)})
		}
		return is
	}
	// Two cycles sharing a vertex form one group; the tail is excluded. A self-loop is
	// another group. Each report includes every member and one actual cycle.
	issues := []issue{makeIssue(1, 2, 3), makeIssue(2, 1), makeIssue(3, 1), makeIssue(4, 1), makeIssue(5, 5)}
	got, err := cycleDecisions(context.Background(), issues)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("cycles: %+v", got)
	}
	for i, path := range []string{"o/r#1 → o/r#2 → o/r#1", "o/r#5 → o/r#5"} {
		if !strings.Contains(got[i].comment, path) {
			t.Fatalf("cycle %d: %s", i, got[i].comment)
		}
	}
	if !strings.Contains(got[0].comment, "o/r#1, o/r#2, o/r#3") || !strings.Contains(got[0].comment, "This group is reported once.") {
		t.Fatalf("incomplete group report: %s", got[0].comment)
	}
	// Change the example cycle but keep the same strongly connected membership.
	issues[0].blockers = []blocker{{ref: ref(3)}}
	issues[2].blockers = []blocker{{ref: ref(2)}}
	slices.Reverse(issues)
	for i := range issues {
		slices.Reverse(issues[i].blockers)
	}
	again, err := cycleDecisions(context.Background(), issues)
	if err != nil {
		t.Fatal(err)
	}
	for i := range got {
		if got[i].cause != again[i].cause {
			t.Fatal("cycle identity depends on iteration order")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cycleDecisions(ctx, issues); !errors.Is(err, context.Canceled) {
		t.Fatal(fmt.Sprint(err))
	}
}

func TestCycleSearchHandlesLayeredAcyclicGraph(t *testing.T) {
	// Each layer has two routes to the next. Enumerating all paths would explore 2^32
	// possibilities; a linear traversal must finish without enumerating those paths.
	var issues []issue
	for n := range 64 {
		is := issue{ref: issueRef{"o/r", n + 1}}
		if n < 62 {
			for _, next := range []int{(n/2+1)*2 + 1, (n/2+1)*2 + 2} {
				is.blockers = append(is.blockers, blocker{ref: issueRef{"o/r", next}})
			}
		}
		issues = append(issues, is)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := cycleDecisions(ctx, issues)
	if err != nil || len(got) != 0 {
		t.Fatalf("acyclic graph: %d cycles, %v", len(got), err)
	}
}
