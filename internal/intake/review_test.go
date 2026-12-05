package intake

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/outbox"
)

func (e *testEnv) advance() {
	e.t.Helper()
	if err := e.s.Advance(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func TestOptionalDropdownAndNone(t *testing.T) {
	e := newEnv(t)
	for _, none := range []string{"none", "None", "none."} {
		task := e.task()
		task.BlockedBy = none
		task.Prefers = "_No response_"
		task.Model = "_No response_"
		task.Status = "_No response_"
		if r := e.submit(task); r.Status != "accepted_pending" {
			t.Fatalf("%s: %+v", none, r)
		}
	}
}

func TestMirrorRefusalCanBeRetried(t *testing.T) {
	e := newEnv(t)
	n := e.f.AddIssue(e.repo, "blocker")
	task := e.task()
	task.BlockedBy = fmt.Sprintf("#%d", n)
	if r := e.submit(task); r.Status != "refused" {
		t.Fatal(r)
	}
	e.mirror(e.repo, n)
	if r := e.submit(task); r.Status != "accepted_pending" {
		t.Fatalf("poll did not unblock retry: %+v", r)
	}
}

func TestChildParentPreflightOutsideTransaction(t *testing.T) {
	e := newEnv(t)
	parent := e.f.AddIssue(e.other, "existing parent")
	child := e.f.AddIssue(e.repo, "child")
	e.mirror(e.repo, child)
	if _, err := e.s.GitHub.AddSubIssue(context.Background(), github.Repo(e.other), parent, e.f.Issue(e.repo, child).ID); err != nil {
		t.Fatal(err)
	}
	task := e.task()
	task.Size = "L"
	task.SubIssues = []string{fmt.Sprintf("#%d", child)}
	// Holding graph_lock must not delay the read or this refusal.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := e.s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
			return err
		}
		r, err := e.s.Submit(ctx, e.agent, task)
		if err != nil {
			return err
		}
		if r.Status != "refused" || !strings.Contains(r.Reason, fmt.Sprintf("%s#%d", e.other, parent)) {
			t.Fatalf("parent not refused: %+v", r)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.count(`select count(*) from requests where request_id=$1`, task.RequestID); n != 0 {
		t.Fatal("parent refusal persisted")
	}
	// A failed read cannot be treated as no parent.
	e.f.FailReadOnce(fmt.Sprintf("/repos/%s/issues/%d/parent", e.repo, child), http.StatusInternalServerError)
	if _, err := e.s.Submit(context.Background(), e.agent, task); err == nil {
		t.Fatal("parent read failure ignored")
	}
}

func TestBoardProceedsWhileRequestBlockerPending(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	a.BlockedBy = "request:" + b.RequestID
	e.submit(a)
	e.deliverCreation(a.RequestID)
	e.advance()
	e.drainFollowups()
	r := e.submit(a)
	issue := e.f.Issue(e.repo, r.Number)
	if e.f.ItemValue("P", issue.NodeID, "Status") != "Backlog" || !strings.Contains(strings.Join(issue.Labels, ","), "type:feature") {
		t.Fatal("pending link blocked board/labels")
	}
	before := e.count(`select count(*) from outbox where payload->>'repo'=$1`, e.repo)
	e.advance()
	if after := e.count(`select count(*) from outbox where payload->>'repo'=$1`, e.repo); after != before {
		t.Fatal("pending retries repeat field generations")
	}
}

func TestMissingLinksAreAbandonedOnce(t *testing.T) {
	for _, kind := range []string{"parent", "child", "blocker", "refused_request", "dead_request"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			task := e.task()
			var ref string
			if strings.HasSuffix(kind, "request") {
				b := e.task()
				ref = "request:" + b.RequestID
				task.BlockedBy = ref
				if kind == "refused_request" {
					b.Goal = ""
					e.submit(b)
				} else {
					e.submit(b)
					e.exec(`update outbox set state='dead',last_error='creation forbidden' where idem_key=$1`, creationKey(b.RequestID))
				}
			} else {
				n := e.f.AddIssue(e.other, "related")
				e.mirror(e.other, n)
				ref = fmt.Sprintf("%s#%d", e.other, n)
				switch kind {
				case "parent":
					task.Parent = ref
				case "child":
					task.SubIssues = []string{ref}
				case "blocker":
					task.BlockedBy = ref
				}
			}
			if r := e.submit(task); r.Status != "accepted_pending" {
				t.Fatal(r)
			}
			e.deliverCreation(task.RequestID)
			e.exec(`delete from issues where repo=$1`, e.other)
			for range 3 {
				e.advance()
				e.drainFollowups()
			}
			r := e.submit(task)
			is := e.f.Issue(e.repo, r.Number)
			if e.f.ItemValue("P", is.NodeID, "Status") != "Backlog" {
				t.Fatal("missing link blocked fields")
			}
			if len(is.Comments) != 1 || !strings.Contains(is.Comments[0].Body, ref) {
				t.Fatalf("comments=%+v", is.Comments)
			}
			if n := e.count(`select count(*) from audit_log where repo=$1 and issue=$2 and action='intake.link_abandoned'`, e.repo, r.Number); n != 1 {
				t.Fatalf("audit count=%d", n)
			}
			if n := e.count(`select count(*) from intake where request_id=$1 and followups_enqueued`, task.RequestID); n != 1 {
				t.Fatal("followups never finished")
			}
		})
	}
}

func TestCreationDeadReturnsFailed(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	e.submit(task)
	e.f.FailNextWrites(1, http.StatusForbidden)
	e.w.Scopes = []string{"intake:" + task.RequestID}
	if _, err := e.w.DeliverOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := e.submit(task)
	if r.Status != "failed" || r.Reason == "" {
		t.Fatalf("dead creation: %+v", r)
	}
	if again := e.submit(task); again != r {
		t.Fatalf("failure changed: %+v", again)
	}
}

func TestRefusedDeliveredLinksAreAbandonedOnce(t *testing.T) {
	for _, kind := range []string{"parent", "child", "blocker"} {
		t.Run(kind, func(t *testing.T) {
			e := newEnv(t)
			task := e.task()
			n := e.f.AddIssue(e.other, "related")
			e.mirror(e.other, n)
			ref := fmt.Sprintf("%s#%d", e.other, n)
			switch kind {
			case "parent":
				task.Parent = ref
			case "child":
				task.SubIssues = []string{ref}
			case "blocker":
				task.BlockedBy = ref
			}
			e.submit(task)
			e.deliverCreation(task.RequestID)
			e.advance()
			// Deliver preceding writes, then have GitHub refuse the link itself.
			suffix := map[string]string{"parent": "parent", "child": "sub:" + ref, "blocker": "blocker:" + ref}[kind]
			key := "intake:" + task.RequestID + ":" + suffix
			e.w.Scopes = []string{e.repo}
			for e.count(`select count(*) from outbox o where o.payload->>'repo'=any($1) and o.state='pending' and o.id<(select id from outbox where idem_key=$2)`, e.s.Repositories, key) > 0 {
				if did, err := e.w.DeliverOne(context.Background()); err != nil || !did {
					t.Fatalf("before link: %v %v", did, err)
				}
			}
			e.f.FailNextWrites(1, http.StatusUnprocessableEntity)
			if did, err := e.w.DeliverOne(context.Background()); err != nil || !did {
				t.Fatalf("link: %v %v", did, err)
			}
			if e.count(`select count(*) from outbox where idem_key=$1 and state='dead'`, key) != 1 {
				t.Fatal("link was not refused")
			}
			r := e.submit(task)
			// A later write on the same issue must become deliverable after recovery.
			err := e.s.Store.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
				return outbox.Enqueue(ctx, tx, outbox.Write{Repo: e.repo, Issue: r.Number, Payload: outbox.Label{Name: "later", Present: true}})
			})
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				e.advance()
				e.drainFollowups()
			}
			is := e.f.Issue(e.repo, r.Number)
			if len(is.Comments) != 1 || !strings.Contains(is.Comments[0].Body, ref) {
				t.Fatalf("comments=%+v", is.Comments)
			}
			if !strings.Contains(strings.Join(is.Labels, ","), "later") {
				t.Fatal("dead link blocked later writes")
			}
			if e.count(`select count(*) from audit_log where repo=any($1) and action in ('write.dead','intake.link_abandoned')`, e.s.Repositories) != 1 {
				t.Fatal("wrong audit count")
			}
		})
	}
}

func TestClosedReservationRetiredWithoutMirroredLink(t *testing.T) {
	e := newEnv(t)
	a, b := e.task(), e.task()
	a.BlockedBy = "request:" + b.RequestID
	e.submit(a)
	e.deliverCreation(a.RequestID)
	r := e.submit(a)
	e.mirror(e.repo, r.Number)
	e.exec(`update issues set state='closed' where repo=$1 and number=$2`, e.repo, r.Number)
	e.advance()
	if e.count(`select count(*) from intake_edges where request_id=$1`, a.RequestID) != 0 {
		t.Fatal("closed task kept reservation")
	}
}

func TestCompletedCreationDoesNotJoinMirroredBodies(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	e.submit(task)
	e.deliverCreation(task.RequestID)
	// Copies of a marker must not fan out a completed receipt's alias query.
	for range 3 {
		n := e.f.AddIssue(e.repo, "copy of body")
		e.mirror(e.repo, n)
		e.exec(`update issues set body=$3 where repo=$1 and number=$2`, e.repo, n, outbox.Marker(creationKey(task.RequestID)))
	}
	if n := e.count(`select count(*) from (`+creationAliases+`) aliases where request_id=$1`, task.RequestID); n != 1 {
		t.Fatalf("completed receipt joined %d mirrored bodies", n)
	}
}

func TestAbandonedHierarchyDoesNotReappearWhileDependencyWaits(t *testing.T) {
	e := newEnv(t)
	task, b := e.task(), e.task()
	child := e.f.AddIssue(e.other, "child")
	parent := e.f.AddIssue(e.other, "parent")
	e.mirror(e.other, child)
	e.mirror(e.other, parent)
	task.SubIssues = []string{fmt.Sprintf("%s#%d", e.other, child)}
	task.Parent = fmt.Sprintf("%s#%d", e.other, parent)
	task.BlockedBy = "request:" + b.RequestID
	e.submit(task)
	e.deliverCreation(task.RequestID)
	e.exec(`delete from issues where repo=$1`, e.other)
	e.advance()
	e.mirror(e.other, child)
	e.mirror(e.other, parent)
	e.advance()
	e.drainFollowups()
	r := e.submit(task)
	if n := e.count(`select count(*) from outbox where starts_with(idem_key,$1) and kind='sub_issue'`, "intake:"+task.RequestID+":"); n != 0 {
		t.Fatal("abandoned hierarchy retried")
	}
	if len(e.f.Issue(e.repo, r.Number).Comments) != 2 {
		t.Fatal("expected one notice per abandoned link")
	}
}

func TestRequestBlockerFromAnotherMethodIsAbandoned(t *testing.T) {
	e := newEnv(t)
	task := e.task()
	id := uuid()
	task.BlockedBy = "request:" + id
	e.exec(`insert into requests(request_id,agent,method,result) values($1,$2,'release','{"ok":true}')`, id, e.agent)
	e.submit(task)
	e.deliverCreation(task.RequestID)
	e.advance()
	e.drainFollowups()
	r := e.submit(task)
	is := e.f.Issue(e.repo, r.Number)
	if len(is.Comments) != 1 || !strings.Contains(is.Comments[0].Body, "another method") {
		t.Fatalf("comments=%+v", is.Comments)
	}
}
