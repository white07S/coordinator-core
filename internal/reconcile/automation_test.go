package reconcile

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
)

func (w *world) openPull(c claims.Claim, n int) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return w.claims.OpenPull(ctx, tx, claims.Pull{Repo: w.repo, Issue: n, Number: 100, Branch: c.Branch, HeadRepo: w.repo, Cause: "test"})
	}); err != nil {
		w.t.Fatal(err)
	}
}

// The board's workflow moves a claimed issue to In Review as its pull request opens, before the
// claim is seen in review: the claim stays open and goes to review.
func TestReconcileAutomationInReviewKeepsTheClaim(t *testing.T) {
	w := newWorld(t)
	n := w.issue("x")
	c := w.claimDelivered(w.agent())
	laterSecond()
	w.f.AutomateStatus(w.ids.ProjectID, w.repo, n, "In Review")
	w.poll()
	writes := len(w.f.Effects())
	w.round()
	w.deliver()
	if !w.open(c.ID) || w.status(n) != "In Review" || len(w.f.Effects()) != writes {
		t.Fatalf("open %v, Status %q: the automation's move changed something", w.open(c.ID), w.status(n))
	}
	w.openPull(c, n)
	w.deliver()
	w.poll()
	w.round()
	if w.count(`select count(*) from claims where id = $1::uuid and closed_at is null and state = 'review'`, c.ID) != 1 {
		t.Fatal("the claim is not in review")
	}
}

// A workflow's move elsewhere is not the owner's either: the Status is written again.
func TestReconcileAutomationMoveIsRepaired(t *testing.T) {
	w := newWorld(t)
	n := w.issue("x")
	c := w.claimDelivered(w.agent())
	laterSecond()
	w.f.AutomateStatus(w.ids.ProjectID, w.repo, n, "Backlog")
	w.poll()
	w.round()
	w.deliver()
	if !w.open(c.ID) || w.status(n) != "In Progress" {
		t.Fatalf("open %v, Status %q", w.open(c.ID), w.status(n))
	}
}

// A claim already released over the workflow's move is opened again for its pull request; one
// whose owner label was taken off stays released.
func TestReconcileReopensAClaimReleasedByMistake(t *testing.T) {
	for _, labelled := range []bool{true, false} {
		w := newWorld(t)
		a := w.agent()
		n := w.issue("x")
		c := w.claimDelivered(a)
		laterSecond()
		w.f.AutomateStatus(w.ids.ProjectID, w.repo, n, "In Review")
		if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return w.claims.CloseForOwnerEdit(ctx, tx, c.ID, "Released.")
		}); err != nil {
			t.Fatal(err)
		}
		if !labelled {
			if _, err := w.owner.RemoveLabel(context.Background(), github.Repo(w.repo), n, "owner:"+a); err != nil {
				t.Fatal(err)
			}
		}
		exec(t, w.s, `update claims set closed_at = now() - interval '30 days' where id = $1::uuid`, c.ID)
		w.deliver()
		w.poll()
		if labelled && !slices.Contains(w.labels(n), "owner:"+a) {
			t.Fatal("the owner label is gone")
		}
		exec(t, w.s, `insert into pull_requests (repo, number, state, head_ref, head_repo, body, updated_at)
			values ($1, 100, 'open', $2, $1, '', now())`, w.repo, c.Branch)
		w.round()
		w.deliver()
		if w.open(c.ID) != labelled {
			t.Fatalf("labelled %v: open %v", labelled, w.open(c.ID))
		}
	}
}

// moveStatus moves the issue's board Status as a person does.
func (w *world) moveStatus(n int, status string) {
	w.t.Helper()
	items, err := w.owner.BoardItems(context.Background(), w.ids.Login, 1)
	if err != nil || len(items) != 1 {
		w.t.Fatalf("board items: %v %v", items, err)
	}
	if _, err := w.owner.SetSingleSelect(context.Background(), w.ids.ProjectID, items[0].ItemID, w.ids.Status.ID,
		w.ids.Status.Options[status]); err != nil {
		w.t.Fatal(err)
	}
}

// A person's move releases the claim for good: a workflow's later move to In Review, as the open
// pull request causes, does not bring it back.
func TestReconcileAutomationAfterAPersonDoesNotReopen(t *testing.T) {
	w := newWorld(t)
	n := w.issue("x")
	c := w.claimDelivered(w.agent())
	laterSecond()
	w.moveStatus(n, "Backlog")
	w.poll()
	w.round()
	w.deliver()
	if w.open(c.ID) {
		t.Fatal("a person's move to Backlog did not release the claim")
	}
	exec(t, w.s, `insert into pull_requests (repo, number, state, head_ref, head_repo, body, updated_at)
		values ($1, 100, 'open', $2, $1, '', now())`, w.repo, c.Branch)
	laterSecond()
	w.f.AutomateStatus(w.ids.ProjectID, w.repo, n, "In Review")
	w.poll()
	w.round()
	if w.open(c.ID) {
		t.Fatal("the released claim was reopened")
	}
}

// A Status change the timeline does not show (yet) is nobody's: the claim stays.
func TestReconcileUnknownAuthorKeepsTheClaim(t *testing.T) {
	for _, status := range []string{"Backlog", "In Review"} {
		w := newWorld(t)
		n := w.issue("x")
		c := w.claimDelivered(w.agent())
		laterSecond()
		w.moveStatus(n, status)
		w.f.ForgetStatusEvents(w.repo, n)
		w.poll()
		w.round()
		if !w.open(c.ID) {
			t.Fatalf("%s: released although no person was established", status)
		}
	}
}
