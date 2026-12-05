package intake

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/poller"
	"github.com/white07S/coordinator-core/internal/reconcile"
)

func TestPendingBlockerDoesNotFightReconcile(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	p := &poller.Poller{Store: e.s.Store, GitHub: e.w.GitHub, Leader: e.w.Leader,
		Config: poller.Config{Repositories: []github.Repo{github.Repo(e.repo)}, BoardLogin: e.s.Board.Login, BoardNumber: e.s.Board.Number}}
	r := &reconcile.Reconciler{Store: e.s.Store, GitHub: e.w.GitHub, Leader: e.w.Leader, Board: e.s.Board,
		Claims: &claims.Service{Store: e.s.Store, Board: e.s.Board}, Repos: []string{e.repo}, Settle: time.Nanosecond}
	t.Cleanup(func() {
		e.exec(`delete from board_items where board=$1`, fmt.Sprintf("%s/%d", e.s.Board.Login, e.s.Board.Number))
		e.exec(`delete from cursors where repo=$1`, e.repo)
	})
	poll := func() {
		t.Helper()
		if err := p.Poll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	round := func() {
		t.Helper()
		if err := r.Round(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a, b := e.task(), e.task()
	a.BlockedBy = "request:" + b.RequestID
	e.submit(a)
	e.deliverCreation(a.RequestID)
	for range 3 {
		e.advance()
		e.drainFollowups()
		poll()
		round()
		e.drainFollowups()
		poll()
	}
	if n := e.count(`select count(*) from outbox where payload->>'repo'=$1 and field='label:blocked'`, e.repo); n != 0 {
		t.Fatalf("pending blocker caused %d blocked writes", n)
	}
	if n := e.count(`select count(*) from outbox where payload->>'repo'=$1`, e.repo); n != 6 {
		t.Fatalf("pending rounds repeated writes: %d", n)
	}
	e.submit(b)
	e.deliverCreation(b.RequestID)
	e.advance()
	e.drainFollowups()
	if n := e.count(`select count(*) from outbox where payload->>'repo'=$1 and field='label:blocked'`, e.repo); n != 0 {
		t.Fatal("intake labelled a link before observation")
	}
	for range 3 {
		poll()
		round()
		e.drainFollowups()
		poll()
		e.advance()
		e.drainFollowups()
	}
	ar := e.submit(a)
	if !slices.Contains(e.f.Issue(e.repo, ar.Number).Labels, "blocked") {
		t.Fatal("reconcile did not label the observed link")
	}
	if n := e.count(`select count(*) from outbox where payload->>'repo'=$1 and field='label:blocked'`, e.repo); n != 1 {
		t.Fatalf("resolved blocker caused %d writes, want one", n)
	}
}

func TestPendingBlockerDeadline(t *testing.T) {
	for _, kind := range []string{"never_submitted", "transient_refusal", "creation_pending"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			if e.s.PendingBlockerTimeout != 24*time.Hour {
				t.Fatalf("default timeout %s", e.s.PendingBlockerTimeout)
			}
			e.s.PendingBlockerTimeout = 2 * time.Hour
			a, b := e.task(), e.task()
			a.BlockedBy = "request:" + b.RequestID
			switch kind {
			case "transient_refusal":
				b.BlockedBy = "#999"
				if r := e.submit(b); r.Status != "refused" {
					t.Fatal(r)
				}
			case "creation_pending":
				e.submit(b)
			}
			e.submit(a)
			e.deliverCreation(a.RequestID)
			e.exec(`update intake set created_at=now()-interval '1 hour' where request_id=$1`, a.RequestID)
			e.advance()
			e.drainFollowups()
			ar := e.submit(a)
			if len(e.f.Issue(e.repo, ar.Number).Comments) != 0 {
				t.Fatal("expired before configured deadline")
			}
			e.exec(`update intake set created_at=now()-interval '3 hours' where request_id=$1`, a.RequestID)
			for range 3 {
				e.advance()
				e.drainFollowups()
			}
			comments := e.f.Issue(e.repo, ar.Number).Comments
			if len(comments) != 1 || !strings.Contains(comments[0].Body, a.BlockedBy) || !strings.Contains(comments[0].Body, "deadline") {
				t.Fatalf("expiry comments: %+v", comments)
			}
			if n := e.count(`select count(*) from intake_edges where request_id=$1`, a.RequestID); n != 0 {
				t.Fatal("expired reservation kept")
			}
			if n := e.count(`select count(*) from intake where request_id=$1 and followups_enqueued`, a.RequestID); n != 1 {
				t.Fatal("expired followups unfinished")
			}
			if kind != "creation_pending" {
				b.BlockedBy = "none"
				e.submit(b)
			}
			e.deliverCreation(b.RequestID)
			e.advance()
			e.drainFollowups()
			if len(e.f.Issue(e.repo, ar.Number).BlockedBy) != 0 {
				t.Fatal("expired link reappeared")
			}
		})
	}
}

func TestDeadCreationRetiresReservations(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	a.BlockedBy = "request:" + b.RequestID
	e.submit(a)
	e.exec(`update outbox set state='dead',last_error='forbidden' where idem_key=$1`, creationKey(a.RequestID))
	for range 2 {
		e.advance()
	}
	if n := e.count(`select count(*) from intake_edges where request_id=$1`, a.RequestID); n != 0 {
		t.Fatal("dead creation kept reservation")
	}
	b.BlockedBy = "request:" + a.RequestID
	if r := e.submit(b); r.Status != "accepted_pending" {
		t.Fatalf("retired reservation caused false cycle: %+v", r)
	}
}

func TestRevivedCreationRefreshesFailedResult(t *testing.T) {
	for _, observePending := range []bool{true, false} {
		t.Run(fmt.Sprint(observePending), func(t *testing.T) {
			e := newEnv(t)
			a := e.task()
			e.submit(a)
			e.exec(`update outbox set state='dead',last_error='forbidden' where idem_key=$1`, creationKey(a.RequestID))
			if r := e.submit(a); r.Status != "failed" || r.Reason == "" {
				t.Fatal(r)
			}
			e.exec(`update outbox set state='pending',last_error=null where idem_key=$1`, creationKey(a.RequestID))
			if observePending {
				if r := e.submit(a); r.Status != "accepted_pending" || r.Reason != "" || r.Number != 0 {
					t.Fatalf("stale failure: %+v", r)
				}
			}
			e.deliverCreation(a.RequestID)
			if r := e.submit(a); r.Status != "created" || r.Number == 0 || r.Reason != "" {
				t.Fatalf("stale failure after creation: %+v", r)
			}
		})
	}
}

func TestClosedTaskAbandonsPendingBlockerOnce(t *testing.T) {
	for _, resolveBeforeScan := range []bool{false, true} {
		t.Run(fmt.Sprint(resolveBeforeScan), func(t *testing.T) {
			e := newEnv(t)
			a, b := e.task(), e.task()
			a.BlockedBy = "request:" + b.RequestID
			e.submit(a)
			e.deliverCreation(a.RequestID)
			e.advance()
			e.drainFollowups()
			ar := e.submit(a)
			e.mirror(e.repo, ar.Number)
			e.exec(`update issues set state='closed' where repo=$1 and number=$2`, e.repo, ar.Number)
			if resolveBeforeScan {
				e.submit(b)
				e.deliverCreation(b.RequestID)
			}
			for range 3 {
				e.advance()
				e.drainFollowups()
			}
			comments := e.f.Issue(e.repo, ar.Number).Comments
			if len(comments) != 1 || !strings.Contains(comments[0].Body, a.BlockedBy) || !strings.Contains(comments[0].Body, "closed") {
				t.Fatalf("closed task comments: %+v", comments)
			}
			if !resolveBeforeScan {
				e.submit(b)
				e.deliverCreation(b.RequestID)
			}
			e.advance()
			e.drainFollowups()
			if len(e.f.Issue(e.repo, ar.Number).BlockedBy) != 0 {
				t.Fatal("closed task acquired dropped link")
			}
			if n := e.count(`select count(*) from intake_edges where request_id=$1`, a.RequestID); n != 0 {
				t.Fatal("closed reservation retained")
			}
		})
	}
}
