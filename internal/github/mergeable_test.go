package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GitHub's answer, as the coordinator reads it: dirty is a conflict, not yet computed is unknown.
func TestPullMergeState(t *testing.T) {
	answers := map[string]string{
		"/repos/o/r/pulls/1": `{"state":"open","mergeable":false,"mergeable_state":"dirty"}`,
		"/repos/o/r/pulls/2": `{"state":"open","mergeable":true,"mergeable_state":"blocked","head":{"sha":"abc"},"base":{"ref":"release"}}`,
		"/repos/o/r/pulls/3": `{"state":"open","mergeable":null,"mergeable_state":"unknown"}`,
		"/repos/o/r/pulls/4": `{"state":"closed","mergeable":false,"mergeable_state":"dirty"}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(answers[r.URL.Path]))
	}))
	defer srv.Close()
	c := New("t", Options{BaseURL: srv.URL})
	for pr, want := range map[int]MergeState{1: MergeConflict, 2: MergeClean, 3: MergeUnknown, 4: MergeClosed} {
		got, pull, err := c.PullMergeState(context.Background(), "o/r", pr)
		if err != nil || got != want {
			t.Errorf("pull %d: %v %v, want %v", pr, got, err, want)
		}
		if pr == 2 && (pull.Head.SHA != "abc" || pull.Base.Ref != "release") {
			t.Error("missing head or base on a blocked pull request")
		}
	}
}
