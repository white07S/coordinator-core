package intake

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

// formBody is an issue body as the Task form writes it, in the browser or through intake.
func formBody(goal, context string) string {
	return "### Goal\n\n" + goal + "\n\n### Context\n\n" + context +
		"\n\n### Requirements\n\n_No response_\n\n### Done when\n\n- [ ] Works\n\n### Not in scope\n\nOther work"
}

// mirrorIssue puts an issue into the mirror, as the poller would.
func (e *testEnv) mirrorIssue(number int, title, body, state string, pr bool) {
	e.t.Helper()
	e.exec(`insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
		values ($1, $2::int, $2::int, 'I_' || $2::text, $3, $4, $5, '{}', $6, now(), now())`, e.repo, number, title, body, state, pr)
}

// score is what production computes for a mirrored (title, body) against a new (title, goal):
// the same goal extraction and the same score expression.
func (e *testEnv) score(oldTitle, oldBody, newTitle, newGoal string) float64 {
	e.t.Helper()
	var s float64
	err := e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select `+scoreSQL+` from (select $1::text as title, `+goalOf("$4::text")+` as goal) x`,
			oldTitle, newTitle, newGoal, oldBody).Scan(&s)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *testEnv) withTitle(title, goal string) Task {
	t := e.task()
	t.Title, t.Goal = title, goal
	return t
}

func TestExactTitleIsRefusedInItsRepository(t *testing.T) {
	e := newEnv(t)
	e.mirrorIssue(900, "Store: schema & migrations!", formBody("Tables", "x"), "open", false)
	task := e.withTitle("store schema migrations", "Something else entirely")
	r := e.submit(task)
	if r.Status != "refused" || !strings.Contains(r.Reason, "#900") || !strings.Contains(r.Reason, "same title") {
		t.Fatalf("%+v", r)
	}
	if e.count(`select count(*) from requests where request_id = $1::uuid`, task.RequestID) != 0 {
		t.Fatal("a duplicate refusal was stored under the request id")
	}
	// The same title in another watched repository is a question, not a refusal.
	other := e.withTitle("store schema migrations", "Something else entirely")
	other.Repository = e.other
	if r := e.submit(other); r.Status != "accepted_pending" || !strings.Contains(r.PossibleDuplicateOf, "#900") {
		t.Fatalf("another repository: %+v", r)
	}
}

// Closed issues and pull requests are never candidates.
func TestClosedIssuesAndPullRequestsAreNotCandidates(t *testing.T) {
	e := newEnv(t)
	e.mirrorIssue(904, "Ship the poller", formBody("Ship it", "x"), "closed", false)
	e.mirrorIssue(905, "Ship the poller", formBody("Ship it", "x"), "open", true)
	if r := e.submit(e.withTitle("Ship the poller", "Ship it")); r.Status != "accepted_pending" || r.PossibleDuplicateOf != "" {
		t.Fatalf("%+v", r)
	}
}

// Above Refuse: refused; between Flag and Refuse: accepted and flagged; below Flag: accepted. The
// thresholds are set around the real score (production's own extraction and expression), so the
// rules are tested, not pg_trgm's numbers.
func TestSimilarityBands(t *testing.T) {
	oldTitle, oldBody := "Release dead and stalled sessions", formBody("A session that died gives its issue back", "Split out of an earlier task.")
	newTitle, newGoal := "Release the dead and stalled session", "A dead session gives the issue back"
	for _, band := range []string{"refuse", "flag", "plain"} {
		t.Run(band, func(t *testing.T) {
			e := newEnv(t)
			e.mirrorIssue(901, oldTitle, oldBody, "open", false)
			sc := e.score(oldTitle, oldBody, newTitle, newGoal)
			if sc < 0.2 || sc > 0.95 {
				t.Fatalf("setup: score %.2f", sc)
			}
			switch band {
			case "refuse":
				e.s.Duplicates = Duplicates{Refuse: sc - 0.01, Flag: sc - 0.1, Floor: 0.1}
			case "flag":
				e.s.Duplicates = Duplicates{Refuse: sc + 0.01, Flag: sc - 0.01, Floor: 0.1}
			case "plain":
				e.s.Duplicates = Duplicates{Refuse: sc + 0.2, Flag: sc + 0.1, Floor: 0.1}
			}
			r := e.submit(e.withTitle(newTitle, newGoal))
			switch {
			case band == "refuse" && (r.Status != "refused" || !strings.Contains(r.Reason, "#901")),
				band == "flag" && (r.Status != "accepted_pending" || !strings.Contains(r.PossibleDuplicateOf, "#901")),
				band == "plain" && (r.Status != "accepted_pending" || r.PossibleDuplicateOf != ""):
				t.Fatalf("%s at score %.2f: %+v", band, sc, r)
			}
		})
	}
}

// Short, generic titles alike with unrelated goals are not refused at the default thresholds.
func TestGenericTitlesWithOtherGoalsAreNotRefused(t *testing.T) {
	e := newEnv(t)
	e.mirrorIssue(906, "Update development dependencies", formBody("Bump the Python packages in requirements-dev.txt", "x"), "open", false)
	if r := e.submit(e.withTitle("Update development dependency", "Move the Go modules to their latest minor versions")); r.Status == "refused" {
		t.Fatalf("refused on a generic title alone: %+v", r)
	}
}

// The Goal is the Goal section only: a task whose goal matches an issue's, with another title and
// a long, different rest of the body, is judged the same before and after the issue is mirrored.
func TestGoalIsTheGoalSection(t *testing.T) {
	e := newEnv(t)
	goal := "Every agent session that stops sending heartbeats gives its issue back within fifteen minutes"
	first := e.withTitle("Lease expiry for sessions", goal)
	first.Context = strings.Repeat("Unrelated context about deployment, DNS and backups. ", 30)
	if r := e.submit(first); r.Status != "accepted_pending" {
		t.Fatalf("first: %+v", r)
	}
	second := e.withTitle("Sessions lose their lease", goal)
	before := e.submit(second) // against the pending task (its goal from the task)
	e.exec(`delete from requests where request_id = $1::uuid`, second.RequestID)
	n := e.settle(first.RequestID)
	e.mirror(e.repo, n)       // now against the mirrored issue (its goal from the body)
	second.RequestID = uuid() // a new submission of the same task
	after := e.submit(second)
	if before.Status != after.Status || (before.PossibleDuplicateOf == "") != (after.PossibleDuplicateOf == "") {
		t.Fatalf("before mirroring %+v, after %+v", before, after)
	}
	if before.Status == "accepted_pending" && before.PossibleDuplicateOf == "" {
		t.Fatalf("a task with the same goal was not even flagged: %+v", before)
	}
}

// A creation that went dead is no candidate: the task can be submitted again.
func TestDeadCreationIsNoCandidate(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	if r := e.submit(task); r.Status != "accepted_pending" {
		t.Fatal(r)
	}
	e.exec(`update outbox set state = 'dead' where idem_key = $1`, creationKey(task.RequestID))
	again := e.withTitle(task.Title, task.Goal)
	if r := e.submit(again); r.Status != "accepted_pending" {
		t.Fatalf("resubmitting after a dead creation: %+v", r)
	}
}

// A flagged task ends on GitHub with `possible-duplicate` and exactly one comment naming the
// candidate, however often the follow-ups run (and across a restart).
func TestFlaggedTaskIsLabelledAndNamedOnce(t *testing.T) {
	e := newEnv(t)
	oldTitle, oldBody := "Poller mirrors the watched repositories", formBody("The mirror is never more than a minute old", "x")
	e.mirrorIssue(902, oldTitle, oldBody, "open", false)
	task := e.withTitle("Poller mirrors watched repository", "Mirror never older than a minute")
	sc := e.score(oldTitle, oldBody, task.Title, task.Goal)
	e.s.Duplicates = Duplicates{Refuse: 0.99, Flag: sc - 0.01, Floor: 0.1}
	if r := e.submit(task); r.PossibleDuplicateOf == "" {
		t.Fatalf("not flagged: %+v (score %.2f)", r, sc)
	}
	n := e.settle(task.RequestID)
	restarted, _ := New(e.s.Store, e.s.Repositories, e.s.Board)
	for range 2 {
		if err := restarted.Advance(context.Background()); err != nil {
			t.Fatal(err)
		}
		e.drainFollowups()
	}
	is := e.f.Issue(e.repo, n)
	comments := 0
	for _, c := range is.Comments {
		if strings.Contains(c.Body, "Possibly a duplicate of") && strings.Contains(c.Body, "#902") {
			comments++
		}
	}
	if comments != 1 || !contains(is.Labels, "possible-duplicate") {
		t.Fatalf("labels %v, %d comments (want 1)", is.Labels, comments)
	}
}

// Two identical tasks at once: the check runs under graph_lock, so the second waits and sees the
// first. The hook makes the first wait inside the lock for the second: without the lock both
// would be checked together, both accepted, and this test would fail.
func TestRacingDuplicatesAcceptOne(t *testing.T) {
	e := newEnv(t)
	title := "Task " + uuid()
	var mu sync.Mutex
	arrived := 0
	second := make(chan struct{})
	e.s.beforeDuplicateCheck = func() {
		mu.Lock()
		arrived++
		n := arrived
		mu.Unlock()
		if n == 1 {
			select { // wait for the second to reach the check too (it cannot, while we hold the lock)
			case <-second:
			case <-time.After(500 * time.Millisecond):
			}
		} else {
			close(second)
		}
	}
	var wg sync.WaitGroup
	results := make(chan Result, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.s.Submit(context.Background(), e.agent, e.withTitle(title, "Do it"))
			if err != nil {
				t.Error(err)
			}
			results <- r
		}()
	}
	wg.Wait()
	close(results)
	accepted, refused := 0, 0
	for r := range results {
		if r.Status == "accepted_pending" {
			accepted++
		} else if r.Status == "refused" && strings.Contains(r.Reason, "same title") {
			refused++
		}
	}
	if accepted != 1 || refused != 1 {
		t.Fatalf("accepted %d, refused as duplicate %d", accepted, refused)
	}
}

// Every score at or above the floor is logged, and only those.
func TestScoresAreLogged(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	e.s.Log = slog.New(slog.NewTextHandler(&buf, nil))
	e.mirrorIssue(903, "Wire the parts into one program", formBody("One program", "x"), "open", false)
	e.mirrorIssue(907, "Quarterly tax report", formBody("Accounting", "x"), "open", false)
	e.s.Duplicates = Duplicates{Refuse: 0.99, Flag: 0.98, Floor: 0.2}
	e.submit(e.withTitle("Wire the parts into a single program", "One program"))
	out := buf.String()
	if !strings.Contains(out, "#903") || strings.Contains(out, "#907") {
		t.Fatalf("want #903 logged and #907 not:\n%s", out)
	}
}

func TestNormalTitle(t *testing.T) {
	for in, want := range map[string]string{
		"Store: schema & migrations!": "store schema migrations",
		"  Ünïcode   Ümlauts ":        "ünïcode ümlauts",
		"#12 → #15":                   "12 15",
	} {
		if got := normalTitle(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// settle delivers a task's creation, runs its follow-ups and delivers them; it returns the issue.
func (e *testEnv) settle(requestID string) int {
	e.t.Helper()
	e.deliverCreation(requestID)
	if err := e.s.Advance(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	e.drainFollowups()
	var n int
	if err := e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select issue_number from intake where request_id = $1::uuid`, requestID).Scan(&n)
	}); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func contains(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

// A watched repository outside the write scope: the task is refused with the reason, and not
// stored (the owner's switch may make it writable). A creation held before is reported failed.
func TestUnwritableRepositoryIsRefused(t *testing.T) {
	e := newEnv(t)
	scoped := e.s.Store.WithSession(store.Session{Deployment: "test", WriteScope: `[{"repository": "` + e.repo + `", "only_label": "e2e-test"}]`})
	e.s.Store = scoped
	task := e.task()
	task.Repository = e.other // watched, not in the scope
	r := e.submit(task)
	if r.Status != "refused" || !strings.Contains(r.Reason, "does not write in "+e.other) {
		t.Fatalf("%+v", r)
	}
	if e.count(`select count(*) from requests where request_id = $1::uuid`, task.RequestID) != 0 {
		t.Fatal("the refusal was stored")
	}
	ok := e.task() // the repository in the scope: accepted (a new issue is inside)
	if r := e.submit(ok); r.Status != "accepted_pending" {
		t.Fatalf("in scope: %+v", r)
	}
	e.exec(`update outbox set state = 'held' where idem_key = $1`, creationKey(ok.RequestID))
	if r := e.submit(ok); r.Status != "failed" || !strings.Contains(r.Reason, "held") {
		t.Fatalf("a held creation: %+v", r)
	}
}

// The coordinator's own split parts (agent SplitAgent) are not compared with their parent or
// each other: the parts of a split look like the whole and like each other. Anyone else
// naming a parent is checked as usual, so naming the original as parent dodges nothing.
func TestSplitPartsAreNotDuplicatesOfTheirParent(t *testing.T) {
	e := newEnv(t)
	e.mirrorIssue(910, "Ship the poller", formBody("Ship it", "x"), "open", false)
	splitter := e.agent
	e.agent = SplitAgent
	part := e.withTitle("Ship the poller", "Ship it")
	part.Parent = "#910"
	if r := e.submit(part); r.Status != "accepted_pending" || r.PossibleDuplicateOf != "" {
		t.Fatalf("a part of #910: %+v", r)
	}
	sibling := e.withTitle("Ship the poller", "Ship it")
	sibling.Parent = e.repo + "#910" // the same parent, written in full
	if r := e.submit(sibling); r.Status != "accepted_pending" || r.PossibleDuplicateOf != "" {
		t.Fatalf("its sibling: %+v", r)
	}
	e.agent = splitter
	dodge := e.withTitle("Ship the poller", "Ship it")
	dodge.Parent = "#910"
	if r := e.submit(dodge); r.Status != "refused" {
		t.Fatalf("another agent naming the original as parent: %+v", r)
	}
}
