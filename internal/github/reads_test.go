package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
