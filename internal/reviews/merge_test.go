package reviews

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
)

func TestBaseMerge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		parents []string
		want    bool
	}{
		{"base merge", []string{"reviewed", "base2"}, true},
		{"base moved again", []string{"reviewed", "base1"}, true},
		{"extra topic commit", []string{"extra", "base2"}, false},
		{"unrelated parent", []string{"reviewed", "other"}, false},
		{"rebase", []string{"base2"}, false},
		{"octopus", []string{"reviewed", "base2", "other"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fake.New()
			defer f.Close()
			const repo = "acme/shop"
			f.AddRepo(repo)
			f.AddCommit(repo, "base0", fake.Commit{})
			f.AddCommit(repo, "base1", fake.Commit{Parents: []string{"base0"}})
			f.AddCommit(repo, "base2", fake.Commit{Parents: []string{"base1"}})
			f.AddCommit(repo, "reviewed", fake.Commit{Parents: []string{"base0"}})
			f.AddCommit(repo, "extra", fake.Commit{Parents: []string{"reviewed"}})
			f.AddCommit(repo, "other", fake.Commit{Parents: []string{"base0"}})
			f.AddCommit(repo, "head", fake.Commit{Parents: tc.parents})
			f.SetBranchTip(repo, "main", "base2", time.Now())
			gh := github.New("test", github.Options{BaseURL: f.URL()})
			got, err := BaseMerge(context.Background(), gh, repo, "reviewed", "head", "main")
			if err != nil || got != tc.want {
				t.Fatalf("merge %v, error %v", got, err)
			}
		})
	}
}

func TestMergeReviewAgainKeepsBudgetAndSettledFindings(t *testing.T) {
	w := newWorld(t)
	first := w.running("h1", "a", 1, "")
	w.review(first, Submission{Stage: "review", Verdict: "changes", Findings: []Finding{{Severity: "blocking", File: "x.go", Claim: "Broken invariant", Proof: &Proof{Kind: "rule", Quote: "Keep the invariant"}}}})
	second := w.running("h2", "b", 2, `["x.go"]`)
	w.review(second, Submission{Stage: "review", Verdict: "clean"})
	merge := w.running("h3", "c", 2, `["y.go"]`)
	w.exec(`update reviews set merge_only = true, last_head = 'h2' where id = $1::uuid`, merge)
	w.review(merge, Submission{Stage: "review", Verdict: "clean"})
	if _, err := Again(context.Background(), w.s, w.repo, 8, false); err != nil {
		t.Fatal(err)
	}
	var rounds int
	var head string
	w.one(`select rounds,last_head from review_loops where repo=$1 and pull=8`, []any{&rounds, &head}, w.repo)
	if rounds != 2 || head != "h2" {
		t.Fatalf("loop %d %s", rounds, head)
	}
	if state, _, _ := w.finding(1); state != "fixed" {
		t.Fatalf("earlier finding reopened: %s", state)
	}
}

func TestMergeReviewRestrictsNewFindingsEvenAfterRoundOne(t *testing.T) {
	r := review{round: 1, mergeOnly: true, delta: []string{"changed.go"}}
	_, err := check(r, Submission{Verdict: "changes", Findings: []Finding{{Severity: "blocking", File: "untouched.go", Claim: "A defect", Proof: &Proof{Kind: "rule", Quote: "A rule"}}}}, nil)
	if err == nil || !strings.Contains(err.Error(), "needs a reproducer") {
		t.Fatalf("unchanged file: %v", err)
	}
}
