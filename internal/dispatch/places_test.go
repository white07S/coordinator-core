package dispatch

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/budget"
)

// twoRepos is a world with a Codex worker too and a second repository, each with 2 Claude and 2
// Codex places, and n issues in each touching paths of their own.
func twoRepos(t *testing.T, n int) (w *world, other string) {
	t.Helper()
	w = newWorld(t)
	other = w.repo + "b"
	codex := strings.TrimSuffix(w.worker, "-claude") + "-codex"
	w.exec(`insert into agents (name, provider, token_hash) values ($1, 'codex', $2)`, codex, []byte(codex))
	w.d.Workers["codex"] = Worker{Agent: codex}
	w.d.Places = Places{Max: 10000, Repo: map[string]map[string]int{w.repo: {"claude": 2, "codex": 2}, other: {"claude": 2, "codex": 2}},
		Review: map[string]map[string]int{w.repo: {"claude": 1, "codex": 1}, other: {"claude": 1, "codex": 1}}}
	for _, repo := range []string{w.repo, other} {
		for i := 1; i <= n; i++ {
			w.issueIn(repo, i, "S", fmt.Sprintf("### Goal\n\nx\n\n### Touches\n\npart/%d\n\n### Type\n\nchore\n", i))
		}
	}
	return w, other
}

// started counts the starts handed out now, by repository and provider.
func (w *world) startedBy(repos ...string) map[string]int {
	w.t.Helper()
	out := map[string]int{}
	for _, a := range w.actions(w.sync(SyncRequest{}), "start") {
		if slices.Contains(repos, a.Payload.Repo) {
			out[a.Payload.Repo+" "+a.Payload.Provider]++
		}
	}
	return out
}

// Two repositories each run 2 Claude and 2 Codex sessions at once, and no more.
func TestPlacesPerRepository(t *testing.T) {
	w, other := twoRepos(t, 5)
	w.round()
	w.round()
	got := w.startedBy(w.repo, other)
	want := map[string]int{w.repo + " claude": 2, w.repo + " codex": 2, other + " claude": 2, other + " codex": 2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("starts %v, want %v", got, want)
	}
}

// The machine's cap holds whatever the repositories allow: every dispatcher session not gone
// counts, the other provider's too.
func TestMachineCap(t *testing.T) {
	w, other := twoRepos(t, 5)
	var busy int
	w.one(`select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`, []any{&busy})
	w.d.Places.Max = busy + 3
	w.round()
	w.round()
	total := 0
	for _, n := range w.startedBy(w.repo, other) {
		total += n
	}
	if total != 3 {
		t.Fatalf("%d sessions under a cap of 3 more", total)
	}
}

// Touches: an issue whose paths overlap a running claim's waits; one beside it starts; an
// issue with none is the whole repository, so it waits for everything, and nothing starts beside it.
func TestTouchesOverlap(t *testing.T) {
	w := newWorld(t)
	w.places(4, 0)
	w.issueIn(w.repo, 1, "S", "### Touches\n\ninternal\n")
	w.issueIn(w.repo, 2, "S", "### Touches\n\ninternal/pricing\n")
	w.issueIn(w.repo, 3, "S", "### Touches\n\nsite/web\n")
	w.issueIn(w.repo, 4, "S", "### Goal\n\nno touches\n")
	w.round()
	var issues []int
	for _, a := range w.actions(w.sync(SyncRequest{}), "start") {
		issues = append(issues, a.Payload.Issue)
	}
	slices.Sort(issues)
	if fmt.Sprint(issues) != "[1 3]" {
		t.Fatalf("started %v, want [1 3]", issues)
	}

	// An issue with no Touches running: nothing starts beside it.
	w2 := newWorld(t)
	w2.places(4, 0)
	w2.issueIn(w2.repo, 1, "S", "### Goal\n\nno touches\n")
	w2.issueIn(w2.repo, 2, "S", "### Touches\n\nsite/web\n")
	w2.round()
	if starts := w2.actions(w2.sync(SyncRequest{}), "start"); len(starts) != 1 || starts[0].Payload.Issue != 1 {
		t.Fatalf("beside the whole repository: %+v", starts)
	}
}

// The budget still decides: over its routine limit a provider starts nothing in any
// repository; with its usage unknown, one session of it in all, not one per repository.
func TestBudgetOverPlaces(t *testing.T) {
	w, other := twoRepos(t, 3)
	delete(w.d.Workers, "codex")
	w.svc.Budget = &budget.Policy{StaleAfter: 20 * time.Minute, Providers: map[string]budget.Limits{
		"claude": {Windows: []string{"weekly"}, Routine: 65, Urgent: 95}}}
	t.Cleanup(func() { w.exec(`delete from usage_readings where provider = 'claude' and used_percent = 95`) })
	w.exec(`delete from usage_readings where provider = 'claude'`)
	w.exec(`insert into usage_readings (provider, window_name, window_minutes, used_percent, resets_at, measured_at)
		values ('claude', 'weekly', 10080, 95, now() + interval '2 days', now())`)
	w.round()
	if got := w.startedBy(w.repo, other); len(got) != 0 {
		t.Fatalf("over the limit: %v", got)
	}
	// Unknown: no reading at all. Other tests' claude claims left in the shared schema would count
	// as working: they are closed first (this package's tests run one at a time).
	w.exec(`delete from usage_readings where provider = 'claude'`)
	w.exec(`update claims c set closed_at = now(), close_reason = 'released', lease_until = null
		 from agents a where a.name = c.agent and a.provider = 'claude' and c.closed_at is null and c.agent <> $1`, w.worker)
	w.round()
	w.round()
	total := 0
	for _, n := range w.startedBy(w.repo, other) {
		total += n
	}
	if total != 1 {
		t.Fatalf("%d claude sessions with its usage unknown, want 1 in all", total)
	}
}

// Urgent work overlapping a running routine claim, with a place free: the claim in its way
// is paused (not merely the one started last), and the urgent issue starts once it is gone.
func TestUrgentOverlapPauses(t *testing.T) {
	w := newWorld(t)
	w.places(3, 0)
	w.issueIn(w.repo, 50, "S", "### Touches\n\ncore/a\n")
	w.issueIn(w.repo, 51, "S", "### Touches\n\ncore/b\n")
	w.round()
	var inWay, other string
	for _, a := range w.actions(w.sync(SyncRequest{}), "start") {
		w.sync(SyncRequest{Done: []DoneReport{{ID: a.ID, OK: true}}, Sessions: []SessionReport{{SessionID: a.SessionID, Alive: true, Activity: "busy"}}})
		if a.Payload.Issue == 50 {
			inWay = a.SessionID
		} else {
			other = a.SessionID
		}
	}
	if inWay == "" || other == "" {
		t.Fatal("setup: both routine issues not started")
	}
	// 51 started after 50: the one started last is not the one in the way.
	w.exec(`update claims set opened_at = now() - interval '1 hour' where session_id = $1::uuid`, inWay)
	w.issueIn(w.repo, 52, "S", "### Touches\n\ncore/a/x\n")
	w.exec(`update issues set labels = '{urgent}' where repo = $1 and number = 52`, w.repo)
	w.exec(`update dispatches set done_at = now() - interval '10 minutes'`) // not a quick death
	w.round()
	resp := w.sync(SyncRequest{})
	if ends := w.actions(resp, "end"); len(ends) != 1 || ends[0].SessionID != inWay || len(w.actions(resp, "start")) != 0 {
		t.Fatalf("pause: %+v", resp)
	}
	w.round() // its session not gone yet: the urgent issue waits, a place free or not
	if starts := w.actions(w.sync(SyncRequest{}), "start"); len(starts) != 0 {
		t.Fatalf("started beside a paused session still running: %+v", starts)
	}
	w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: inWay, Alive: false}}})
	w.round()
	if starts := w.actions(w.sync(SyncRequest{}), "start"); len(starts) != 1 || starts[0].Payload.Issue != 52 {
		t.Fatalf("the urgent issue: %+v", starts)
	}
}

// Urgent work blocked by work this agent may not pause (another provider's): nothing is
// paused, since a pause would not let it start and would be undone each round.
func TestUrgentBlockedByOthersPausesNothing(t *testing.T) {
	w := newWorld(t)
	w.places(1, 0)
	w.issueIn(w.repo, 60, "S", "### Touches\n\ncore/a\n")
	w.round()
	for _, a := range w.actions(w.sync(SyncRequest{}), "start") {
		w.sync(SyncRequest{Done: []DoneReport{{ID: a.ID, OK: true}}, Sessions: []SessionReport{{SessionID: a.SessionID, Alive: true, Activity: "busy"}}})
	}
	// Another provider's claim on core/b.
	other := w.worker + "-other"
	w.exec(`insert into agents (name, provider, token_hash) values ($1, 'codex', $2)`, other, []byte(other))
	w.issueIn(w.repo, 61, "S", "### Touches\n\ncore/b\n")
	w.exec(`insert into claims (repo, issue, agent, state, lease_until) values ($1, 61, $2, 'working', now() + interval '10 minutes')`, w.repo, other)
	w.issueIn(w.repo, 62, "S", "### Touches\n\ncore/b/x\n")
	w.exec(`update issues set labels = '{urgent}' where repo = $1 and number = 62`, w.repo)
	w.exec(`update dispatches set done_at = now() - interval '10 minutes'`)
	w.round()
	resp := w.sync(SyncRequest{})
	if ends, starts := w.actions(resp, "end"), w.actions(resp, "start"); len(ends) != 0 || len(starts) != 0 {
		t.Fatalf("paused or started: ends %+v starts %+v", ends, starts)
	}
}
