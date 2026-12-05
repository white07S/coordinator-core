package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
)

func TestFirstPollBaselinesHistoryAndRebuildHonorsWatermark(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "issue")
	pr := e.f.AddIssue(e.repo, "PR")
	at := time.Now().UTC().Truncate(time.Second)
	e.comments(n, comment(10, at.Add(-24*time.Hour)), comment(11, at))
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) {
		is.IsPR = true
		is.Reviews = []fake.Review{{ID: 20, State: "COMMENTED", SubmittedAt: at.Add(-time.Hour), UpdatedAt: at}}
	})
	calls := map[Kind]int{}
	for _, kind := range []Kind{IssueComment, PullReview, PullOpened} {
		e.p.Handlers[kind] = handlerFunc(func(_ context.Context, _ pgx.Tx, event Event) error { calls[event.Kind]++; return nil })
	}
	e.poll()
	e.poll()
	for kind, count := range calls {
		if count != 0 {
			t.Fatalf("baseline dispatched %s %d times", kind, count)
		}
	}
	e.comments(n, comment(12, at.Add(time.Minute)))
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) {
		is.Reviews = append(is.Reviews, fake.Review{ID: 21, State: "COMMENTED", SubmittedAt: at.Add(-time.Hour), UpdatedAt: at.Add(time.Minute)})
	})
	e.poll()
	if calls[IssueComment] != 1 || calls[PullReview] != 1 {
		t.Fatalf("post-baseline events: %v", calls)
	}
	// New IDs from old history must not execute on rebuild, even without inbox rows.
	e.comments(n, comment(13, at.Add(-24*time.Hour)))
	e.f.EditIssue(e.repo, pr, func(is *fake.Issue) {
		is.Reviews = append(is.Reviews, fake.Review{ID: 22, State: "COMMENTED", SubmittedAt: at.Add(-time.Hour), UpdatedAt: at.Add(-time.Hour)})
	})
	historicPR := e.f.AddIssue(e.repo, "historic PR discovered on rebuild")
	e.f.EditIssue(e.repo, historicPR, func(is *fake.Issue) { is.IsPR = true; is.UpdatedAt = at.Add(-24 * time.Hour) })
	e.p.rebuilt = nil
	e.poll()
	if calls[IssueComment] != 1 || calls[PullReview] != 1 || calls[PullOpened] != 0 {
		t.Fatalf("rebuild dispatched history: %v", calls)
	}
	e.count(0, `select count(*) from inbox where source_id in ($1,$2)`, e.repo+":13", e.repo+":22")
}

func TestEmptyBaselineThenCommentAtOverlapBoundary(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "issue")
	calls := 0
	e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	e.poll()
	var watermark time.Time
	e.query(&watermark, `select since from cursors where repo=$1 and stream='comments'`, e.repo)
	boundary := watermark.Add(-overlap)
	e.comments(n, comment(10, boundary), comment(11, boundary.Add(-time.Second)))
	e.p.rebuilt = nil
	e.poll()
	if calls != 1 {
		t.Fatalf("boundary calls=%d want 1", calls)
	}
	e.count(1, `select count(*) from inbox where source_id=$1`, e.repo+":10")
}

func TestInboxPreventsHandlerCallAcrossDuplicatesAndCrash(t *testing.T) {
	e := newEnv(t)
	e.seedEvents()
	n := e.f.AddIssue(e.repo, "issue")
	calls := 0
	e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	e.comments(n, comment(10, time.Now()))
	e.f.EventDelivery(true, true)
	crash := errors.New("crash before comment cursor")
	e.p.beforeCursor = func(stream string) error {
		if stream == "comments" {
			return crash
		}
		return nil
	}
	if err := e.p.Poll(context.Background()); !errors.Is(err, crash) {
		t.Fatalf("got %v", err)
	}
	e.p.beforeCursor = nil
	e.p.rebuilt = nil
	e.poll()
	e.poll()
	if calls != 1 {
		t.Fatalf("handler calls=%d want exactly 1; no outbox uniqueness involved", calls)
	}
}

func TestFailedStreamDoesNotBlockOtherStreamsOrRebuildThem(t *testing.T) {
	e := newEnv(t)
	other := newEnv(t)
	e.f.AddRepo(other.repo)
	e.p.Config.Repositories = append(e.p.Config.Repositories, github.Repo(other.repo))
	e.f.AddIssue(e.repo, "first")
	e.f.AddIssue(other.repo, "second")
	n := e.f.AddIssue(e.repo, "pull")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.IsPR = true })
	e.f.FailReadOnce("/repos/"+e.repo+"/issues/comments?direction=asc&per_page=100&sort=updated", 500)
	if err := e.p.Poll(context.Background()); err == nil {
		t.Fatal("expected comment failure")
	}
	e.count(1, `select count(*) from issues where repo=$1`, other.repo)
	e.count(1, `select count(*) from pull_requests where repo=$1`, e.repo)
	e.count(1, `select count(*) from cursors where repo=$1 and stream=$2`, e.repo, fmt.Sprintf("reviews:%d", n))
	e.count(1, `select count(*) from cursors where repo=$1 and stream='board'`, e.p.boardKey())
	var issueIncremental, commentFull atomic.Bool
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path == "/repos/"+e.repo+"/issues" {
			issueIncremental.Store(r.URL.Query().Get("since") != "")
		}
		if r.URL.Path == "/repos/"+e.repo+"/issues/comments" {
			commentFull.Store(r.URL.Query().Get("since") == "")
		}
	})
	e.poll()
	if !issueIncremental.Load() || !commentFull.Load() {
		t.Fatal("rebuild status was not tracked per stream")
	}
}

func TestDeletedIssueRemovesBothDirectionsAndPollingContinues(t *testing.T) {
	for _, status := range []int{301, 404, 410} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newEnv(t)
			n := e.f.AddIssue(e.repo, "gone")
			other := e.f.AddIssue(e.repo, "survivor")
			e.poll()
			e.exec(`insert into dependencies(repo,issue,blocker_repo,blocker_issue) values($1,$2,$1,$3),($1,$3,$1,$2)`, e.repo, n, other)
			e.f.DeleteIssue(e.repo, n)
			if status == 301 {
				e.f.RedirectRead(fmt.Sprintf("/repos/%s/issues/%d", e.repo, n), fmt.Sprintf("/repos/%s/issues/%d", e.repo, other))
			} else {
				e.f.FailReadOnce(fmt.Sprintf("/repos/%s/issues/%d", e.repo, n), status)
			}
			e.poll()
			e.count(0, `select count(*) from issues where repo=$1 and number=$2`, e.repo, n)
			e.count(0, `select count(*) from dependencies where (repo=$1 and issue=$2) or (blocker_repo=$1 and blocker_issue=$2)`, e.repo, n)
			e.count(1, `select count(*) from cursors where repo=$1 and stream='pulls'`, e.repo)
		})
	}
}

func TestGoneCommentTargetDoesNotStopLaterComments(t *testing.T) {
	for _, status := range []int{301, 404, 410} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newEnv(t)
			e.seedEvents()
			gone := e.f.AddIssue(e.repo, "gone")
			n := e.f.AddIssue(e.repo, "survivor")
			e.comments(gone, comment(10, time.Now()))
			e.comments(n, comment(11, time.Now()))
			e.exec(`insert into dependencies(repo,issue,blocker_repo,blocker_issue) values($1,$2,$1,$3)`, e.repo, n, gone)
			if status == 301 {
				e.f.RedirectRead(fmt.Sprintf("/repos/%s/issues/%d", e.repo, gone), fmt.Sprintf("/repos/%s/issues/%d", e.repo, n))
			} else {
				e.f.FailReadOnce(fmt.Sprintf("/repos/%s/issues/%d", e.repo, gone), status)
			}
			calls := 0
			e.p.Handlers[IssueComment] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
			// Exercise the direct-lookup path, before the issue stream has seen either object.
			if err := e.p.pollComments(context.Background(), github.Repo(e.repo), true); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("calls %d want 1", calls)
			}
			e.count(0, `select count(*) from dependencies where repo=$1`, e.repo)
		})
	}
}

func TestReviewsReadOnlyOpenAndCurrentPullWindow(t *testing.T) {
	e := newEnv(t)
	at := time.Now().UTC().Truncate(time.Second)
	open := e.f.AddIssue(e.repo, "open PR")
	closed := e.f.AddIssue(e.repo, "historic closed PR")
	e.f.EditIssue(e.repo, open, func(is *fake.Issue) { is.IsPR = true })
	e.f.EditIssue(e.repo, closed, func(is *fake.Issue) { is.IsPR = true; is.State = "closed"; is.UpdatedAt = at.Add(-24 * time.Hour) })
	e.poll()
	var mu sync.Mutex
	reads := map[int]int{}
	e.f.BeforeRead(func(r *http.Request) {
		if r.URL.Path != "/graphql" {
			return
		}
		var q struct {
			OperationName string
			Variables     struct{ Number int }
		}
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if q.OperationName == "PullReviews" {
			mu.Lock()
			reads[q.Variables.Number]++
			mu.Unlock()
		}
	})
	calls := 0
	e.p.Handlers[PullReview] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	// A review does not need to touch the PR timestamp. Old submission, new update is eligible.
	e.f.EditIssue(e.repo, open, func(is *fake.Issue) {
		is.Reviews = []fake.Review{{ID: 10, State: "COMMENTED", SubmittedAt: at.Add(-time.Hour), UpdatedAt: at.Add(time.Second)}}
	})
	e.poll()
	// Closing it still requires a final review read in this pulls window.
	e.f.EditIssue(e.repo, open, func(is *fake.Issue) {
		is.State = "closed"
		is.UpdatedAt = at.Add(2 * time.Second)
		is.Reviews = append(is.Reviews, fake.Review{ID: 11, State: "COMMENTED", SubmittedAt: at, UpdatedAt: at.Add(2 * time.Second)})
	})
	e.poll()
	e.poll() // The unchanged pulls window must not repeatedly read an already-closed PR.
	mu.Lock()
	defer mu.Unlock()
	if reads[open] != 2 || reads[closed] != 0 || calls != 2 {
		t.Fatalf("review reads=%v calls=%d", reads, calls)
	}
}

func TestDependenciesUseBulkOpenSnapshot(t *testing.T) {
	e := newEnv(t)
	open := e.f.AddIssue(e.repo, "open issue")
	e.f.AddIssue(e.repo, "another open issue")
	closed := e.f.AddIssue(e.repo, "closed blocker")
	e.f.EditIssue(e.repo, closed, func(is *fake.Issue) { is.State = "closed" })
	id := e.f.Issue(e.repo, closed).ID
	e.f.EditIssue(e.repo, open, func(is *fake.Issue) { is.BlockedBy = []int64{id} })
	// Populate the mirror before measuring this independent stream.
	if err := e.p.pollIssues(context.Background(), github.Repo(e.repo), true); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	e.f.BeforeRead(func(*http.Request) { requests.Add(1) })
	if err := e.p.pollDependencies(context.Background(), github.Repo(e.repo)); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("dependency reads=%d want one bulk request", requests.Load())
	}
	e.count(1, `select count(*) from dependencies where repo=$1 and issue=$2 and blocker_issue=$3`, e.repo, open, closed)
}

func TestFailedFinalReviewRetriesAfterPullWindowMoves(t *testing.T) {
	e := newEnv(t)
	at := time.Now().UTC().Truncate(time.Second)
	n := e.f.AddIssue(e.repo, "PR")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.IsPR = true })
	e.poll()
	calls := 0
	e.p.Handlers[PullReview] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.State = "closed"
		is.UpdatedAt = at.Add(time.Second)
		is.Reviews = []fake.Review{{ID: 40, State: "COMMENTED", SubmittedAt: at, UpdatedAt: at.Add(time.Second)}}
	})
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
	e.exec(`update cursors set since=$2 where repo=$1 and stream='pulls'`, e.repo, at.Add(time.Hour))
	e.p.rebuilt = nil
	e.f.BeforeRead(nil)
	e.poll()
	e.poll()
	if calls != 1 {
		t.Fatalf("final review calls=%d want 1", calls)
	}
}

func TestClosingAtSameTimestampStillReadsReviews(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "PR")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) { is.IsPR = true })
	e.poll()
	calls := 0
	e.p.Handlers[PullReview] = handlerFunc(func(context.Context, pgx.Tx, Event) error { calls++; return nil })
	// GitHub timestamps have second precision. Closing need not strictly advance updated_at.
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.State = "closed"
		is.Reviews = []fake.Review{{ID: 50, State: "COMMENTED", SubmittedAt: time.Now(), UpdatedAt: time.Now()}}
	})
	e.poll()
	if calls != 1 {
		t.Fatalf("same-timestamp final review calls=%d want 1", calls)
	}
}

func TestNewPullDispatchesReviewsFromPullsWatermark(t *testing.T) {
	e := newEnv(t)
	at := time.Now().UTC().Truncate(time.Second)
	e.seedCursor(e.repo, "pulls")
	e.exec(`update cursors set since=$2 where repo=$1 and stream='pulls'`, e.repo, at)
	n := e.f.AddIssue(e.repo, "new PR with same-round reviews")
	e.f.EditIssue(e.repo, n, func(is *fake.Issue) {
		is.IsPR = true
		// Advancing pulls must not narrow the review window in this round.
		is.UpdatedAt = at.Add(time.Hour)
		is.Reviews = []fake.Review{
			{ID: 80, State: "CHANGES_REQUESTED", SubmittedAt: at, UpdatedAt: at},
			{ID: 81, State: "COMMENTED", SubmittedAt: at.Add(-overlap), UpdatedAt: at.Add(-overlap)},
			{ID: 82, State: "COMMENTED", SubmittedAt: at.Add(-overlap - time.Second), UpdatedAt: at.Add(-overlap - time.Second)},
		}
	})
	e.replies(PullOpened, PullReview)
	e.poll()
	e.poll()
	e.count(3, `select count(*) from outbox where order_key=$1`, fmt.Sprintf("%s#%d", e.repo, n))
	e.count(1, `select count(*) from inbox where source='pull_opened' and source_id like $1 || ':%'`, e.repo)
	e.count(2, `select count(*) from inbox where source='pull_review' and source_id in ($1,$2)`, e.repo+":80", e.repo+":81")
	e.count(0, `select count(*) from inbox where source_id=$1`, e.repo+":82")
}
