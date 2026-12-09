package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPageProbeOnlyUsesKnownNumberedLists(t *testing.T) {
	for _, path := range []string{
		"/repos/o/r/issues", "/repos/o/r/issues/comments", "/repos/o/r/issues/1/comments",
		"/repos/o/r/pulls", "/repos/o/r/pulls/comments", "/repos/o/r/pulls/1/comments", "/repos/o/r/pulls/1/reviews",
		"/repos/o/r/issues/1/dependencies/blocked_by", "/repos/o/r/issues/1/sub_issues", "/future/cursor-list",
	} {
		t.Run(path, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > 1 {
					fmt.Fprint(w, `[]`)
					return
				}
				entries := make([]int, 100)
				_ = json.NewEncoder(w).Encode(entries)
			}))
			defer server.Close()
			c := New("test", Options{BaseURL: server.URL})
			err := c.pages(context.Background(), path+"?per_page=100", func([]byte) (bool, error) { return true, nil })
			if err != nil {
				t.Fatal(err)
			}
			want := 2
			if strings.Contains(path, "dependencies") || strings.Contains(path, "sub_issues") || strings.Contains(path, "future") {
				want = 1
			}
			if calls != want {
				t.Fatalf("requests=%d want %d", calls, want)
			}
		})
	}
}

func TestPageProbeIsBounded(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > maxPageProbes+1 {
			http.Error(w, "test request ceiling", 500)
			return
		}
		_ = json.NewEncoder(w).Encode(make([]int, 100)) // Endpoint ignores page; never supplies a next link.
	}))
	defer server.Close()
	c := New("test", Options{BaseURL: server.URL})
	err := c.pages(context.Background(), "/repos/o/r/issues?per_page=100", func([]byte) (bool, error) { return true, nil })
	if err == nil || !strings.Contains(err.Error(), "probe limit") || calls != maxPageProbes+1 {
		t.Fatalf("requests=%d error=%v", calls, err)
	}
}

func TestGetIssueRejectsChangedIdentity(t *testing.T) {
	for _, changed := range []string{"number", "repository"} {
		t.Run(changed, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				number := 1
				repo := "o/r"
				if changed == "number" {
					number = 2
				} else {
					repo = "o/elsewhere"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"number": number, "repository_url": "http://" + r.Host + "/repos/" + repo})
			}))
			defer server.Close()
			c := New("test", Options{BaseURL: server.URL})
			is, _, err := c.GetIssue(context.Background(), "o/r", 1)
			if !IsGone(err) || is.Number != 0 {
				t.Fatalf("issue=%d error=%v", is.Number, err)
			}
		})
	}
}

func TestGetIssueDoesNotFollowTransferRedirect(t *testing.T) {
	redirected := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/issues/1" {
			http.Redirect(w, r, "/repos/o/elsewhere/issues/1", http.StatusMovedPermanently)
			return
		}
		redirected = true
		// Even a same-number destination without repository_url must never be read.
		fmt.Fprint(w, `{"number":1}`)
	}))
	defer server.Close()
	c := New("test", Options{BaseURL: server.URL})
	_, _, err := c.GetIssue(context.Background(), "o/r", 1)
	if !IsGone(err) || redirected {
		t.Fatalf("redirect followed=%v error=%v", redirected, err)
	}
}

func TestPageProbeDoesNotInventNumberForCursor(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls > 1 {
			fmt.Fprint(w, `[]`)
			return
		}
		_ = json.NewEncoder(w).Encode(make([]int, 100))
	}))
	defer server.Close()
	c := New("test", Options{BaseURL: server.URL, Timeout: time.Second})
	err := c.pages(context.Background(), "/repos/o/r/issues?per_page=100&after=opaque", func([]byte) (bool, error) { return true, nil })
	if err != nil || calls != 1 {
		t.Fatalf("requests=%d error=%v", calls, err)
	}
}

// A pull request's review: summaries (empty ones left out), comments on lines and in the
// conversation, oldest first.
func TestPullFeedback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := map[string]string{"login": "owner"}
		switch r.URL.Path {
		case "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": u, "state": "CHANGES_REQUESTED", "body": "Rename it", "submitted_at": "2026-11-26T10:00:00Z"},
				{"user": u, "state": "COMMENTED", "body": "  ", "submitted_at": "2026-11-26T10:01:00Z"}})
		case "/repos/o/r/pulls/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": u, "path": "a.go", "line": 3, "body": "not here", "created_at": "2026-11-26T09:00:00Z"}})
		case "/repos/o/r/issues/7/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"user": u, "body": "also the docs", "created_at": "2026-11-26T11:00:00Z"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	got, err := New("test", Options{BaseURL: server.URL}).PullFeedback(context.Background(), "o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Path != "a.go" || got[0].Line != 3 || got[1].State != "CHANGES_REQUESTED" ||
		got[1].Body != "Rename it" || got[2].Body != "also the docs" || got[2].Author != "owner" {
		t.Fatalf("%+v", got)
	}
}

// A label the workers' account changed counts as if it had not: the state the other accounts left
// it in, or the state before the account's first change.
func TestTrustedLabels(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ch := func(label string, added bool, min int, login string) LabelChange {
		return LabelChange{Label: label, Added: added, At: at.Add(time.Duration(min) * time.Minute), Login: login}
	}
	for _, c := range []struct {
		name    string
		raw     []string
		changes []LabelChange
		want    []string
	}{
		{"added by a worker", []string{"urgent"}, []LabelChange{ch("urgent", true, 1, "Worker")}, nil},
		{"removed by a worker", nil, []LabelChange{ch("blocked", true, 1, "owner"), ch("blocked", false, 2, "worker")}, []string{"blocked"}},
		{"added by the owner", []string{"urgent"}, []LabelChange{ch("urgent", true, 1, "owner")}, []string{"urgent"}},
		{"owner's later removal stands", nil, []LabelChange{ch("urgent", true, 1, "worker"), ch("urgent", true, 2, "owner"), ch("urgent", false, 3, "owner")}, nil},
		{"owner's addition survives a worker's removal", nil, []LabelChange{ch("urgent", true, 1, "owner"), ch("urgent", false, 2, "worker")}, []string{"urgent"}},
		{"removed by a worker with no other record", nil, []LabelChange{ch("blocked", false, 1, "worker")}, []string{"blocked"}},
		{"other labels are as they are", []string{"bug", "urgent"}, []LabelChange{ch("urgent", true, 1, "worker")}, []string{"bug"}},
	} {
		if got := TrustedLabels(c.raw, c.changes, "worker"); !slices.Equal(got, c.want) && (len(got) != 0 || len(c.want) != 0) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := TrustedLabels([]string{"urgent"}, []LabelChange{ch("urgent", true, 1, "worker")}, ""); len(got) != 1 {
		t.Errorf("no worker account: %v", got)
	}
}
