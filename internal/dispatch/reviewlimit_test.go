package dispatch

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/reviews"
)

// reviewed is a reviewWorld whose loop reviewed head 1 in round `rounds` of 3, with one blocking
// finding in the given state.
func reviewed(t *testing.T, rounds int, finding string) (w *world, claim, branch string) {
	t.Helper()
	w, claim = reviewWorld(t)
	w.one(`select branch from claims where id = $1::uuid`, []any{&branch}, claim)
	w.pulls.heads[branch] = sha("1")
	var rid string
	w.one(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, round, state, verdict)
		values ($1, 31, 30, $2::uuid, $3, 'main', 'claude', 'codex', $4, 'posted', 'changes') returning id::text`,
		[]any{&rid}, w.repo, claim, sha("1"), rounds)
	w.exec(`insert into review_findings (repo, pull, n, review_id, round, severity, file, claim, proof_kind, proof, fingerprint, state)
		values ($1, 31, 1, $2::uuid, 1, 'blocking', 'b.go', 'x', 'rule', 'r', 'fp', $3)`, w.repo, rid, finding)
	w.exec(`insert into review_loops (repo, pull, rounds, last_head) values ($1, 31, $2, $3)`, w.repo, rounds, sha("1"))
	w.exec(`update dispatches set done_at = now() - interval '10 minutes'`) // not a quick death
	return w, claim, branch
}

func (w *world) push(branch, head string) {
	w.pulls.heads[branch], w.pulls.pr.Head.SHA, w.pulls.delta = head, head, []string{"b.go"}
}

func (w *world) ownerReview() (reply string) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		reply, err = reviews.Owner(ctx, tx, w.repo, 31, "review", "", "")
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return reply
}

func (w *world) reviewsOf(head string) (n int) {
	w.t.Helper()
	w.one(`select count(*) from reviews where repo = $1 and kind = 'review' and head_sha = $2`, []any{&n}, w.repo, head)
	return n
}

// A loop that used all its rounds does not wait silently for a new head: it stops for the owner,
// once, with the reason, and /review grants one more round.
func TestNewHeadAtTheRoundLimitStopsTheLoop(t *testing.T) {
	for name, earlier := range map[string]bool{"new": false, "reviewed in an earlier round": true} {
		t.Run(name, func(t *testing.T) { newHeadAtTheLimit(t, earlier) })
	}
}

func newHeadAtTheLimit(t *testing.T, earlier bool) {
	w, claim, branch := reviewed(t, 3, "fixed")
	was := 0
	if earlier {
		was = 1
		w.exec(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, round, state, verdict)
			values ($1, 31, 30, $2::uuid, $3, 'main', 'claude', 'codex', 2, 'posted', 'changes')`, w.repo, claim, sha("2"))
	}
	w.push(branch, sha("2"))
	for range 2 {
		w.d.reviewChecked = nil
		w.round()
	}
	var why string
	var labels, comments int
	w.one(`select coalesce(stuck_reason, '') from review_loops where repo = $1 and pull = 31`, []any{&why}, w.repo)
	w.one(`select count(*) from outbox where payload->>'repo' = $1 and payload->'args'->>'name' = $2
		and (payload->'args'->>'present')::boolean`, []any{&labels}, w.repo, reviews.StuckLabel)
	w.one(`select count(*) from outbox where payload->>'repo' = $1 and idem_key like 'review-limit:%'`, []any{&comments}, w.repo)
	if !strings.Contains(why, "3 rounds") || labels != 1 || comments != 1 || w.reviewsOf(sha("2")) != was {
		t.Fatalf("stuck %q, %d labels, %d comments, %d reviews", why, labels, comments, w.reviewsOf(sha("2")))
	}
	if reply := w.ownerReview(); !strings.Contains(reply, "one more round") {
		t.Fatalf("reply %q", reply)
	}
	w.d.reviewChecked = nil
	w.round()
	if _, ok := w.reviewStart(); !ok || w.reviewsOf(sha("2")) != 1+was {
		t.Fatal("no round granted")
	}
}

// /review on a loop at its round limit that never said it stopped is answered, and grants a round.
func TestReviewCommandAtTheLimitOfALoopNotStopped(t *testing.T) {
	w, _, _ := reviewed(t, 3, "open")
	w.exec(`update review_findings set answer = 'fixed', answer_commit = 'abcdef1', answered_at = now() where repo = $1`, w.repo)
	if reply := w.ownerReview(); !strings.Contains(reply, "one more round") {
		t.Fatalf("reply %q", reply)
	}
	w.d.reviewChecked = nil
	w.round()
	var n int
	w.one(`select count(*) from reviews where repo = $1 and kind = 'review' and round = 4`, []any{&n}, w.repo)
	if n != 1 {
		t.Fatalf("%d rounds granted", n)
	}
}

// A clean loop at its limit leaves the answer to the dispatcher, and says so at once.
func TestReviewCommandAtTheLimitOfACleanLoop(t *testing.T) {
	w, _, _ := reviewed(t, 3, "fixed")
	if reply := w.ownerReview(); !strings.Contains(reply, "round limit") {
		t.Fatalf("reply %q", reply)
	}
}

// The owner's own changes-requested comes off once its round pushed, though a finding of the
// review is unanswered: that is the next review's. A round that pushed nothing keeps the label
// and starts no other; a head pushed later is still reviewed, with the label left on.
func TestOwnersLabelRounds(t *testing.T) {
	for name, pushes := range map[string]bool{"pushed": true, "nothing pushed": false} {
		t.Run(name, func(t *testing.T) { ownersLabelRound(t, pushes) })
	}
}

func ownersLabelRound(t *testing.T, pushes bool) {
	w, claim, branch := reviewed(t, 1, "open")
	w.exec(`update claims set changes_requested = true where id = $1::uuid`, claim)
	deliver, labelled := w.github(30, "changes-requested")
	w.round()
	starts := w.workStarts(w.sync(SyncRequest{}))
	if len(starts) != 1 {
		t.Fatalf("fix rounds %+v", starts)
	}
	w.sync(SyncRequest{Done: []DoneReport{{ID: starts[0].ID, OK: true}}})
	if pushes {
		w.push(branch, sha("2"))
	}
	w.sync(SyncRequest{Sessions: []SessionReport{{SessionID: starts[0].SessionID, Alive: false}}})
	w.exec(`update dispatches set done_at = now() - interval '10 minutes'`)
	w.round()
	deliver()
	if labelled() == pushes {
		t.Fatalf("pushed %v, labelled %v", pushes, labelled())
	}
	if pushes {
		return
	}
	w.round()
	if starts := w.workStarts(w.sync(SyncRequest{})); len(starts) != 0 {
		t.Fatalf("another round for the same label: %+v", starts)
	}
	w.push(branch, sha("3")) // pushed after the round
	w.d.reviewChecked = nil
	w.round()
	if _, ok := w.reviewStart(); !ok || w.reviewsOf(sha("3")) != 1 || !labelled() {
		t.Fatalf("%d reviews of the new head, labelled %v", w.reviewsOf(sha("3")), labelled())
	}
}

// The review stage's request whose round ended unpushed is taken back once the head is newer
// than the last reviewed one, and that head is reviewed.
func TestUnpushedRoundWithANewerHeadIsReviewed(t *testing.T) {
	w, claim, branch := reviewed(t, 1, "open")
	w.exec(`update claims set changes_requested = true, fix_abandoned_at = now(), fix_waiting = 'unpushed' where id = $1::uuid`, claim)
	w.exec(`update review_loops set requested_at = now(), requested_seen = true where repo = $1`, w.repo)
	deliver, labelled := w.github(30, "changes-requested")
	w.push(branch, sha("2"))
	w.d.reviewChecked = nil
	w.round()
	w.round()
	deliver()
	if w.reviewsOf(sha("2")) != 1 || labelled() {
		t.Fatalf("%d reviews of the new head, labelled %v", w.reviewsOf(sha("2")), labelled())
	}
}
