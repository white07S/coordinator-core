package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/prflow"
	"github.com/white07S/coordinator-core/internal/reviews"
	"github.com/white07S/coordinator-core/internal/switches"
)

func TestLandBehindBase(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		rounds                               int
		conflict, finding, command, dispatch bool
	}{
		{name: "dispatcher requests the merge at the limit", rounds: 3, dispatch: true},
		{name: "clean", rounds: 1}, {name: "settled findings", rounds: 1}, {name: "finding", rounds: 1, finding: true},
		{name: "conflict", rounds: 1, conflict: true}, {name: "clean after second round", rounds: 2},
		{name: "review command after first round", rounds: 1, command: true},
		{name: "review command after second round", rounds: 2, command: true},
		{name: "clean at limit", rounds: 3}, {name: "finding at limit", rounds: 3, finding: true}, {name: "review command at limit", rounds: 3, command: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			w, claim := reviewWorld(t)
			var branch string
			w.one(`select branch from claims where id = $1::uuid`, []any{&branch}, claim)
			w.pulls.heads[branch] = sha("1")
			w.exec(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, verdict, round)
    values ($1, 31, 30, $2::uuid, $3, 'main', 'claude', 'codex', 'posted', 'clean', $4)`, w.repo, claim, sha("1"), tc.rounds)
			w.exec(`insert into review_loops (repo, pull, rounds, last_head) values ($1, 31, $2, $3)`, w.repo, tc.rounds, sha("1"))
			if tc.name == "settled findings" {
				w.exec(`update reviews set verdict = 'changes' where repo = $1`, w.repo)
				w.exec(`insert into review_findings (repo, pull, n, review_id, round, severity, claim, proof_kind, proof, fingerprint, state)
					select repo, pull, 1, id, round, 'blocking', 'Settled finding', 'rule', 'A rule', 'settled', 'dropped'
					from reviews where repo = $1`, w.repo)
			}
			w.exec(`update dispatches set done_at = now() - interval '10 minutes'`)
			f := fake.New()
			defer f.Close()
			f.AddRepo(w.repo)
			for f.AddIssue(w.repo, "change") < 31 {
			}
			const identity = "Example <user@example.com>"
			f.AddCommit(w.repo, "base1", fake.Commit{})
			f.AddCommit(w.repo, "base2", fake.Commit{Parents: []string{"base1"}})
			f.AddCommit(w.repo, sha("1"), fake.Commit{Parents: []string{"base1"}, Author: identity, Committer: identity})
			f.SetBranchTip(w.repo, "main", "base2", time.Now())
			f.SetCheckRuns(w.repo, sha("1"), [2]string{"completed", "success"})
			f.EditIssue(w.repo, 31, func(is *fake.Issue) {
				is.IsPR, is.Author, is.BaseRef, is.HeadRef, is.HeadSHA, is.HeadRepo = true, workerLogin, "main", branch, sha("1"), w.repo
				is.Files = []string{"x.go"}
			})
			client := github.New("test", github.Options{BaseURL: f.URL(), WriteSpacing: time.Millisecond})
			land := &prflow.Lander{Store: w.s, Lease: w.d.Lease, GitHub: client, WorkerLogin: workerLogin,
				Rules: map[string]prflow.Rule{w.repo: {Method: prflow.LandFastForward, Name: "Example", Email: "user@example.com"}}}
			if tc.dispatch {
				w.d.MergeBase = map[string]bool{w.repo: true}
				w.pulls.comparisons = map[string]github.Comparison{"main..." + sha("1"): {Status: "diverged"}}
				w.round()
			} else {
				for range 2 {
					if err := land.Round(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			var requested string
			w.one(`select merge_requested_head from claims where id = $1::uuid`, []any{&requested}, claim)
			if requested != sha("1") || f.BranchSHA(w.repo, "main") != "base2" {
				t.Fatal("behind head was not queued for a merge")
			}
			if tc.conflict {
				w.pulls.merge = github.MergeConflict
			}
			w.round()
			starts := w.workStarts(w.sync(SyncRequest{}))
			if len(starts) != 1 {
				t.Fatalf("merge starts: %+v", starts)
			}
			fix := starts[0]
			var reason string
			w.one(`select fix_reason from claims where id = $1::uuid`, []any{&reason}, claim)
			want := "merge"
			if tc.conflict {
				want = "conflict"
			}
			if reason != want || !strings.Contains(fix.Payload.Prompt, "never rebase or force-push") {
				t.Fatalf("reason %s, prompt %s", reason, fix.Payload.Prompt)
			}
			w.sync(SyncRequest{Done: []DoneReport{{ID: fix.ID, OK: true}}})
			// The worker pushes a two-parent merge, preserving the reviewed first parent.
			f.AddCommit(w.repo, sha("2"), fake.Commit{Parents: []string{sha("1"), "base2"}, Author: identity, Committer: identity})
			f.EditIssue(w.repo, 31, func(is *fake.Issue) { is.HeadSHA = sha("2") })
			w.pulls.heads[branch], w.pulls.pr.Head.SHA = sha("2"), sha("2")
			w.pulls.merge, w.pulls.checks = github.MergeClean, github.ChecksPending
			w.pulls.delta = []string{"x.go"}
			w.pulls.comparisons = map[string]github.Comparison{
				sha("1") + "..." + sha("2"): {Status: "ahead", Commits: []github.Commit{{SHA: sha("2"), Parents: []string{sha("1"), "base2"}}}},
				"base2...main":              {Status: "identical"},
			}
			w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: fix.SessionID, Alive: false}}})
			w.d.reviewChecked = nil
			w.round()
			if _, ok := w.reviewStart(); ok {
				t.Fatal("review started before CI passed")
			}
			if tc.command {
				if err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
					msg, err := reviews.Owner(ctx, tx, w.repo, 31, "review", "", "")
					// At the limit the dispatcher says what is queued, once it has read the head.
					if want := map[bool]string{true: "round limit", false: "merge-only"}[tc.rounds >= 3]; err == nil &&
						!strings.Contains(msg, want) {
						t.Errorf("command: %s", msg)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			w.pulls.checks = github.ChecksSuccess
			f.SetCheckRuns(w.repo, sha("2"), [2]string{"completed", "success"})
			w.d.reviewChecked = nil
			w.round()
			a, ok := w.reviewStart()
			if !ok {
				t.Fatal("no merge review")
			}
			if !strings.Contains(a.Payload.Prompt, "merge-only review") || !strings.Contains(a.Payload.Prompt, "git diff "+sha("1")+"..HEAD") {
				t.Fatal(a.Payload.Prompt)
			}
			var mergeOnly bool
			var round int
			var conclusion string
			w.one(`select merge_only, round, check_runs->0->>'conclusion' from reviews where id = $1::uuid`,
				[]any{&mergeOnly, &round, &conclusion}, a.Payload.Review.ID)
			if conclusion != "success" {
				t.Fatalf("merge review lost its CI evidence: %q", conclusion)
			}
			if !mergeOnly || round != tc.rounds {
				t.Fatalf("merge %v round %d", mergeOnly, round)
			}
			sub := reviews.Submission{Stage: "review", Verdict: "clean", Checked: "go test ./...: ok example.com/pkg 0.1s", Skipped: []string{}}
			if tc.finding {
				sub.Verdict = "changes"
				sub.Findings = []reviews.Finding{{Severity: "blocking", File: "x.go", Claim: "The merged changes disagree.", Proof: &reviews.Proof{Kind: "rule", Quote: "Preserve the shared invariant."}}}
			}
			if _, err := reviews.Submit(ctx, w.s, a.Payload.Review.ID, sub, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := reviews.Submit(ctx, w.s, a.Payload.Review.ID, reviews.Submission{Stage: "notes"}, nil); err != nil {
				t.Fatal(err)
			}
			var rounds, maximum int
			w.one(`select rounds, max_rounds from review_loops where repo = $1 and pull = 31`, []any{&rounds, &maximum}, w.repo)
			if rounds != tc.rounds || maximum != 3 {
				t.Fatalf("round budget changed: %d/%d", rounds, maximum)
			}
			var body string
			w.one(`select payload->'args'->>'body' from outbox where idem_key = $1`, []any{&body}, "review:"+a.Payload.Review.ID)
			if !strings.Contains(body, "merge-only review") || !strings.Contains(body, "no review round consumed") {
				t.Fatal(body)
			}
			if err := land.Round(ctx); err != nil {
				t.Fatal(err)
			}
			// Deliver the recorded landing intent, leaving unrelated test fixtures' writes alone.
			var n int
			w.one(`select count(*) from outbox where kind = 'land' and payload->>'repo' = $1`, []any{&n}, w.repo)
			if tc.finding {
				if n != 0 {
					t.Fatal("finding did not block landing")
				}
				return
			}
			if n != 1 {
				t.Fatalf("landing intents %d", n)
			}
			if _, err := land.Deliver(ctx, github.Repo(w.repo), 31, outbox.Land{Method: prflow.LandFastForward, Head: sha("2"), Base: "main"}, fmt.Sprintf("test-land:%s", w.repo), false); err != nil {
				t.Fatal(err)
			}
			if f.BranchSHA(w.repo, "main") != sha("2") {
				t.Fatal("clean merge review did not land")
			}
		})
	}
}

func TestMergeRequestDoesNotRepeatAfterNoPush(t *testing.T) {
	w, claim, _ := reviewed(t, 1, "dropped")
	w.d.MergeBase = map[string]bool{w.repo: true}
	w.pulls.comparisons = map[string]github.Comparison{"main..." + sha("1"): {Status: "diverged"}}
	w.round()
	starts := w.workStarts(w.sync(SyncRequest{}))
	if len(starts) != 1 {
		t.Fatalf("starts: %+v", starts)
	}
	a := starts[0]
	w.sync(SyncRequest{Done: []DoneReport{{ID: a.ID, OK: true}}})
	w.exec(`update dispatches set done_at=now()-interval '10 minutes' where id=$1`, a.ID)
	w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: a.SessionID, Alive: false}}})
	w.round()
	w.exec(`update claims set conflict_checked_at = null where id = $1::uuid`, claim)
	w.round()
	if got := w.workStarts(w.sync(SyncRequest{})); len(got) != 0 {
		t.Fatalf("repeated attempt: %+v", got)
	}
	var attempted string
	var fixing bool
	w.one(`select merge_attempted_head,fix_base_sha is not null from claims where id=$1::uuid`, []any{&attempted, &fixing}, claim)
	if attempted != sha("1") || fixing {
		t.Fatalf("attempt %s, fixing %v", attempted, fixing)
	}
	var records int
	w.one(`select count(*) from outbox where idem_key = $1`, []any{&records}, fmt.Sprintf("merge-base:%s#31:%s:failed", w.repo, sha("1")))
	if records != 1 {
		t.Fatalf("failure records: %d", records)
	}
}

func TestDispatchBaseMergeEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, status string
	}{
		{"up to date", "ahead"}, {"same commit", "identical"}, {"base contains head", "behind"}, {"disabled", "diverged"},
		{"unknown mergeability", "diverged"}, {"retargeted", "diverged"},
		{"unreviewed push", "diverged"}, {"open finding", "diverged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, claim, branch := reviewed(t, 1, "dropped")
			w.d.MergeBase = map[string]bool{w.repo: tc.name != "disabled"}
			switch tc.name {
			case "unknown mergeability":
				w.pulls.merge = github.MergeUnknown
			case "retargeted":
				w.pulls.pr.Base.Ref = "release"
			case "unreviewed push":
				w.push(branch, sha("2"))
			case "open finding":
				w.exec(`update review_findings set state = 'open' where repo = $1`, w.repo)
			}
			key := w.pulls.pr.Base.Ref + "..." + w.pulls.pr.Head.SHA
			w.pulls.comparisons = map[string]github.Comparison{key: {Status: tc.status}}
			w.round()
			var requested bool
			w.one(`select merge_requested_head is not null from claims where id = $1::uuid`, []any{&requested}, claim)
			if requested || len(w.workStarts(w.sync(SyncRequest{}))) != 0 {
				t.Fatal("unexpected base merge")
			}
			var comments int
			w.one(`select count(*) from outbox where starts_with(idem_key, $1)`, []any{&comments}, "merge-base:"+w.repo+"#")
			if comments != 0 {
				t.Fatalf("merge-base comments: %d", comments)
			}
		})
	}
}

// With landing off, the comment names no landing, and promises no round at once
// while the dispatcher starts no worker sessions.
func TestBaseMergeCommentWithLandingOff(t *testing.T) {
	const later = "The round starts when the dispatcher next runs."
	for _, name := range []string{"running", "disabled", "switched off", "deploy hold"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			w, _, _ := reviewed(t, 1, "dropped")
			w.d.MergeBase = map[string]bool{w.repo: true}
			w.pulls.comparisons = map[string]github.Comparison{"main..." + sha("1"): {Status: "diverged"}}
			set := func(sw string, on bool) {
				if err := switches.Set(ctx, w.s, sw, on, "test", ""); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "disabled":
				w.d.Enabled = false
			case "switched off":
				set(switches.Dispatcher, false)
			case "deploy hold":
				t.Cleanup(func() { set(switches.DeployHold, false) })
				set(switches.DeployHold, true)
			}
			if err := w.d.checkConflicts(ctx); err != nil {
				t.Fatal(err)
			}
			var body string
			w.one(`select payload->'args'->>'body' from outbox where idem_key = $1`, []any{&body},
				fmt.Sprintf("merge-base:%s#31:%s", w.repo, sha("1")))
			if !strings.Contains(body, "the merge is reviewed as a merge only") || strings.Contains(body, "landing") {
				t.Fatal(body)
			}
			if strings.Contains(body, later) != (name != "running") {
				t.Fatal(body)
			}
		})
	}
}

func TestPendingBaseMergeAfterRetarget(t *testing.T) {
	w, claim, _ := reviewed(t, 1, "dropped")
	w.d.MergeBase = map[string]bool{w.repo: true}
	w.pulls.comparisons = map[string]github.Comparison{"main..." + sha("1"): {Status: "diverged"}}
	if err := w.d.checkConflicts(context.Background()); err != nil {
		t.Fatal(err)
	}
	var requested string
	w.one(`select merge_requested_head from claims where id = $1::uuid`, []any{&requested}, claim)
	if requested != sha("1") {
		t.Fatal("no merge requested")
	}
	w.pulls.pr.Base.Ref = "release"
	w.round()
	if len(w.workStarts(w.sync(SyncRequest{}))) != 0 {
		t.Fatal("merge started against a different base")
	}
}

func TestRequestedChangesBeforeBaseMerge(t *testing.T) {
	w, claim, _ := reviewed(t, 1, "dropped")
	w.d.MergeBase = map[string]bool{w.repo: true}
	w.pulls.comparisons = map[string]github.Comparison{"main..." + sha("1"): {Status: "diverged"}}
	w.exec(`update claims set changes_requested = true where id = $1::uuid`, claim)
	w.round()
	starts := w.workStarts(w.sync(SyncRequest{}))
	var reason string
	var requested bool
	w.one(`select fix_reason, merge_requested_head is not null from claims where id = $1::uuid`, []any{&reason, &requested}, claim)
	if len(starts) != 1 || reason != "changes" || requested {
		t.Fatalf("starts %d, reason %q, merge requested %v", len(starts), reason, requested)
	}
	fix := starts[0]
	w.sync(SyncRequest{Done: []DoneReport{{ID: fix.ID, OK: true}}})
	// The owner withdraws the request while the session is still running.
	w.exec(`update claims set changes_requested = false, conflict_checked_at = null where id = $1::uuid`, claim)
	w.round()
	if got := w.workStarts(w.sync(SyncRequest{})); len(got) != 0 {
		t.Fatal("merge started alongside a changes round")
	}
	w.exec(`update dispatches set done_at = now() - interval '10 minutes' where id = $1`, fix.ID)
	w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: fix.SessionID, Alive: false}}})
	w.round()
	w.one(`select fix_reason from claims where id = $1::uuid`, []any{&reason}, claim)
	if reason != "merge" || len(w.workStarts(w.sync(SyncRequest{}))) != 1 {
		t.Fatal("no merge after the changes round ended")
	}
}

func TestCleanAtLimitDoesNotGiveOrdinaryCommitAFreeRound(t *testing.T) {
	w, claim := reviewWorld(t)
	w.exec(`insert into reviews (repo,pull,issue,claim_id,head_sha,base_ref,author_provider,reviewer_provider,state,verdict,round)
 values ($1,31,30,$2::uuid,$3,'main','claude','codex','posted','clean',3)`, w.repo, claim, sha("1"))
	w.exec(`insert into review_loops (repo,pull,rounds,last_head) values ($1,31,3,$2)`, w.repo, sha("1"))
	w.pulls.pr.Head.SHA = sha("2")
	w.pulls.comparisons = map[string]github.Comparison{sha("1") + "..." + sha("2"): {Status: "ahead", Commits: []github.Commit{{SHA: sha("2"), Parents: []string{sha("1")}}}}}
	w.round()
	var n int
	w.one(`select count(*) from reviews where repo=$1 and head_sha=$2`, []any{&n}, w.repo, sha("2"))
	if n != 0 {
		t.Fatal("ordinary commit received a free review")
	}
}

// At the round limit, a commit made after the last full round is no merge-only review's to pass:
// it waits for the owner, whose /review grants one full round on it. A merge of the base keeps to
// the merge-only review.
func TestReviewCommandAtTheRoundLimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		parents []string // of the new head
		waiting bool     // a merge-only review of an older head still waits
		full    bool
	}{
		{name: "new commit", parents: []string{sha("1")}, full: true},
		{name: "new commit past a waiting merge review", parents: []string{sha("3")}, waiting: true, full: true},
		{name: "merge of the base", parents: []string{sha("1"), "base2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			w, claim := reviewWorld(t)
			w.exec(`insert into reviews (repo,pull,issue,claim_id,head_sha,base_ref,author_provider,reviewer_provider,state,verdict,round)
 values ($1,31,30,$2::uuid,$3,'main','claude','codex','posted','clean',3)`, w.repo, claim, sha("1"))
			w.exec(`insert into review_loops (repo,pull,rounds,last_head) values ($1,31,3,$2)`, w.repo, sha("1"))
			if tc.waiting {
				w.exec(`insert into reviews (repo,pull,issue,claim_id,head_sha,base_ref,author_provider,reviewer_provider,state,round,last_head,merge_only,waiting_since)
 values ($1,31,30,$2::uuid,$3,'main','claude','codex','waiting',3,$4,true,now())`, w.repo, claim, sha("3"), sha("1"))
			}
			w.pulls.pr.Head.SHA = sha("2")
			w.pulls.comparisons = map[string]github.Comparison{
				sha("1") + "..." + sha("2"): {Status: "ahead", Commits: []github.Commit{{SHA: sha("2"), Parents: tc.parents}}},
				"base2...main":              {Status: "identical"},
			}
			gatePasses := func() bool {
				t.Helper()
				checks, err := reviews.Gate(ctx, w.s, w.pulls, w.repo, 31)
				if err != nil {
					t.Fatal(err)
				}
				return reviews.Passed(checks)
			}
			if tc.full && !tc.waiting {
				w.round()
				var n int
				w.one(`select count(*) from reviews where repo=$1 and head_sha=$2`, []any{&n}, w.repo, sha("2"))
				if n != 0 || gatePasses() {
					t.Fatalf("an ordinary commit at the limit: %d reviews, gate passed %v", n, gatePasses())
				}
			}
			if err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				msg, err := reviews.Owner(ctx, tx, w.repo, 31, "review", "", "")
				// A new commit the dispatcher saw has stopped the loop; else it says what it
				// queues, once it knows the head.
				want := "round limit"
				if tc.full && !tc.waiting {
					want = "one more round"
				}
				if err == nil && !strings.Contains(msg, want) {
					t.Errorf("reply: %s", msg)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			w.d.reviewChecked = nil
			w.round()
			var mergeOnly bool
			var round, rounds, maximum int
			w.one(`select merge_only, round from reviews where repo=$1 and head_sha=$2 and state <> 'superseded'`,
				[]any{&mergeOnly, &round}, w.repo, sha("2"))
			w.one(`select rounds, max_rounds from review_loops where repo=$1 and pull=31`, []any{&rounds, &maximum}, w.repo)
			want, wantRound, wantMax := "a merge-only review of 2222222, once its checks are green, because it only merges", 3, 3
			if tc.full {
				want, wantRound, wantMax = "one full round on 2222222 (or a newer head), once its checks are green, because it is more", 4, 4
			}
			if mergeOnly == tc.full || round != wantRound || rounds != 3 || maximum != wantMax {
				t.Fatalf("merge-only %v, round %d, loop %d/%d", mergeOnly, round, rounds, maximum)
			}
			var told int
			w.one(`select count(*) from outbox where idem_key like $1 and payload->'args'->>'body' like '%' || $2 || '%'`,
				[]any{&told}, "review-at-limit:"+claim+":%", want)
			if wantTold := map[bool]int{true: 0, false: 1}[tc.full && !tc.waiting]; told != wantTold {
				t.Fatalf("comments naming %q: %d", want, told)
			}
			if gatePasses() {
				t.Fatal("the gate passed before the review")
			}
		})
	}
}

// A merge-only review does not carry over to a commit that is not a merge of the base: at the
// round limit, one that completes after such a commit was pushed passes nothing.
func TestMergeReviewDoesNotPassANewCommit(t *testing.T) {
	ctx := context.Background()
	w, claim := reviewWorld(t)
	w.exec(`insert into reviews (repo,pull,issue,claim_id,head_sha,base_ref,author_provider,reviewer_provider,state,verdict,round)
 values ($1,31,30,$2::uuid,$3,'main','claude','codex','posted','clean',3)`, w.repo, claim, sha("1"))
	w.exec(`insert into review_loops (repo,pull,rounds,last_head) values ($1,31,3,$2)`, w.repo, sha("1"))
	gatePasses := func() bool {
		t.Helper()
		checks, err := reviews.Gate(ctx, w.s, w.pulls, w.repo, 31)
		if err != nil {
			t.Fatal(err)
		}
		return reviews.Passed(checks)
	}
	w.pulls.pr.Head.SHA = sha("3")
	w.pulls.comparisons = map[string]github.Comparison{
		sha("1") + "..." + sha("3"): {Status: "ahead", Commits: []github.Commit{{SHA: sha("3"), Parents: []string{sha("1"), "base2"}}}},
		sha("3") + "..." + sha("2"): {Status: "ahead", Commits: []github.Commit{{SHA: sha("2"), Parents: []string{sha("3")}}}},
		"base2...main":              {Status: "identical"},
	}
	w.round()
	a, ok := w.reviewStart()
	if !ok || !strings.Contains(a.Payload.Prompt, "merge-only review") {
		t.Fatalf("no merge-only review: %v", ok)
	}
	w.pulls.pr.Head.SHA = sha("2") // pushed while the merge of the base is being reviewed
	for _, sub := range []reviews.Submission{
		{Stage: "review", Verdict: "clean", Checked: "go test ./...: ok example.com/pkg 0.1s", Skipped: []string{}},
		{Stage: "notes"},
	} {
		if _, err := reviews.Submit(ctx, w.s, a.Payload.Review.ID, sub, nil); err != nil {
			t.Fatal(err)
		}
	}
	if gatePasses() {
		t.Fatal("a merge-only review passed a head with a new commit")
	}
	w.d.reviewChecked = nil
	w.round()
	var n int
	w.one(`select count(*) from reviews where repo=$1 and head_sha=$2`, []any{&n}, w.repo, sha("2"))
	if n != 0 || gatePasses() {
		t.Fatalf("the new commit at the limit: %d reviews, gate passed %v", n, gatePasses())
	}
	w.pulls.pr.Head.SHA = sha("3") // the merge-only review itself counts, for its own head
	checks, err := reviews.Gate(ctx, w.s, w.pulls, w.repo, 31)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range checks { // but the new head has stopped the loop for the owner
		if c.OK == (c.Name == "review loop not stopped") {
			t.Fatalf("the merge-only review at its own head: %+v", checks)
		}
	}
}
