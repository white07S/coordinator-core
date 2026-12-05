package github_test

import (
	"context"
	"testing"

	"github.com/white07S/coordinator-core/internal/github"
)

// A commit's checks: the state, and the failed runs with their names, outputs and links.
func TestCheckStateAndFailures(t *testing.T) {
	ctx := context.Background()
	f, c := setup(t, github.Options{})
	f.SetCheckRuns(string(repo), "abc", [2]string{"completed", "success"}, [2]string{"completed", "failure"},
		[2]string{"completed", "skipped"}, [2]string{"completed", "timed_out"})
	if st, err := c.CheckState(ctx, repo, "abc"); err != nil || st != github.ChecksFailure {
		t.Fatalf("state %v %v", st, err)
	}
	got, err := c.CheckFailures(ctx, repo, "abc")
	if err != nil || len(got) != 2 || got[0].Name != "check 2" || got[0].Title != "failure" || got[0].URL == "" || got[1].Name != "check 4" {
		t.Fatalf("failures %+v %v", got, err)
	}
	f.SetCheckRuns(string(repo), "def", [2]string{"completed", "success"}, [2]string{"in_progress", ""})
	if st, _ := c.CheckState(ctx, repo, "def"); st != github.ChecksPending {
		t.Fatalf("running: %v", st)
	}
	if got, err := c.CheckFailures(ctx, repo, "def"); err != nil || len(got) != 0 {
		t.Fatalf("no failures: %+v %v", got, err)
	}
}
