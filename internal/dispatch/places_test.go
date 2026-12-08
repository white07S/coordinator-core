package dispatch

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/budget"
	"github.com/white07S/coordinator-core/internal/claims"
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

// A claim in review holds its Touches until its pull request is merged: an overlapping issue
// waits, named by what it waits for, and one beside it starts.
func TestTouchesHeldInReview(t *testing.T) {
	w := newWorld(t)
	w.places(4, 0)
	w.issueIn(w.repo, 1, "S", "### Touches\n\ninternal\n")
	w.round()
	w.exec(`update claims set state = 'review', lease_until = null, pull_number = 31 where repo = $1 and issue = 1`, w.repo)
	w.issueIn(w.repo, 2, "S", "### Touches\n\ninternal/pricing\n")
	w.issueIn(w.repo, 3, "S", "### Touches\n\nsite/web\n")
	claimed := func() (issues []int) {
		w.one(`select array_agg(issue order by issue) from claims where repo = $1 and closed_at is null`, []any{&issues}, w.repo)
		return issues
	}
	w.round()
	if got := claimed(); !slices.Equal(got, []int{1, 3}) {
		t.Fatalf("claims with #1 in review: %v, want [1 3]", got)
	}
	var queue []claims.Queued
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
		queue, err = w.d.Queue(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	want := HoldTouches + ": the claim on #1 (pull request #31)"
	if !slices.ContainsFunc(queue, func(q claims.Queued) bool { return q.Repo == w.repo && q.Issue == 2 && q.Hold == want }) {
		t.Fatalf("queue %+v, want #2 held by %q", queue, want)
	}

	// A fix round of #1 does not wait for another claim in review, even one that overlaps.
	var first string
	w.one(`select id::text from claims where repo = $1 and issue = 1`, []any{&first}, w.repo)
	w.exec(`update claims set state = 'review', lease_until = null, pull_number = 33 where repo = $1 and issue = 3`, w.repo)
	w.exec(`update issues set body = E'### Touches\n\ninternal/api\n' where repo = $1 and number = 3`, w.repo)
	for inReview, want := range map[bool]bool{false: true, true: false} {
		if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			got, err := w.d.clearOf(ctx, tx, first, inReview)
			if got != want {
				t.Errorf("clear with inReview %v: %v, want %v", inReview, got, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var branch string
		if err := tx.QueryRow(ctx, `select branch from claims where repo = $1 and issue = 1`, w.repo).Scan(&branch); err != nil {
			return err
		}
		return w.svc.MergePull(ctx, tx, claims.Pull{Repo: w.repo, HeadRepo: w.repo, Issue: 1, Number: 31, Branch: branch, Cause: "t"})
	}); err != nil {
		t.Fatal(err)
	}
	w.round()
	if got := claimed(); !slices.Equal(got, []int{2, 3}) {
		t.Fatalf("claims after the merge: %v, want [2 3]", got)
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

// A full four-place machine keeps the 2/1/1 allocation across successive batches,
// including starts by different providers. Idle repositories lend their places.
func TestWeightedRepositoryStarts(t *testing.T) {
	for _, settings := range []struct {
		idle   bool
		places int
	}{{false, 4}, {true, 4}, {false, 1}, {false, 3}, {false, 5}} {
		idle, places := settings.idle, settings.places
		t.Run(fmt.Sprintf("idle=%v/places=%d", idle, places), func(t *testing.T) {
			w, other := twoRepos(t, 24)
			third := w.repo + "c"
			w.d.Places.Repo[third] = map[string]int{"claude": 2, "codex": 2}
			w.d.Places.Weight = map[string]int{strings.ToUpper(w.repo): 2}
			for i := 1; i <= 24; i++ {
				w.issueIn(third, i, "S", fmt.Sprintf("### Touches\n\npart/%d\n", i))
			}
			if idle {
				w.exec(`delete from board_items where repo = $1`, w.repo)
			}
			var busy int
			w.one(`select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`, []any{&busy})
			w.d.Places.Max = busy + places
			total := map[string]int{}
			admissions := 24
			if places == 5 {
				admissions = 20
			}
			for round := 0; round < admissions/places; round++ {
				w.round()
				starts := w.actions(w.sync(SyncRequest{}), "start")
				if len(starts) != places {
					t.Fatalf("round %d: %d starts, want %d", round, len(starts), places)
				}
				w.round() // full: nothing else can be admitted
				for _, a := range starts {
					total[a.Payload.Repo]++
					w.exec(`update claims set closed_at = now(), close_reason = 'merged', lease_until = null where session_id = $1::uuid`, a.SessionID)
					w.exec(`update dispatches set state = 'done', done_at = now() - interval '10 minutes' where session_id = $1::uuid`, a.SessionID)
					w.exec(`update sessions set gone_at = now(), state = 'ended', ended_at = now() where id = $1::uuid`, a.SessionID)
				}
			}
			want := map[string]int{w.repo: admissions / 2, other: admissions / 4, third: admissions / 4}
			if idle {
				want = map[string]int{other: 12, third: 12}
			}
			if fmt.Sprint(total) != fmt.Sprint(want) {
				t.Fatalf("starts %v, want %v", total, want)
			}
		})
	}
}

// A fix or paused session cannot bypass the repository selected for a free place.
func TestRepositoryShareBeforeResume(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			w := newWorld(t)
			w.issue(1, "S", "")
			sid, a := w.started()
			cid, _, _ := w.claimOf(sid)
			if paused {
				w.exec(`update claims set paused_at = now() where id = $1::uuid`, cid)
			} else {
				w.exec(`update claims set state = 'review', lease_until = null, pull_number = 7, changes_requested = true where id = $1::uuid`, cid)
				w.pulls.heads[a.Payload.Branch] = "aaa"
			}
			w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: sid, Alive: false}}})
			w.exec(`update dispatches set done_at = now() - interval '10 minutes' where session_id = $1::uuid`, sid)
			other := w.repo + "b"
			w.issueIn(other, 2, "S", "")
			w.d.Places.Repo[other] = map[string]int{"claude": 1}
			w.d.Places.Weight = map[string]int{other: 2}
			var busy int
			w.one(`select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`, []any{&busy})
			w.d.Places.Max = busy + 1
			w.round()
			starts := w.actions(w.sync(SyncRequest{}), "start")
			if len(starts) != 1 || starts[0].Payload.Repo != other {
				t.Fatalf("starts %+v; wanted the repository below its share", starts)
			}
		})
	}
}

func TestRepositoryShareBeforeReview(t *testing.T) {
	w, _ := reviewWorld(t)
	other := w.repo + "b"
	w.issueIn(other, 2, "S", "")
	w.d.Places.Repo[other] = map[string]int{"claude": 0, "codex": 1}
	w.d.Places.Weight = map[string]int{other: 2}
	var busy int
	w.one(`select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`, []any{&busy})
	w.d.Places.Max = busy + 1
	w.round()
	starts := w.actions(w.sync(SyncRequest{}), "start")
	if len(starts) != 1 || starts[0].Payload.Repo != other || starts[0].Payload.Review != nil {
		t.Fatalf("starts %+v; wanted new work in the repository below its share", starts)
	}
}

// With equal deficits, the repository already waiting wins, even if its name
// sorts later. Ending processes remain counted until the runner confirms them gone.
func TestRepositoryShareWaitAndEnding(t *testing.T) {
	w, other := twoRepos(t, 3)
	var busy int
	w.one(`select count(*) from sessions where started_by = 'dispatcher' and gone_at is null`, []any{&busy})
	w.d.Places.Max = busy + 1
	w.d.placeWaiting = map[string]time.Time{w.repo: time.Now(), other: time.Now().Add(-time.Hour)}
	w.round()
	starts := w.actions(w.sync(SyncRequest{}), "start")
	if len(starts) != 1 || starts[0].Payload.Repo != other {
		t.Fatalf("longest waiting repository lost: %+v", starts)
	}
	a := starts[0]
	w.exec(`update sessions set state = 'ended', ended_at = now() where id = $1::uuid`, a.SessionID)
	w.exec(`update dispatches set state = 'done', done_at = now() - interval '10 minutes' where session_id = $1::uuid`, a.SessionID)
	w.exec(`update claims set closed_at = now(), close_reason = 'merged', lease_until = null where session_id = $1::uuid`, a.SessionID)
	w.round()
	if starts := w.actions(w.sync(SyncRequest{}), "start"); len(starts) != 0 {
		t.Fatalf("started before process confirmed gone: %+v", starts)
	}
	w.exec(`update sessions set gone_at = now() where id = $1::uuid`, a.SessionID)
	w.round()
	starts = w.actions(w.sync(SyncRequest{}), "start")
	if len(starts) != 1 || starts[0].Payload.Repo != w.repo {
		t.Fatalf("repository waiting through the full machine lost: %+v", starts)
	}
}

// A reader asking for the queue while a round admits sessions sees every repository's places,
// not only those of the repository being admitted. The places here never fill.
func TestQueueDuringRound(t *testing.T) {
	w, other := twoRepos(t, 12)
	for _, repo := range []string{w.repo, other} {
		w.d.Places.Repo[repo] = map[string]int{"claude": 100, "codex": 100}
	}
	// The package's tests share a schema: hand out this one's starts, or the next test gets them.
	defer w.sync(SyncRequest{})
	done := make(chan error, 1)
	go func() { done <- w.d.Round(context.Background()) }()
	for {
		err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			queue, err := w.d.Queue(ctx, tx)
			for _, q := range queue {
				if (q.Repo == w.repo || q.Repo == other) && q.Hold == HoldPlace {
					t.Errorf("%s#%d: %q with places free", q.Repo, q.Issue, q.Hold)
				}
			}
			return err
		})
		if err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
			if t.Failed() {
				<-done
				return
			}
		}
	}
}
