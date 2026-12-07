package prflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/notify"
)

const who = "acme <1+acme@users.noreply.github.com>"

type notices struct{ list []notify.Notice }

func (n *notices) Notify(_ context.Context, x notify.Notice) error {
	n.list = append(n.list, x)
	return nil
}

type landing struct {
	*world
	l     *Lander
	rec   *notices
	claim string
	pull  int
}

// newLanding is a worker's pull request that passes the gate: head "head1" on top of "base1",
// green, with a posted clean review by the other provider.
func newLanding(t *testing.T, method string) *landing {
	t.Helper()
	w := &landing{world: newWorld(t), rec: &notices{}}
	t.Cleanup(func() { // before the world's own, which deletes the claims
		for _, table := range []string{"review_findings", "reviews", "review_loops"} {
			w.exec(`delete from `+table+` where repo=$1`, w.repo)
		}
	})
	w.l = &Lander{Store: w.s, Lease: w.worker.Leader, GitHub: w.worker.GitHub, WorkerLogin: "acme-bot",
		Rules:     map[string]Rule{strings.ToLower(w.repo): {Method: method, Name: "acme", Email: "1+acme@users.noreply.github.com"}},
		Incidents: &notify.Incidents{Notifier: w.rec}}
	w.worker.Land = w.l.Deliver
	w.f.AddCommit(w.repo, "base1", fake.Commit{})
	w.f.AddCommit(w.repo, "head1", fake.Commit{Parents: []string{"base1"}, Author: who, Committer: who})
	w.f.SetBranchTip(w.repo, "main", "base1", time.Now())
	w.f.SetCheckRuns(w.repo, "head1", [2]string{"completed", "success"})
	w.pull = w.f.AddIssue(w.repo, "change")
	w.edit(func(is *fake.Issue) {
		is.IsPR, is.Author, is.BaseRef, is.HeadRef, is.HeadSHA, is.HeadRepo = true, "acme-bot", "main", "topic", "head1", w.repo
		is.Files = []string{"x.go"}
	})
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `insert into claims (repo, issue, agent, state, pull_number, fence)
			values ($1, 100, $2, 'review', $3, 1) returning id::text`, w.repo, w.agent, w.pull).Scan(&w.claim)
	}); err != nil {
		t.Fatal(err)
	}
	w.exec(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, verdict)
		values ($1, $2, 100, $3::uuid, 'head1', 'main', 'codex', 'claude', 'posted', 'clean')`, w.repo, w.pull, w.claim)
	return w
}

func (w *landing) edit(f func(*fake.Issue)) { w.f.EditIssue(w.repo, w.pull, f) }

func (w *landing) round() {
	w.t.Helper()
	if err := w.l.Round(context.Background()); err != nil {
		w.t.Fatal(err)
	}
}

// deliver sends everything due in the outbox, retries at once.
func (w *landing) deliver() {
	w.t.Helper()
	for range 10 {
		w.exec(`update outbox set next_attempt_at = now() where order_key like $1||'#%'`, w.repo)
		did, err := w.worker.DeliverOne(context.Background())
		if err != nil {
			w.t.Fatal(err)
		}
		if !did {
			return
		}
	}
}

// settle is three rounds, each followed by its deliveries: enough to tell a reason.
func (w *landing) settle() {
	w.t.Helper()
	for range 3 {
		w.round()
		w.deliver()
	}
}

func (w *landing) effects(kind string) (out []string) {
	for _, e := range w.f.Effects() {
		if e.Kind == kind {
			out = append(out, e.Detail)
		}
	}
	return out
}

func (w *landing) notLanded(why string) {
	w.t.Helper()
	if n := len(w.effects("merge")) + len(w.effects("ref")); n != 0 || w.f.BranchSHA(w.repo, "main") != "base1" {
		w.t.Fatalf("landed (%d writes)", n)
	}
	if why == "" {
		if len(w.rec.list) != 0 {
			w.t.Fatalf("unwanted notice: %+v", w.rec.list)
		}
		return
	}
	if len(w.rec.list) == 0 || !strings.Contains(w.rec.list[len(w.rec.list)-1].Body, why) {
		w.t.Fatalf("no notice saying %q: %+v", why, w.rec.list)
	}
}

func TestLandPolicies(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		w := newLanding(t, LandOff)
		w.settle()
		w.notLanded("")
	})
	for method, kind := range map[string]string{LandMerge: "merge", LandFastForward: "ref"} {
		t.Run(method, func(t *testing.T) {
			w := newLanding(t, method)
			w.settle()
			if got := w.effects(kind); len(got) != 1 || !strings.Contains(got[0], "head1") {
				t.Fatalf("%s: %v", kind, got)
			}
			c := w.effects("comment")
			if len(c) != 1 || !strings.Contains(c[0], "ok checks green: success") || !strings.Contains(c[0], w.f.BranchSHA(w.repo, "main")) {
				t.Fatalf("record: %v", c)
			}
			if len(w.rec.list) != 0 {
				t.Fatalf("notices: %+v", w.rec.list)
			}
		})
	}
}

// A reply lost after GitHub applied the landing: the retry sees the base has it.
func TestLandUnknownOutcome(t *testing.T) {
	for method, kind := range map[string]string{LandMerge: "merge", LandFastForward: "ref"} {
		t.Run(method, func(t *testing.T) {
			w := newLanding(t, method)
			w.round()
			w.f.DropNextReplies(1)
			w.deliver()
			w.settle()
			if len(w.effects(kind)) != 1 || len(w.effects("comment")) != 1 {
				t.Fatalf("landed %v, recorded %v", w.effects(kind), w.effects("comment"))
			}
		})
	}
}

func TestLandRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(w *landing)
		why     string
	}{
		"checks failed":     {func(w *landing) { w.f.SetCheckRuns(w.repo, "head1", [2]string{"completed", "failure"}) }, "checks green"},
		"checks pending":    {func(w *landing) { w.f.SetCheckRuns(w.repo, "head1", [2]string{"in_progress", ""}) }, ""}, // not yet: TestLandWaitingIsTold
		"no review":         {func(w *landing) { w.exec(`update reviews set state = 'failed' where repo = $1`, w.repo) }, "independent review"},
		"changes requested": {func(w *landing) { w.exec(`update claims set changes_requested = true where repo = $1`, w.repo) }, "no changes requested"},
		"CI file":           {func(w *landing) { w.edit(func(is *fake.Issue) { is.Files = []string{".github/workflows/ci.yml"} }) }, "no CI files"},
		"loop stopped": {func(w *landing) {
			w.exec(`insert into review_loops (repo, pull, stuck_at) values ($1, $2, now())`, w.repo, w.pull)
		}, "review loop stopped"},
		"head moved after the review": {func(w *landing) {
			w.f.AddCommit(w.repo, "head2", fake.Commit{Parents: []string{"head1"}, Author: who, Committer: who})
			w.f.SetCheckRuns(w.repo, "head2", [2]string{"completed", "success"})
			w.edit(func(is *fake.Issue) { is.HeadSHA = "head2" })
		}, "no review of the current head"},
		"not a worker's": {func(w *landing) { w.edit(func(is *fake.Issue) { is.Author = "someone" }) }, ""},
		"author": {func(w *landing) {
			w.f.AddCommit(w.repo, "head1", fake.Commit{Parents: []string{"base1"}, Author: "x <x@example.com>", Committer: who})
		}, "authored by x <x@example.com>"},
		"committer": {func(w *landing) {
			w.f.AddCommit(w.repo, "head1", fake.Commit{Parents: []string{"base1"}, Author: who, Committer: "x <x@example.com>"})
		}, "committed by x <x@example.com>"},
		"base not contained": {func(w *landing) {
			w.f.AddCommit(w.repo, "other", fake.Commit{})
			w.f.SetBranchTip(w.repo, "main", "other", time.Now())
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newLanding(t, LandFastForward)
			c.arrange(w)
			w.settle()
			if name == "base not contained" {
				w.f.SetBranchTip(w.repo, "main", "base1", time.Now()) // for notLanded's look
			}
			w.notLanded(c.why)
		})
	}
}

// What may pass by itself is told too, once it has lasted.
func TestLandWaitingIsTold(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(w *landing)
		why     string
	}{
		"checks pending": {func(w *landing) { w.f.SetCheckRuns(w.repo, "head1", [2]string{"in_progress", ""}) }, "pending"},
		"review running": {func(w *landing) { w.exec(`update reviews set state = 'running' where repo = $1`, w.repo) }, "independent review"},
		"fix round":      {func(w *landing) { w.exec(`update claims set fix_base_sha = 'head1' where repo = $1`, w.repo) }, "fix round"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newLanding(t, LandMerge)
			c.arrange(w)
			w.settle()
			w.notLanded("")
			w.l.WaitNotice = time.Nanosecond
			w.settle()
			w.notLanded(c.why)
		})
	}
}

// The head moves after the last look at the pull request, as the base is about to be moved.
func TestLandHeadMovedDuringFastForward(t *testing.T) {
	w := newLanding(t, LandFastForward)
	w.f.BeforeRefUpdate(func() {
		w.f.SetCheckRuns(w.repo, "head2", [2]string{"completed", "success"})
		w.edit(func(is *fake.Issue) { is.HeadSHA = "head2" })
	})
	w.round()
	w.deliver()
	w.settle()
	w.notLanded("no review of the current head")
}

// The head moves between the recorded intent and its delivery.
func TestLandHeadMovedAfterIntent(t *testing.T) {
	for _, method := range []string{LandMerge, LandFastForward} {
		t.Run(method, func(t *testing.T) {
			w := newLanding(t, method)
			w.round()
			w.f.SetCheckRuns(w.repo, "head2", [2]string{"completed", "success"})
			w.edit(func(is *fake.Issue) { is.HeadSHA = "head2" })
			w.deliver()
			w.settle()
			w.notLanded("no review of the current head")
		})
	}
}

// A base that moves between intent and delivery is reconsidered as a merge round.
func TestLandBaseMovedAfterIntent(t *testing.T) {
	w := newLanding(t, LandFastForward)
	w.round()
	w.f.AddCommit(w.repo, "base2", fake.Commit{Parents: []string{"base1"}})
	w.f.SetBranchTip(w.repo, "main", "base2", time.Now())
	w.deliver()
	w.settle()
	var requested string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select merge_requested_head from claims where id=$1::uuid`, w.claim).Scan(&requested)
	}); err != nil {
		t.Fatal(err)
	}
	if requested != "head1" || len(w.effects("ref")) != 0 {
		t.Fatalf("request %s, ref writes %v", requested, w.effects("ref"))
	}
	if got := w.effects("comment"); len(got) != 1 || !strings.Contains(got[0], "merge-of-base") {
		t.Fatalf("request record: %v", got)
	}
}
