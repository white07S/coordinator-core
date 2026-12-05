package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
)

func TestMissingReviewRequiresReadableRepositoryThisRound(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "PR")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.IsPR = true })
	e.poll() // Previous successful reads are not evidence for the next round.
	e.exec(`insert into dependencies(repo,issue,blocker_repo,blocker_issue) values($1,$2,$1,999)`, e.repo, n)
	target, err := url.Parse(e.f.URL())
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var readable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/"+e.repo+"/issues" && readable.Load() {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/graphql" {
			w.Header().Set("Content-Type", "application/json")
			// GitHub masks inaccessible repositories as NOT_FOUND, including at HTTP 200.
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": []map[string]string{{"type": "NOT_FOUND", "message": "repository unavailable"}}})
			return
		}
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer server.Close()
	e.p.GitHub = github.New("test", github.Options{BaseURL: server.URL})
	if err := e.p.Poll(context.Background()); err == nil {
		t.Fatal("expected repository read failure")
	}
	e.count(1, `select count(*) from pull_requests where repo=$1 and number=$2`, e.repo, n)
	e.count(1, `select count(*) from issues where repo=$1 and number=$2`, e.repo, n)
	e.count(1, `select count(*) from dependencies where repo=$1 and issue=$2`, e.repo, n)
	// A successful issues list in this round is enough even when the pulls list fails.
	readable.Store(true)
	if err := e.p.Poll(context.Background()); err == nil {
		t.Fatal("expected sibling failures")
	}
	e.count(0, `select count(*) from pull_requests where repo=$1 and number=$2`, e.repo, n)
	e.count(0, `select count(*) from issues where repo=$1 and number=$2`, e.repo, n)
	e.count(0, `select count(*) from dependencies where repo=$1 and issue=$2`, e.repo, n)
}

func TestNewPullReviewFailureRetainsStartingWindow(t *testing.T) {
	e := newEnv(t)
	at := time.Now().UTC().Truncate(time.Second)
	e.seedCursor(e.repo, "pulls")
	e.exec(`update cursors set since=$2 where repo=$1 and stream='pulls'`, e.repo, at)
	n := e.f.AddIssue(e.repo, "new PR")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.IsPR = true
		is.UpdatedAt = at.Add(time.Hour)
		is.Reviews = []fake.Review{{ID: 90, State: "CHANGES_REQUESTED", SubmittedAt: at, UpdatedAt: at}}
	})
	e.replies(PullReview)
	var failed atomic.Bool
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path != "/graphql" {
			return
		}
		var q struct{ OperationName string }
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if q.OperationName == "PullReviews" && failed.CompareAndSwap(false, true) {
			e.f.FailReadOnce("/graphql", 500)
		}
	})
	if err := e.p.Poll(context.Background()); err == nil {
		t.Fatal("expected review failure")
	}
	e.p.rebuilt = nil
	e.f.BeforeRead(nil)
	e.poll()
	e.count(1, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", e.repo, n))
}
