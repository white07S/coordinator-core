package splits

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

var good = []SubTask{
	{Title: "Part one", Goal: "Do one.", DoneWhen: "- [ ] one done", Size: "S", Type: "feature"},
	{Title: "Part two", Goal: "Do two.", DoneWhen: "- [ ] two done", Size: "M", Type: "chore"},
}

func TestCheck(t *testing.T) {
	if err := Check(good); err != nil {
		t.Fatal(err)
	}
	for name, ts := range map[string][]SubTask{
		"one":      good[:1],
		"no box":   {good[0], {Title: "x", Goal: "y", DoneWhen: "done", Size: "S", Type: "bug"}},
		"size L":   {good[0], {Title: "x", Goal: "y", DoneWhen: "- [ ] z", Size: "L", Type: "bug"}},
		"bad type": {good[0], {Title: "x", Goal: "y", DoneWhen: "- [ ] z", Size: "S", Type: "epic"}},
		"no title": {good[0], {Title: " ", Goal: "y", DoneWhen: "- [ ] z", Size: "S", Type: "bug"}},
		"too many": {good[0], good[0], good[0], good[0], good[0], good[0], good[0]},
	} {
		if Check(ts) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

type fakeIntake struct {
	got     []intake.Task
	pending bool
	refuse  bool
	next    int
	after   func() // runs after each created part
}

func (f *fakeIntake) Submit(_ context.Context, agent string, task intake.Task) (intake.Result, error) {
	f.got = append(f.got, task)
	if f.pending {
		return intake.Result{Status: "accepted_pending"}, nil
	}
	if f.refuse {
		return intake.Result{Status: "refused", Reason: "outside the write scope"}, nil
	}
	f.next++
	if f.after != nil {
		f.after()
	}
	return intake.Result{Status: "created", Number: 100 + f.next}, nil
}

type world struct {
	t     *testing.T
	s     *store.Store
	repo  string
	board string
	lease *leader.Lease
}

func newWorld(t *testing.T) *world {
	t.Helper()
	s := storetest.OpenSchema(t, "test_splits")
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	name := fmt.Sprintf("s%x", b)
	w := &world{t: t, s: s, repo: "t/" + name, board: "user:" + name + "/1"}
	for n, size := range map[int]string{1: "L", 2: "M", 3: "L"} {
		w.exec(`insert into issues (repo, number, database_id, node_id, title, body, state, labels, is_pr, created_at, updated_at)
			values ($1, $2::int, $2::int, 'I_' || $1 || $2::text, 'Big work', '### Goal\n\nAll of it', 'open', '{}', false, now(), now())`, w.repo, n)
		fields, _ := json.Marshal(map[string]any{"Status": map[string]any{"Name": "Backlog"}, "Size": map[string]any{"Name": size}})
		w.exec(`insert into board_items (board, item_id, repo, number, fields, position, updated_at)
			values ($1, 'PVTI_' || $2 || $3::text, $2, $3::int, $4, $3::int, now())`, w.board, w.repo, n, string(fields))
	}
	w.exec(`update issues set labels = '{who:human-only}' where repo = $1 and number = 3`, w.repo)
	w.exec(`insert into leader (name) values ($1)`, name)
	w.lease = leader.New(s, name, time.Minute)
	if ok, err := w.lease.TryAcquire(context.Background()); !ok || err != nil {
		t.Fatalf("lease %v %v", ok, err)
	}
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

func (w *world) tx(fn func(ctx context.Context, tx pgx.Tx) error) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, fn); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) comments() string {
	var out []string
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select payload->'args'->>'body' from outbox where order_key = $1 and kind = 'comment' order by id`, w.repo+"#1")
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return strings.Join(out, "\n---\n")
}

// An L issue (not human-only, not M) gets a draft asked for once; a bad answer is asked for again
// and after the last attempt fails, said on the issue; a good one is posted; /split-ok approves it;
// the creator makes the sub-issues through intake, each with the parent, once.
func TestSplit(t *testing.T) {
	w := newWorld(t)
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: &fakeIntake{}, SubIssues: noSubs}
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	var jobs []Job
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
	if len(jobs) != 1 || jobs[0].Issue != 1 || jobs[0].Title != "Big work" || !strings.Contains(jobs[0].Body, "All of it") {
		t.Fatalf("jobs %+v", jobs)
	}
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
	if len(jobs) != 0 {
		t.Fatalf("handed out twice: %+v", jobs)
	}
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return Record(ctx, tx, w.board, Report{Repo: w.repo, Issue: 1, Attempt: 1, Tasks: good[:1]}, nil)
	})
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
	if len(jobs) != 1 {
		t.Fatalf("a bad draft is asked for again: %+v", jobs)
	}
	var reply string
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		reply, err = Approve(ctx, tx, w.board, w.repo, 1)
		return
	})
	if !strings.Contains(reply, "still being drafted") {
		t.Fatalf("%s", reply)
	}
	w.tx(func(ctx context.Context, tx pgx.Tx) error { // the first take's answer again (a lost reply): ignored
		return Record(ctx, tx, w.board, Report{Repo: w.repo, Issue: 1, Attempt: 1, Tasks: good}, nil)
	})
	if got := w.comments(); strings.Contains(got, "Say `/split-ok`") {
		t.Fatalf("a stale answer was recorded:\n%s", got)
	}
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return Record(ctx, tx, w.board, Report{Repo: w.repo, Issue: 1, Attempt: jobs[0].Attempt, Tasks: good}, nil)
	})
	if got := w.comments(); !strings.Contains(got, "1. **Part one** (S, feature)") || !strings.Contains(got, "- [ ] two done") ||
		!strings.Contains(got, "Say `/split-ok`") {
		t.Fatalf("proposal comment:\n%s", got)
	}
	w.exec(`update issues set state = 'closed' where repo = $1 and number = 1`, w.repo)
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		reply, err = Approve(ctx, tx, w.board, w.repo, 1)
		return
	})
	if !strings.Contains(reply, "not now: the issue is closed") {
		t.Fatalf("closed: %s", reply)
	}
	w.exec(`update issues set state = 'open' where repo = $1 and number = 1`, w.repo)
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		reply, err = Approve(ctx, tx, w.board, w.repo, 1)
		return
	})
	if !strings.Contains(reply, "creating the 2 sub-issues") {
		t.Fatalf("%s", reply)
	}
	refusing := &fakeIntake{refuse: true} // a refusal that passes: tried again, not the end
	c.Intake = refusing
	if err := c.Round(context.Background()); err != nil || len(refusing.got) != 1 {
		t.Fatalf("refused: %v %+v", err, refusing.got)
	}
	if got := w.comments(); strings.Contains(got, "The split stopped") {
		t.Fatalf("one refusal ended the split:\n%s", got)
	}
	f := &fakeIntake{pending: true}
	c.Intake = f
	if err := c.Round(context.Background()); err != nil || len(f.got) != 1 {
		t.Fatalf("pending: %v %+v", err, f.got)
	}
	f.pending = false
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.got) != 3 || f.got[0].RequestID != f.got[1].RequestID || f.got[1].RequestID == f.got[2].RequestID ||
		f.got[1].Parent != "#1" || f.got[1].Status != "Backlog" || f.got[2].Title != "Part two" || f.got[2].Size != "M" {
		t.Fatalf("submitted %+v", f.got)
	}
	if err := c.Round(context.Background()); err != nil || len(f.got) != 3 {
		t.Fatalf("created again: %v %d", err, len(f.got))
	}
	if got := w.comments(); !strings.Contains(got, "Split as proposed: #101, #102") {
		t.Fatalf("applied comment:\n%s", got)
	}
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) {
		reply, err = Approve(ctx, tx, w.board, w.repo, 1)
		return
	})
	if !strings.Contains(reply, "already approved") {
		t.Fatalf("%s", reply)
	}
	var rows int
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from split_proposals where repo = $1`, w.repo).Scan(&rows)
	})
	if rows != 1 {
		t.Fatalf("drafts for the M or the human-only issue: %d", rows)
	}
}

func noSubs(context.Context, string, int) (int, error) { return 0, nil }

// The drafter failing (not logged in, a timeout) spends no attempt and says nothing on the issue:
// it is taken again after ten minutes. Three answers without a usable draft fail the proposal,
// said on the issue.
func TestSplitFails(t *testing.T) {
	w := newWorld(t)
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: &fakeIntake{}, SubIssues: noSubs}
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	take := func() []Job {
		var jobs []Job
		w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
		return jobs
	}
	for i := 0; i < maxAttempts+1; i++ {
		jobs := take()
		if len(jobs) != 1 {
			t.Fatalf("drafter error %d: %+v", i+1, jobs)
		}
		w.tx(func(ctx context.Context, tx pgx.Tx) error {
			return Record(ctx, tx, w.board, Report{Repo: w.repo, Issue: 1, Attempt: jobs[0].Attempt, Error: "sudo: a password is required"}, nil)
		})
		if again := take(); len(again) != 0 {
			t.Fatalf("taken again at once: %+v", again)
		}
		w.exec(`update split_proposals set taken_at = now() - interval '11 minutes' where repo = $1`, w.repo)
	}
	if got := w.comments(); got != "" {
		t.Fatalf("the drafter's errors were said on the issue: %s", got)
	}
	// A late copy of an earlier take's error changes nothing: takes are numbered apart from attempts.
	var before int
	w.one(`select attempts from split_proposals where repo = $1`, &before, w.repo)
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return Record(ctx, tx, w.board, Report{Repo: w.repo, Issue: 1, Attempt: 1, Error: "sudo: a password is required"}, nil)
	})
	var after int
	w.one(`select attempts from split_proposals where repo = $1`, &after, w.repo)
	if after != before {
		t.Fatalf("a stale report changed the attempts: %d -> %d", before, after)
	}
	for i := 0; i < maxAttempts; i++ {
		jobs := take()
		if len(jobs) != 1 {
			t.Fatalf("attempt %d: %+v", i+1, jobs)
		}
		// An unusable answer, as the runner reports it (no JSON), or as it arrives (a failed check).
		r := Report{Repo: w.repo, Issue: 1, Attempt: jobs[0].Attempt, Tasks: good[:1]}
		if i == 0 {
			r = Report{Repo: w.repo, Issue: 1, Attempt: jobs[0].Attempt, Error: "the answer holds no JSON array", Unusable: true}
		}
		w.tx(func(ctx context.Context, tx pgx.Tx) error { return Record(ctx, tx, w.board, r, nil) })
	}
	if got := w.comments(); !strings.Contains(got, "no split could be drafted (the draft: 1 sub-issues") {
		t.Fatalf("%s", got)
	}
}

// Text the owner would not see or that would notify people is never posted: control characters,
// HTML comments, @mentions.
func TestCheckRefusesHiddenText(t *testing.T) {
	for _, bad := range []string{"a\x00b", "see <!-- coordinator:intake:x:create -->", "ping @someone"} {
		tasks := []SubTask{good[0], good[1]}
		tasks[0].Goal = bad
		if err := Check(tasks); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := Check(good); err != nil {
		t.Fatal(err)
	}
}

// An issue with sub-issues already gets no draft; three takes never answered fail, said on the
// issue; a split approved, then the issue resized, stops before creating anything.
func TestSplitGuards(t *testing.T) {
	w := newWorld(t)
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: &fakeIntake{},
		SubIssues: func(context.Context, string, int) (int, error) { return 2, nil }}
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	var jobs []Job
	w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
	if len(jobs) != 0 || w.comments() != "" {
		t.Fatalf("drafted an issue with sub-issues: %+v %q", jobs, w.comments())
	}
	w.exec(`delete from split_proposals where repo = $1`, w.repo)
	c.SubIssues = noSubs
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxAttempts; i++ {
		w.tx(func(ctx context.Context, tx pgx.Tx) (err error) { jobs, err = Take(ctx, tx, w.board); return })
		if len(jobs) != 1 {
			t.Fatalf("take %d: %+v", i+1, jobs)
		}
		w.exec(`update split_proposals set taken_at = now() - interval '11 minutes' where repo = $1`, w.repo)
	}
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := w.comments(); !strings.Contains(got, "no split could be drafted (no answer)") {
		t.Fatalf("%q", got)
	}
	// Approved, then resized to M: the creator stops, said on the issue, nothing submitted.
	w.exec(`update split_proposals set state = 'approved', tasks = $2 where repo = $1`, w.repo, mustJSON(good))
	w.exec(`update board_items set fields = jsonb_set(fields, '{Size,Name}', '"M"') where repo = $1 and number = 1`, w.repo)
	f := &fakeIntake{}
	c.Intake = f
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.got) != 0 || !strings.Contains(w.comments(), "The split stopped: the issue is no longer size L") {
		t.Fatalf("resized: %+v %q", f.got, w.comments())
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// A refusal that keeps coming ends the split after a few rounds, said on the issue.
func TestSplitStopsAfterRepeatedRefusals(t *testing.T) {
	w := newWorld(t)
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: &fakeIntake{refuse: true}, SubIssues: noSubs}
	w.exec(`insert into split_proposals (repo, issue, state, tasks, checked) values ($1, 1, 'approved', $2, true)`,
		w.repo, `[{"title":"a","goal":"g","done_when":"- [ ] x","size":"S","type":"feature"}]`)
	for i := 0; i < maxAttempts; i++ {
		if err := c.Round(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select state from split_proposals where repo = $1 and issue = 1`, w.repo).Scan(&state)
	})
	if got := w.comments(); state != "failed" || !strings.Contains(got, "The split stopped: at sub-issue 1 intake said refused") {
		t.Fatalf("%s:\n%s", state, got)
	}
}

// An issue closed while its parts are being made stops the split before the next part.
func TestSplitStopsWhenTheIssueCloses(t *testing.T) {
	w := newWorld(t)
	f := &fakeIntake{}
	f.after = func() { w.exec(`update issues set state = 'closed' where repo = $1 and number = 1`, w.repo) }
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: f, SubIssues: noSubs}
	w.exec(`insert into split_proposals (repo, issue, state, tasks, checked) values ($1, 1, 'approved', $2, true)`, w.repo,
		`[{"title":"a","goal":"g","done_when":"- [ ] x","size":"S","type":"feature"},{"title":"b","goal":"g","done_when":"- [ ] y","size":"S","type":"chore"}]`)
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := w.comments(); len(f.got) != 1 || !strings.Contains(got, "The split stopped: the issue is closed. Created so far: #101") {
		t.Fatalf("%d submitted:\n%s", len(f.got), got)
	}
}

// The sub-issues take the parent's open blockers, Touches, Prefers and Layer as they were when the
// owner approved.
func TestSplitInherits(t *testing.T) {
	w := newWorld(t)
	w.exec(`update issues set body = E'### Goal\n\nAll of it\n\n### Blocked by\n\no/elsewhere#5\n\n### Prefers\n\ncodex\n\n### Layer\n\ncore\n\n### Touches\n\ninternal/pricing\n'
		where repo = $1 and number = 1`, w.repo)
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue) values ($1, 1, $1, 2)`, w.repo)            // is open
	w.exec(`insert into dependencies (repo, issue, blocker_repo, blocker_issue) values ($1, 1, 'o/elsewhere', 9)`, w.repo) // not mirrored
	t.Cleanup(func() { w.exec(`delete from dependencies where repo = $1`, w.repo) })
	w.exec(`insert into split_proposals (repo, issue, state, checked, tasks) values ($1, 1, 'proposed', true, $2)`, w.repo, mustJSON(good))
	w.tx(func(ctx context.Context, tx pgx.Tx) error {
		_, err := Approve(ctx, tx, w.board, w.repo, 1)
		return err
	})
	in := &fakeIntake{}
	c := &Creator{Store: w.s, Lease: w.lease, Board: w.board, Intake: in, SubIssues: noSubs}
	if err := c.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(in.got) != 2 {
		t.Fatalf("%+v", in.got)
	}
	for _, task := range in.got {
		// the links' open blockers, then the one only its text names (made by hand: no link)
		if task.BlockedBy != "o/elsewhere#9, "+w.repo+"#2, o/elsewhere#5" || task.Touches != "internal/pricing" || task.Prefers != "codex" || task.Layer != "core" {
			t.Fatalf("%+v", task)
		}
	}
}

func (w *world) one(sql string, dest any, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest)
	}); err != nil {
		w.t.Fatal(err)
	}
}
