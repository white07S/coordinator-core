package github_test

import (
	"context"
	"encoding/json"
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

// A run with a conclusion and a completion time has finished, whatever its status says; one
// without both is still running.
func TestStateOfFinishedRunWithStaleStatus(t *testing.T) {
	for _, tc := range []struct {
		run  string
		want github.Checks
	}{
		{`{"status":"in_progress","conclusion":"success","completed_at":"2030-01-01T00:00:00Z"}`, github.ChecksSuccess},
		{`{"status":"in_progress","conclusion":"failure","completed_at":"2030-01-01T00:00:00Z"}`, github.ChecksFailure},
		{`{"status":"in_progress","conclusion":"success","completed_at":null}`, github.ChecksPending},
		{`{"status":"in_progress","conclusion":null,"completed_at":null}`, github.ChecksPending},
	} {
		var run github.CheckRun
		if err := json.Unmarshal([]byte(tc.run), &run); err != nil {
			t.Fatal(err)
		}
		if got := github.StateOf([]github.CheckRun{run}); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.run, got, tc.want)
		}
	}
}
