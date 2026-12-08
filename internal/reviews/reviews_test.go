package reviews

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
	"github.com/white07S/coordinator-core/prompts"
)

type world struct {
	t     *testing.T
	s     *store.Store
	repo  string
	agent string
	claim string
}

const theSpec = "### Goal\n\nA pricing package.\n\n### Not in scope\n\nNo customer names in the docs."

func newWorld(t *testing.T) *world {
	t.Helper()
	s := storetest.OpenSchema(t, "test_reviews")
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	w := &world{t: t, s: s, repo: fmt.Sprintf("t/r%x", b), agent: fmt.Sprintf("r%x-claude", b)}
	w.exec(`insert into agents (name, provider, token_hash) values ($1, 'claude', $2)`, w.agent, []byte(w.agent))
	w.one(`insert into claims (repo, issue, agent, state, pull_number, fence) values ($1, 7, $2, 'review', 8, 5) returning id::text`,
		[]any{&w.claim}, w.repo, w.agent)
	return w
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql, args...)
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) one(sql string, dest []any, args ...any) {
	w.t.Helper()
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, sql, args...).Scan(dest...)
	}); err != nil {
		w.t.Fatal(err)
	}
}

// running is the review of a head in a round (a delta for round 2+), by Codex, with token tok.
func (w *world) running(head, tok string, round int, delta string) string {
	w.t.Helper()
	var id string
	w.one(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state,
		attempts, token_hash, model, pr_body, spec, round, delta_files, session_id, changes_code) values ($1, 8, 7, $2::uuid, $3, 'main', 'claude', 'codex',
		'running', 1, $4, 'gpt-x', 'The description: everything is tested.', $5, $6, $7::jsonb, $8::uuid, false) returning id::text`,
		[]any{&id}, w.repo, w.claim, head, hash(w.tok(tok)), theSpec, round, nullable(delta), w.session())
	return id
}

// session is a running reviewer session.
func (w *world) session() string {
	w.t.Helper()
	var id string
	w.one(`insert into sessions (agent, provider, started_by, state) values ($1, 'claude', 'dispatcher', 'running') returning id::text`,
		[]any{&id}, w.agent)
	return id
}

// tok is a token unique to this world (the schema is shared by the package's tests).
func (w *world) tok(t string) string { return w.repo + ":" + t }

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// review sends a whole review and its (empty) notes: the review is posted.
func (w *world) review(id string, in Submission) {
	w.t.Helper()
	ctx := context.Background()
	if _, err := Submit(ctx, w.s, id, in, nil); err != nil {
		w.t.Fatalf("review: %v", err)
	}
	if _, err := Submit(ctx, w.s, id, Submission{Stage: "notes"}, nil); err != nil {
		w.t.Fatalf("notes: %v", err)
	}
}

func (w *world) outbox() []string {
	w.t.Helper()
	var out []string
	if err := w.s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select kind || ' #' || (payload->>'issue') || ' ' || coalesce(payload->'args'->>'name', '') ||
			coalesce(payload->'args'->>'present', '') || coalesce(payload->'args'->>'commit', '')
			from outbox where payload->>'repo' = $1 order by id`, w.repo)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	}); err != nil {
		w.t.Fatal(err)
	}
	return out
}

func (w *world) finding(n int) (state, decision, by string) {
	w.t.Helper()
	var d, b *string
	w.one(`select state, decision, decided_by from review_findings where repo = $1 and pull = 8 and n = $2`, []any{&state, &d, &b}, w.repo, n)
	if d != nil {
		decision = *d
	}
	if b != nil {
		by = *b
	}
	return
}

func refused(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("%s: not refused: %v", what, err)
	}
}

var leak = Finding{Severity: "blocking", File: "internal/pricing/rates.go", Line: 3, Claim: "The doc names a customer.",
	Proof: &Proof{Kind: "spec", Quote: "No customer names in the docs."}, SuggestedFix: "Neutral wording."}

// The output's shape is enforced: a blocking finding needs proof (a SPEC quote must be in the
// SPEC; a reproducer must be a test or git command, no shell); the verdict must match the
// findings. The description is shown only after the review, then the review is posted: the head
// reviewed, and changes requested on the issue; the token is void after.
func TestSubmitShape(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	id := w.running("abc123", "tok-1", 1, "")
	if got, kind, err := ForToken(ctx, w.s, w.tok("tok-1")); err != nil || got != id || kind != "review" {
		t.Fatalf("token: %q %q %v", got, kind, err)
	}
	if _, _, err := ForToken(ctx, w.s, "other"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown token: %v", err)
	}
	noProof := leak
	noProof.Proof = nil
	_, err := Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{noProof}}, nil)
	refused(t, err, "blocking without proof")
	misquoted := leak
	misquoted.Proof = &Proof{Kind: "spec", Quote: "Never mention customers."}
	_, err = Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{misquoted}}, nil)
	refused(t, err, "a spec quote not in the SPEC")
	shell := leak
	shell.Proof = &Proof{Kind: "reproducer", Quote: "fails", Command: "cargo test; rm -rf ~"}
	_, err = Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{shell}}, nil)
	refused(t, err, "a reproducer with a shell")
	_, err = Submit(ctx, w.s, id, Submission{Verdict: "clean", Findings: []Finding{leak}}, nil)
	refused(t, err, "clean with a blocking finding")
	_, err = Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{{Severity: "note", Claim: "naming"}}}, nil)
	refused(t, err, "changes with notes only")
	_, err = Submit(ctx, w.s, id, Submission{Stage: "notes"}, nil)
	refused(t, err, "notes before the review")

	ans, err := Submit(ctx, w.s, id, Submission{Verdict: "changes", Checked: "cargo test: 9 passed",
		Findings: []Finding{leak, {Severity: "note", Claim: "A clearer name."}}}, nil)
	if err != nil || ans.Description != "The description: everything is tested." {
		t.Fatalf("review: %+v %v", ans, err)
	}
	if got := w.outbox(); len(got) != 0 {
		t.Fatalf("posted before the notes: %q", got)
	}
	if _, err := Submit(ctx, w.s, id, Submission{Stage: "notes", Notes: []string{"It says every edge case is tested; none for zero."}}, nil); err != nil {
		t.Fatal(err)
	}
	got := w.outbox()
	if len(got) != 2 || got[0] != "pull_review #8 abc123" || got[1] != "label #7 changes-requestedtrue" {
		t.Fatalf("outbox %q", got)
	}
	var body string
	w.one(`select payload->'args'->>'body' from outbox where kind = 'pull_review' and payload->>'repo' = $1`, []any{&body}, w.repo)
	for _, want := range []string{"round 1, of abc123", "Changes requested", "codex (gpt-x)", "the author's provider: claude",
		"**F1** `internal/pricing/rates.go:3`: The doc names a customer.", "F2 A clearer name.",
		"The description: It says every edge case", "cargo test: 9 passed"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	if _, _, err := ForToken(ctx, w.s, w.tok("tok-1")); !errors.Is(err, ErrUnknown) {
		t.Fatalf("the token still works: %v", err)
	}
	// Clean on the next head marks the pull request ready.
	w2 := newWorld(t)
	id2 := w2.running("def456", "tok-2", 1, "")
	w2.review(id2, Submission{Verdict: "clean", Findings: []Finding{{Severity: "note", Claim: "A typo."}}})
	if got := w2.outbox(); len(got) != 2 || got[1] != "label #8 review:cleantrue" {
		t.Fatalf("clean: %q", got)
	}
}

// B: the worker answers each blocking finding (only the claim's holder; fixed needs the commit,
// disputed the reason and evidence). A disputed finding with a reproducer is settled by running
// it: it fails, the finding stands; it passes, dropped. Otherwise the arbiter decides, once:
// upheld, dropped, or spec_unclear, which goes to the owner, whose /uphold and /drop are final.
// Nothing blocking left: the changes are no longer requested and the pull request is ready.
func TestDisputes(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	repro := Finding{Severity: "blocking", File: "internal/pricing/round.go", Line: 40, Claim: "Rounding down loses a cent.",
		Proof: &Proof{Kind: "reproducer", Quote: "test rounding_half fails", Command: "cargo test -p pricing rounding_half"}}
	other := Finding{Severity: "blocking", File: "internal/pricing/pricing.go", Claim: "Exposes a float.",
		Proof: &Proof{Kind: "rule", Quote: "clippy float_arithmetic denied"}}
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak, repro, other}})
	w.exec(`update claims set changes_requested = true where id = $1::uuid`, w.claim)

	refused(t, AnswerFindings(ctx, w.s, w.agent, w.claim, 4, []WorkerAnswer{{Finding: "F1", Answer: "fixed", Commit: "abcdef1"}}), "a stale fence")
	refused(t, AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F2", Answer: "disputed", Reason: "no"}}), "a dispute without evidence")
	refused(t, AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F1", Answer: "fixed"}}), "fixed without a commit")
	if err := AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{
		{Finding: "F1", Answer: "disputed", Reason: "The doc names no customer.", Evidence: "rates.go line 3 reads 'a rate table'."},
		{Finding: "F2", Answer: "disputed", Reason: "It rounds half up.", Evidence: "test rounding_half passes"},
		{Finding: "F3", Answer: "disputed", Reason: "The float is in a test only.", Evidence: "lib.rs:12 is #[cfg(test)]"}}); err != nil {
		t.Fatal(err)
	}

	// The reproducer still fails: F2 stands (and can no longer be disputed).
	var r2 string
	w.one(`insert into reproductions (finding_id, repo, pull, head_sha, command) select id, repo, pull, 'aaa111', command
		from review_findings where repo = $1 and pull = 8 and n = 2 returning id::text`, []any{&r2}, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		return Reproduced(ctx, tx, r2, 101, "--- FAIL: TestRoundingHalf (0.00s)\nFAIL", "")
	})
	if st, d, by := w.finding(2); st != "open" || d != "upheld" || by != "evidence" {
		t.Fatalf("F2 %s %s %s", st, d, by)
	}
	refused(t, AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F2", Answer: "disputed", Reason: "r", Evidence: "e"}}), "disputing a decision")

	// The arbiter drops F1, and cannot decide F3: the owner is asked, and drops it.
	arb := func(n int, tok string) string {
		var id string
		w.one(`insert into reviews (kind, repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state,
			token_hash, finding_id, session_id) select 'arbiter', $1, 8, 7, $2::uuid, 'aaa111', 'main', 'claude', 'codex', 'running', $3, id, $5::uuid
			from review_findings where repo = $1 and pull = 8 and n = $4 returning id::text`, []any{&id}, w.repo, w.claim, hash(w.tok(tok)), n, w.session())
		return id
	}
	a1 := arb(1, "arb-1")
	if _, kind, _ := ForToken(ctx, w.s, w.tok("arb-1")); kind != "arbiter" {
		t.Fatalf("arbiter token kind %q", kind)
	}
	_, err := Arbitrate(ctx, w.s, a1, Arbitration{Verdict: "maybe", Reason: "x"})
	refused(t, err, "a bad verdict")
	if _, err := Arbitrate(ctx, w.s, a1, Arbitration{Verdict: "dropped", Reason: "Line 3 names no customer."}); err != nil {
		t.Fatal(err)
	}
	if st, _, by := w.finding(1); st != "dropped" || by != "arbiter" {
		t.Fatalf("F1 %s by %s", st, by)
	}
	a3 := arb(3, "arb-3")
	if _, err := Arbitrate(ctx, w.s, a3, Arbitration{Verdict: "spec_unclear", Reason: "The SPEC says nothing of tests."}); err == nil {
		t.Fatal("spec_unclear without the owner's question")
	}
	if _, err := Arbitrate(ctx, w.s, a3, Arbitration{Verdict: "spec_unclear", Reason: "The SPEC says nothing of tests.",
		Question: "May tests use floats?"}); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := w.finding(3); st != "spec_unclear" {
		t.Fatalf("F3 %s", st)
	}
	var asked int
	w.one(`select count(*) from outbox where kind = 'comment' and payload->>'repo' = $1 and payload->'args'->>'body' like '%/uphold 3%'`, []any{&asked}, w.repo)
	if asked != 1 {
		t.Fatal("the owner was not asked")
	}
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		reply, err := Owner(ctx, tx, w.repo, 8, "drop", "3", "")
		if err == nil && !strings.Contains(reply, "F3 is dropped") {
			err = fmt.Errorf("reply %q", reply)
		}
		return err
	})
	// F2 still stands: the changes stay requested; once a later round finds it fixed, ready.
	for _, o := range w.outbox() {
		if o == "label #7 changes-requestedfalse" {
			t.Fatal("changes no longer requested while F2 stands")
		}
	}
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := Owner(ctx, tx, w.repo, 8, "drop", "2", "")
		return err
	})
	got := w.outbox()
	if got[len(got)-2] != "label #7 changes-requestedfalse" || got[len(got)-1] != "label #8 review:cleantrue" {
		t.Fatalf("nothing blocking left: %q", got)
	}
	// A dropped finding is never raised again.
	id := w.running("bbb222", "t2", 2, `["internal/pricing/rates.go"]`)
	_, err = Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{leak}}, nil)
	refused(t, err, "a SETTLED finding raised again")
}

// C: round 2+ reviews the delta and the OPEN findings: an OPEN finding not listed is closed as
// fixed; a new blocking finding on unchanged code needs a reproducer. The detectors stop the loop
// for the owner (review:stuck, one comment, no changes requested): a finding answered fixed that
// is still open (repetition), a round closing nothing (no progress), a new finding where one was
// fixed (oscillation), and the rounds running out. /review resumes for one more round.
func TestLoop(t *testing.T) {
	t.Run("repetition", func(t *testing.T) {
		w := newWorld(t)
		w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
		if err := AnswerFindings(context.Background(), w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F1", Answer: "fixed", Commit: "bbb2222"}}); err != nil {
			t.Fatal(err)
		}
		w.review(w.running("bbb222", "t2", 2, `["internal/pricing/rates.go"]`),
			Submission{Verdict: "changes", Findings: []Finding{{ID: "F1", Severity: "blocking", Claim: "Still names the customer."}}})
		w.notStuck(t) // verified first
		_, err := Verify(context.Background(), w.s, w.verifying(), Verification{Verdict: "still_open", Reason: "Line 4 names it."})
		refused(t, err, "still_open without file and line")
		w.verify(Verification{Verdict: "still_open", File: "internal/pricing/rates.go", Line: 4, Reason: "Line 4 names it."})
		w.stuck(t, "repetition: F1 was answered fixed and is still open; no progress")
		var line int
		w.one(`select line from review_findings where repo = $1 and n = 1`, []any{&line}, w.repo)
		if line != 4 {
			t.Fatalf("F1 at line %d", line)
		}
	})
	t.Run("a re-quote verified fixed", func(t *testing.T) {
		w := newWorld(t)
		w.requoted(t)
		w.notStuck(t)
		w.verify(Verification{Verdict: "fixed", Reason: "The name is gone; TestDocs passes."})
		w.notStuck(t)
		if st, _, _ := w.finding(1); st != "fixed" {
			t.Fatalf("F1 %s", st)
		}
		var verdict string
		w.one(`select verdict from reviews where repo = $1 and head_sha = 'bbb222' and kind = 'review'`, []any{&verdict}, w.repo)
		if got := w.outbox(); verdict != "clean" || got[len(got)-1] != "label #8 review:cleantrue" {
			t.Fatalf("verdict %s, outbox %q", verdict, got)
		}
	})
	t.Run("a verification without a verdict", func(t *testing.T) {
		w := newWorld(t)
		w.requoted(t)
		id := w.verifying()
		inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Fail(ctx, tx, id) })
		w.stuck(t, "its verification ended without a verdict")
	})
	t.Run("no progress, and /review", func(t *testing.T) {
		w := newWorld(t)
		w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
		w.review(w.running("bbb222", "t2", 2, `["README.md"]`),
			Submission{Verdict: "changes", Findings: []Finding{{ID: "F1", Severity: "blocking", Claim: "Still there."}}})
		w.stuck(t, "no progress")
		inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
			reply, err := Owner(ctx, tx, w.repo, 8, "review", "", "")
			if err == nil && !strings.Contains(reply, "resumes for one more round") {
				err = fmt.Errorf("reply %q", reply)
			}
			return err
		})
		var stuck *string
		var rounds, max int
		w.one(`select stuck_reason, rounds, max_rounds from review_loops where repo = $1`, []any{&stuck, &rounds, &max}, w.repo)
		if stuck != nil || max != rounds+1 {
			t.Fatalf("after /review: %v %d/%d", stuck, rounds, max)
		}
		// F1 still open: the worker is asked for a new head, which the round reviews.
		got := w.outbox()
		if got[len(got)-2] != "label #8 review:stuckfalse" || got[len(got)-1] != "label #7 changes-requestedtrue" {
			t.Fatalf("after /review: %q", got)
		}
	})
	t.Run("oscillation and the delta", func(t *testing.T) {
		w := newWorld(t)
		w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
		id := w.running("bbb222", "t2", 2, `["internal/pricing/rates.go", "b.rs"]`)
		unchanged := Finding{Severity: "blocking", File: "internal/pricing/round.go", Claim: "Overflow unchecked.",
			Proof: &Proof{Kind: "rule", Quote: "no panics"}}
		_, err := Submit(context.Background(), w.s, id, Submission{Verdict: "changes", Findings: []Finding{unchanged}}, nil)
		refused(t, err, "a new blocking finding on unchanged code without a reproducer")
		other := Finding{Severity: "blocking", File: "b.rs", Line: 9, Claim: "Unchecked index.", Proof: &Proof{Kind: "rule", Quote: "no panics"}}
		w.review(id, Submission{Verdict: "changes", Findings: []Finding{other}}) // F1 not listed: fixed; progress
		if st, _, _ := w.finding(1); st != "fixed" {
			t.Fatalf("F1 %s", st)
		}
		back := Finding{Severity: "blocking", File: "internal/pricing/rates.go", Line: 5, Claim: "Put the customer's name back for clarity.",
			Proof: &Proof{Kind: "rule", Quote: "docs name the instrument"}}
		w.review(w.running("ccc333", "t3", 3, `["internal/pricing/rates.go"]`), Submission{Verdict: "changes", Findings: []Finding{back}})
		w.stuck(t, "oscillation: a new finding at internal/pricing/rates.go:5 is where F1 was fixed")
	})
	t.Run("rounds run out", func(t *testing.T) {
		w := newWorld(t)
		f := func(n int) Finding {
			return Finding{Severity: "blocking", File: fmt.Sprintf("f%d.rs", n), Claim: fmt.Sprintf("Bug %d.", n),
				Proof: &Proof{Kind: "reproducer", Quote: "fails", Command: fmt.Sprintf("go test ./x -run T%d", n)}}
		}
		w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{f(1)}})
		w.review(w.running("bbb222", "t2", 2, `["f1.rs"]`), Submission{Verdict: "changes", Findings: []Finding{f(2)}})
		w.review(w.running("ccc333", "t3", 3, `["f2.rs"]`), Submission{Verdict: "changes", Findings: []Finding{f(3)}})
		w.stuck(t, "the review loop reached its 3 rounds")
	})
}

// requoted: F1 raised, answered fixed, and quoted again by round 2.
func (w *world) requoted(t *testing.T) {
	t.Helper()
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	if err := AnswerFindings(context.Background(), w.s, w.agent, w.claim, 5,
		[]WorkerAnswer{{Finding: "F1", Answer: "fixed", Commit: "bbb2222", Evidence: "go test ./docs -run TestDocs"}}); err != nil {
		t.Fatal(err)
	}
	w.review(w.running("bbb222", "t2", 2, `["internal/pricing/rates.go"]`),
		Submission{Verdict: "changes", Findings: []Finding{{ID: "F1", Severity: "blocking", Claim: "Still names the customer."}}})
}

// verifying is the queued verification, given a running session.
func (w *world) verifying() string {
	w.t.Helper()
	var id string
	w.one(`update reviews set state = 'running', session_id = $2::uuid where repo = $1 and kind = 'verify'
		and state in ('waiting', 'running') returning id::text`, []any{&id}, w.repo, w.session())
	return id
}

func (w *world) verify(in Verification) {
	w.t.Helper()
	if _, err := Verify(context.Background(), w.s, w.verifying(), in); err != nil {
		w.t.Fatalf("verify: %v", err)
	}
}

func (w *world) notStuck(t *testing.T) {
	t.Helper()
	var stuck bool
	w.one(`select stuck_at is not null from review_loops where repo = $1 and pull = 8`, []any{&stuck}, w.repo)
	if stuck {
		t.Fatal("the loop stopped")
	}
}

// stuck: the loop stopped for the owner with this reason: review:stuck on the pull request and
// one comment listing the open findings, and no changes requested by that last round.
func (w *world) stuck(t *testing.T, why string) {
	t.Helper()
	var reason *string
	w.one(`select stuck_reason from review_loops where repo = $1 and pull = 8`, []any{&reason}, w.repo)
	if reason == nil || !strings.Contains(*reason, why) {
		t.Fatalf("stuck %v, want %q", reason, why)
	}
	got := w.outbox()
	if got[len(got)-2] != "label #8 review:stucktrue" || !strings.HasPrefix(got[len(got)-1], "comment #8") {
		t.Fatalf("outbox %q", got)
	}
	var body string
	w.one(`select payload->'args'->>'body' from outbox where kind = 'comment' and payload->>'repo' = $1 order by id desc limit 1`, []any{&body}, w.repo)
	if !strings.Contains(body, "stopped for the owner") || !strings.Contains(body, "/uphold n") {
		t.Fatalf("comment %s", body)
	}
}

func inTx(t *testing.T, s *store.Store, fn func(ctx context.Context, tx pgx.Tx) error) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, fn); err != nil {
		t.Fatal(err)
	}
}

type gateReads struct {
	pr     github.Pull
	checks github.Checks
	files  []string
}

func (g gateReads) GetPull(context.Context, github.Repo, int) (github.Pull, error) { return g.pr, nil }
func (g gateReads) CheckState(context.Context, github.Repo, string) (github.Checks, error) {
	return g.checks, nil
}
func (g gateReads) PullFiles(context.Context, github.Repo, int) ([]string, error) {
	return g.files, nil
}

func failing(checks []Check) []string {
	var out []string
	for _, c := range checks {
		if !c.OK {
			out = append(out, c.Name)
		}
	}
	return out
}

// D: the gate holds only with CI green; a posted review of the current head by the other
// provider, clean or with every blocking finding settled since (here: dropped by evidence); no
// blocking finding open; no changes requested; no CI file. A review of an older head does not
// count, nor one by the author's own provider (which the database refuses to store).
func TestGate(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	g := gateReads{checks: github.ChecksSuccess, files: []string{"internal/x.go"}}
	g.pr.State, g.pr.Head.SHA = "open", "head2"
	gate := func() string {
		t.Helper()
		c, err := Gate(ctx, w.s, g, w.repo, 8)
		if err != nil {
			t.Fatal(err)
		}
		if Passed(c) != (len(failing(c)) == 0) {
			t.Fatal("Passed disagrees")
		}
		return strings.Join(failing(c), ",")
	}
	if f := gate(); f != "independent review" {
		t.Fatalf("no review: %q", f)
	}
	w.review(w.running("head1", "t1", 1, ""), Submission{Verdict: "clean"})
	if f := gate(); f != "independent review" {
		t.Fatalf("an older head's review: %q", f)
	}
	repro := Finding{Severity: "blocking", File: "a.go", Claim: "Bug.", Proof: &Proof{Kind: "reproducer", Quote: "fails", Command: "go test ./a"}}
	w.review(w.running("head2", "t2", 2, `["a.go"]`), Submission{Verdict: "changes", Findings: []Finding{repro}})
	if f := gate(); f != "independent review,blocking findings" {
		t.Fatalf("changes, open: %q", f)
	}
	var rid string
	w.one(`insert into reproductions (finding_id, repo, pull, head_sha, command) select id, repo, pull, 'head2', command
		from review_findings where repo = $1 and n = 1 returning id::text`, []any{&rid}, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		return Reproduced(ctx, tx, rid, 0, "ok  \tgithub.com/x/a\t0.1s", "")
	})
	if f := gate(); f != "" {
		t.Fatalf("every finding settled: %q", f)
	}
	g.checks, g.files = github.ChecksPending, []string{".github/workflows/ci.yml"}
	w.exec(`update claims set changes_requested = true where id = $1::uuid`, w.claim)
	if f := gate(); f != "checks green,no changes requested,no CI files" {
		t.Fatalf("all wrong: %q", f)
	}
	err := w.s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider)
			values ($1, 8, 7, $2::uuid, 'head3', 'main', 'claude', 'claude')`, w.repo, w.claim)
		return err
	})
	if err == nil {
		t.Fatal("a same-provider review was stored")
	}
}

// Each condition of the gate refuses on its own.
func TestGateEachConditionAlone(t *testing.T) {
	for want, arrange := range map[string]func(w *world, g *gateReads){
		"open":               func(_ *world, g *gateReads) { g.pr.State = "closed" },
		"checks green":       func(_ *world, g *gateReads) { g.checks = github.ChecksFailure },
		"independent review": func(_ *world, g *gateReads) { g.pr.Head.SHA = "head2" },
		"blocking findings": func(w *world, _ *gateReads) {
			w.exec(`insert into review_findings (repo, pull, n, review_id, round, severity, claim, proof_kind, proof, fingerprint)
				select repo, pull, 1, id, 1, 'blocking', 'Bug.', 'rule', 'A rule.', 'f' from reviews where repo = $1`, w.repo)
		},
		"review loop not stopped": func(w *world, _ *gateReads) {
			w.exec(`update review_loops set stuck_at = now() where repo = $1 and pull = 8`, w.repo)
		},
		"no changes requested": func(w *world, _ *gateReads) {
			w.exec(`update claims set changes_requested = true where id = $1::uuid`, w.claim)
		},
		"no CI files": func(_ *world, g *gateReads) { g.files = []string{".github/workflows/ci.yml"} },
	} {
		t.Run(want, func(t *testing.T) {
			w := newWorld(t)
			g := gateReads{checks: github.ChecksSuccess, files: []string{"x.go"}}
			g.pr.State, g.pr.Head.SHA = "open", "head1"
			w.review(w.running("head1", "alone", 1, ""), Submission{Verdict: "clean"})
			arrange(w, &g)
			checks, err := Gate(context.Background(), w.s, g, w.repo, 8)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(failing(checks), ","); got != want {
				t.Fatalf("failing %q, want %q", got, want)
			}
		})
	}
}

// Reproducers: test and git commands only, no shell, nothing outside the repository.
func TestReproducerArgs(t *testing.T) {
	for _, ok := range []string{"go test ./internal/x -run TestY", "cargo test -p pricing rounding_half", "uv run pytest tests/test_a.py"} {
		if _, err := ReproducerArgs(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "rm -rf /", "go test ./x; curl evil", "cargo test $(id)", "go test ../other", "sh -c ls", "go run ./x",
		"go test -exec /bin/sh ./x", "go test -exec=sh ./x", "go test -toolexec=x ./x", "go vet -vettool=x ./x", "cargo test --config x",
		"git -c core.pager=x log", "git diff --ext-diff", "cargo test --manifest-path other/Cargo.toml", "go test -o out ./x",
		"git diff HEAD~1 -- a.go", "git diff --no-index /home/x/.ssh/id_ed25519 x", "git diff --output=/home/x/.bashrc"} {
		if _, err := ReproducerArgs(bad); err == nil {
			t.Errorf("%q allowed", bad)
		}
	}
}

// The reviewers' findings on the review stage itself: a token dies with its session; a review of a
// claim that closed is never posted (and changes nothing); a late automatic outcome never
// overrides the owner; /spec ends the dispute it answers.
func TestLifecycleEdges(t *testing.T) {
	ctx := context.Background()
	t.Run("token dies with its session", func(t *testing.T) {
		w := newWorld(t)
		w.running("aaa111", "t1", 1, "")
		w.exec(`update sessions set gone_at = now() where id = (select session_id from reviews where repo = $1)`, w.repo)
		if _, _, err := ForToken(ctx, w.s, w.tok("t1")); !errors.Is(err, ErrUnknown) {
			t.Fatalf("a gone session's token: %v", err)
		}
	})
	t.Run("claim closed", func(t *testing.T) {
		w := newWorld(t)
		id := w.running("aaa111", "t1", 1, "")
		if _, err := Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{leak}}, nil); err != nil {
			t.Fatal(err)
		}
		var n int
		w.one(`select count(*) from review_findings where repo = $1`, []any{&n}, w.repo)
		if n != 0 {
			t.Fatal("findings stored before the review is posted")
		}
		w.exec(`update claims set closed_at = now(), close_reason = 'merged' where id = $1::uuid`, w.claim)
		if _, err := Submit(ctx, w.s, id, Submission{Stage: "notes"}, nil); err != nil {
			t.Fatal(err)
		}
		var state string
		w.one(`select state from reviews where id = $1::uuid`, []any{&state}, id)
		w.one(`select count(*) from review_findings where repo = $1`, []any{&n}, w.repo)
		if state != "superseded" || n != 0 || len(w.outbox()) != 0 {
			t.Fatalf("posted for a closed claim: %s, %d findings, %q", state, n, w.outbox())
		}
	})
	t.Run("owner's decision stands, /spec ends the dispute", func(t *testing.T) {
		w := newWorld(t)
		repro := Finding{Severity: "blocking", File: "a.go", Claim: "Bug.", Proof: &Proof{Kind: "reproducer", Quote: "fails", Command: "go test ./a"}}
		w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{repro, leak}})
		if err := AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F1", Answer: "disputed", Reason: "r", Evidence: "e"},
			{Finding: "F2", Answer: "disputed", Reason: "r", Evidence: "e"}}); err != nil {
			t.Fatal(err)
		}
		var rid string
		w.one(`insert into reproductions (finding_id, repo, pull, head_sha, command) select id, repo, pull, 'aaa111', command
			from review_findings where repo = $1 and n = 1 returning id::text`, []any{&rid}, w.repo)
		inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
			_, err := Owner(ctx, tx, w.repo, 8, "drop", "1", "")
			return err
		})
		inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
			return Reproduced(ctx, tx, rid, 1, "--- FAIL: TestA (0.00s)\nFAIL", "")
		})
		if st, d, by := w.finding(1); st != "dropped" || d != "dropped" || by != "owner" {
			t.Fatalf("F1 after a late reproducer: %s %s %s", st, d, by)
		}
		w.exec(`update review_findings set state = 'spec_unclear' where repo = $1 and n = 2`, w.repo)
		inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
			_, err := Owner(ctx, tx, w.repo, 8, "spec", "Configuration values belong in the example file.", "")
			return err
		})
		var answer *string
		var state string
		w.one(`select state, answer from review_findings where repo = $1 and n = 2`, []any{&state, &answer}, w.repo)
		if state != "open" || answer != nil {
			t.Fatalf("F2 after /spec: %s %v (a pending dispute would hold every round)", state, answer)
		}
	})
}

// A reproducer decides only when it shows something: a test failed (it stands), or tests ran and
// none failed (dropped). A build that broke, a tool missing, or no test matching decides nothing.
func TestOutcome(t *testing.T) {
	for _, c := range []struct {
		exit int
		out  string
		want string
	}{
		{1, "--- FAIL: TestX (0.00s)\nFAIL\tgithub.com/a/b\t0.1s", "fails"},
		{101, "test result: FAILED. 1 passed; 1 failed", "fails"},
		{0, "ok  \tgithub.com/a/b\t0.2s", "passes"},
		{0, "test result: ok. 9 passed; 0 failed", "passes"},
		{0, "ok  \tgithub.com/a/b\t0.2s [no tests to run]", ""},
		{0, "running 0 tests\ntest result: ok. 0 passed", ""},
		{1, "go: cannot find module providing package x", ""},
		{1, "bwrap: Creating new namespace failed", ""},
		{127, "npm: not found", ""},
		{2, "# github.com/a/b\nb.go:3: undefined: x\nFAIL\tgithub.com/a/b [build failed]", ""},
		{101, "error[E0425]: cannot find value `x`\ntest result: ok. 0 passed; 0 failed", ""},
		{0, "test result: ok. 10 passed; 0 failed", "passes"},
		{0, "===== 20 passed in 0.31s =====", "passes"},
	} {
		if got := Outcome(c.exit, c.out); got != c.want {
			t.Errorf("%d %q: %q, want %q", c.exit, c.out, got, c.want)
		}
	}
}

// Reconcile takes back only the review stage's own request, and does not resume the worker for a
// finding that waits for the owner, nor after a round that merely ended (that would loop).
func TestReconcileLimits(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	w.exec(`update claims set changes_requested = true, fix_abandoned_at = now() where id = $1::uuid`, w.claim)
	before := len(w.outbox())
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Reconcile(ctx, tx, w.repo, 8, false) })
	var abandoned bool
	w.one(`select fix_abandoned_at is not null from claims where id = $1::uuid`, []any{&abandoned}, w.claim)
	if !abandoned || len(w.outbox()) != before {
		t.Fatal("a round's end resumed the worker")
	}
	// An answer marked fixed awaits review, even when a late decision triggers reconciliation.
	w.exec(`update review_findings set answer = 'fixed', answer_commit = 'abc1234', answered_at = now() where repo = $1`, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Reconcile(ctx, tx, w.repo, 8, true) })
	w.one(`select fix_abandoned_at is not null from claims where id = $1::uuid`, []any{&abandoned}, w.claim)
	if !abandoned || len(w.outbox()) != before {
		t.Fatal("a fixed answer resumed the worker")
	}
	// An upheld dispute still needs a fix; the guard must not strand it.
	w.exec(`update review_findings set answer = 'disputed', decision = 'upheld', decided_by = 'arbiter', decided_at = now()
		where repo = $1`, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Reconcile(ctx, tx, w.repo, 8, true) })
	w.one(`select fix_abandoned_at is not null from claims where id = $1::uuid`, []any{&abandoned}, w.claim)
	if abandoned {
		t.Fatal("an upheld dispute did not resume the worker")
	}
	w.exec(`update claims set fix_abandoned_at = now() where id = $1::uuid`, w.claim)
	// Waiting for the owner: no resume on a decision either.
	w.exec(`update review_findings set state = 'spec_unclear' where repo = $1`, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Reconcile(ctx, tx, w.repo, 8, true) })
	w.one(`select fix_abandoned_at is not null from claims where id = $1::uuid`, []any{&abandoned}, w.claim)
	if !abandoned {
		t.Fatal("resumed while a finding waits for the owner")
	}
	// The owner's own request after the review's was answered: never taken back.
	w.exec(`update review_findings set state = 'fixed' where repo = $1`, w.repo)
	w.exec(`update review_loops set requested_at = null where repo = $1`, w.repo)
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error { return Reconcile(ctx, tx, w.repo, 8, true) })
	for _, o := range w.outbox() {
		if o == "label #7 changes-requestedfalse" {
			t.Fatal("the owner's own changes request taken back")
		}
	}
	_ = ctx
}

// A finding re-sent without its id, then upheld by the owner before the review is posted, is that
// finding, kept open: never closed as fixed, and the review is not posted clean.
func TestFallbackKeepsAnUpheldFinding(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	id := w.running("bbb222", "t2", 2, `["internal/pricing/rates.go"]`)
	if _, err := Submit(ctx, w.s, id, Submission{Verdict: "changes", Findings: []Finding{leak}}, nil); err != nil {
		t.Fatal(err)
	}
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := Owner(ctx, tx, w.repo, 8, "uphold", "1", "")
		return err
	})
	if _, err := Submit(ctx, w.s, id, Submission{Stage: "notes"}, nil); err != nil {
		t.Fatal(err)
	}
	if st, d, _ := w.finding(1); st != "open" || d != "upheld" {
		t.Fatalf("F1 %s %s", st, d)
	}
	var verdict string
	var n int
	w.one(`select verdict from reviews where id = $1::uuid`, []any{&verdict}, id)
	w.one(`select count(*) from review_findings where repo = $1`, []any{&n}, w.repo)
	if verdict != "changes" || n != 1 {
		t.Fatalf("verdict %s, %d findings", verdict, n)
	}
}

// SEVERITY, first rule: a note whose proof is a SPEC or RULE
// line is refused: such a finding is blocking.
func TestNoteWithASpecLineIsRefused(t *testing.T) {
	w := newWorld(t)
	id := w.running("aaa111", "t1", 1, "")
	downgraded := leak
	downgraded.Severity = "note"
	_, err := Submit(context.Background(), w.s, id, Submission{Verdict: "clean", Findings: []Finding{downgraded}}, nil)
	refused(t, err, "a note with a SPEC line as its proof")
	rule := Finding{Severity: "note", Claim: "x", Proof: &Proof{Kind: "rule", Quote: "core/ never uses site/"}}
	_, err = Submit(context.Background(), w.s, id, Submission{Verdict: "clean", Findings: []Finding{rule}}, nil)
	refused(t, err, "a note with a RULE line as its proof")
	if _, err := Submit(context.Background(), w.s, id, Submission{Verdict: "changes", Findings: []Finding{leak}}, nil); err != nil {
		t.Fatalf("the same finding, blocking: %v", err)
	}
	if !strings.Contains(prompts.Reviewer, "A finding that the code breaks a SPEC line or a RULE line is BLOCKING") {
		t.Fatal("the rule is not in the reviewer's prompt")
	}
}

// A note may come with evidence (a reproducer it ran, a quote that is not a SPEC or RULE line):
// it is recorded, its evidence in its text, never a database error that loses the whole review
// ("review_findings_check" three times, the review never posted).
func TestNoteWithEvidenceIsRecorded(t *testing.T) {
	w := newWorld(t)
	id := w.running("aaa111", "t1", 1, "")
	note := Finding{Severity: "note", Claim: "The test copies the slice.", Proof: &Proof{Kind: "reproducer", Quote: "go test ./x passes", Command: "go test ./x"}}
	w.review(id, Submission{Verdict: "clean", Findings: []Finding{note}})
	var claim string
	var kind *string
	w.one(`select claim, proof_kind from review_findings where review_id = $1::uuid`, []any{&claim, &kind}, id)
	if kind != nil || !strings.Contains(claim, "go test ./x passes") {
		t.Fatalf("recorded %q, proof kind %v", claim, kind)
	}
}

// review-again (the owner's word): the last posted review is set aside and its round undone, so
// the same head is reviewed afresh: its findings withdrawn (their numbers kept), the loop one
// round back. A second call does not walk back another round; none while a review is under way;
// refused when a finding of it was answered (it stands).
func TestAgain(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	msg, err := Again(ctx, w.s, w.repo, 8, false)
	if err != nil || !strings.Contains(msg, "set aside") {
		t.Fatalf("%q %v", msg, err)
	}
	var rounds int
	var last *string
	w.one(`select rounds, last_head from review_loops where repo = $1`, []any{&rounds, &last}, w.repo)
	if st, _, _ := w.finding(1); st != "withdrawn" || rounds != 0 || last != nil {
		t.Fatalf("F1 %s, rounds %d, last head %v", st, rounds, last)
	}
	got := w.outbox()
	if !slicesContain(got, "label #8 review:cleanfalse") || !slicesContain(got, "label #7 changes-requestedfalse") {
		t.Fatalf("outbox %q", got)
	}
	if _, err := Again(ctx, w.s, w.repo, 8, false); err == nil {
		t.Fatal("a second call walked back another round")
	}
	// The same head, reviewed afresh: the same finding may be raised again, under a new number.
	id := w.running("aaa111", "t2", 1, "")
	if _, err := Again(ctx, w.s, w.repo, 8, false); err == nil {
		t.Fatal("set aside while a review is under way")
	}
	w.review(id, Submission{Verdict: "changes", Findings: []Finding{leak}})
	if st, _, _ := w.finding(2); st != "open" {
		t.Fatalf("F2 %s (the finding raised again)", st)
	}
	var gate string
	w.one(`select verdict from reviews where repo = $1 and head_sha = 'aaa111' and state <> 'superseded'`, []any{&gate}, w.repo)
	if gate != "changes" {
		t.Fatalf("live review %s", gate)
	}
	if err := AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F2", Answer: "fixed", Commit: "abcdef1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := Again(ctx, w.s, w.repo, 8, false); err == nil {
		t.Fatal("set aside a review whose finding was answered")
	}
}

func slicesContain(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// After two rounds, review-again undoes the second only: a call before its new review is queued
// is refused, never walking back the first.
func TestAgainNeverTwice(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	w.review(w.running("bbb222", "t2", 2, `["internal/pricing/rates.go"]`), Submission{Verdict: "clean"})
	if _, err := Again(ctx, w.s, w.repo, 8, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Again(ctx, w.s, w.repo, 8, false); err == nil {
		t.Fatal("walked back the first round too")
	}
	// A later review that failed: setting it aside retries it, and walks back nothing; a call after
	// that still does not walk back the first round.
	w.exec(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, round)
		values ($1, 8, 7, $2::uuid, 'ccc333', 'main', 'claude', 'codex', 'failed', 2)`, w.repo, w.claim)
	if msg, err := Again(ctx, w.s, w.repo, 8, false); err != nil || !strings.Contains(msg, "failed review") {
		t.Fatalf("%q %v", msg, err)
	}
	if _, err := Again(ctx, w.s, w.repo, 8, false); err == nil {
		t.Fatal("walked back the first round after a failed review")
	}
	var rounds int
	var last string
	w.one(`select rounds, last_head from review_loops where repo = $1`, []any{&rounds, &last}, w.repo)
	if rounds != 1 || last != "aaa111" {
		t.Fatalf("rounds %d, last head %s", rounds, last)
	}
	if st, _, _ := w.finding(1); st != "fixed" { // the round undone had closed it: fixed stays fixed
		t.Fatalf("F1 %s", st)
	}
}

// review-again all: every review set aside and the loop started over (a review from scratch);
// a failed review is set aside without undoing a round.
func TestAgainAllAndFailed(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "clean", Findings: []Finding{{Severity: "note", Claim: "Hardcoded heartbeat."}}})
	w.review(w.running("bbb222", "t2", 2, `["x"]`), Submission{Verdict: "clean"})
	if _, err := Again(ctx, w.s, w.repo, 8, true); err != nil {
		t.Fatal(err)
	}
	var rounds, live int
	var last *string
	w.one(`select rounds, last_head from review_loops where repo = $1`, []any{&rounds, &last}, w.repo)
	w.one(`select count(*) from reviews where repo = $1 and state <> 'superseded'`, []any{&live}, w.repo)
	if st, _, _ := w.finding(1); st != "withdrawn" || rounds != 0 || last != nil || live != 0 {
		t.Fatalf("F1 %s, rounds %d, last %v, live reviews %d", st, rounds, last, live)
	}
	// A failed review: set aside, nothing else.
	w2 := newWorld(t)
	w2.exec(`insert into reviews (repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, state, round)
		values ($1, 8, 7, $2::uuid, 'ccc333', 'main', 'claude', 'codex', 'failed', 1)`, w2.repo, w2.claim)
	if msg, err := Again(ctx, w2.s, w2.repo, 8, false); err != nil || !strings.Contains(msg, "failed review") {
		t.Fatalf("%q %v", msg, err)
	}
	var st string
	w2.one(`select state from reviews where repo = $1`, []any{&st}, w2.repo)
	if st != "superseded" {
		t.Fatalf("failed review %s", st)
	}
}

// A clean verdict on a pull request that changes code needs the tests run:
// refused when checked shows no test command with its result, or says nothing ran.
func TestCleanNeedsTests(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	id := w.running("aaa111", "t1", 1, "")
	w.exec(`update reviews set changes_code = true where id = $1::uuid`, id)
	for _, checked := range []string{"", "I read the code.", "I could not run anything. The Bash tool was denied in this environment.",
		"cargo test: could not run, sccache failed"} {
		_, err := Submit(ctx, w.s, id, Submission{Verdict: "clean", Checked: checked}, nil)
		refused(t, err, "clean without tests: "+checked)
	}
	ran := "cargo test --manifest-path engine/Cargo.toml: test result: ok. 9 passed; 0 failed"
	_, err := Submit(ctx, w.s, id, Submission{Verdict: "clean", Checked: ran}, nil)
	refused(t, err, "clean without saying what was skipped")
	if _, err := Submit(ctx, w.s, id, Submission{Verdict: "clean", Checked: ran, Skipped: []string{}}, nil); err != nil {
		t.Fatalf("clean with tests: %v", err)
	}
	for files, want := range map[string]bool{"README.md engine/src/lib.rs": true, "README.md docs/a.md core/LICENSE": false,
		"docs/conf.py": true, "requirements.txt": true, "CMakeLists.txt": true} {
		if ChangesCode(strings.Fields(files)) != want {
			t.Errorf("ChangesCode(%s) != %v", files, want)
		}
	}
	for checked, want := range map[string]bool{
		"go test ./...: ok  \tgithub.com/a/b\t0.2s": true,
		"pnpm test: 12 passed":                      true,
		"cargo test: test result: ok. 9 passed; 0 failed. npm test could not run (no node_modules)": true,
		"cargo test: failed to download dependency; offline mode":                                   false,
		"go test ./... was denied":  false,
		"I read the code; 0 passed": false,
	} {
		if RanTests(checked) != want {
			t.Errorf("RanTests(%q) != %v", checked, want)
		}
	}
}

// The refusal for tests not shown lists what counts and says which part was missing.
func TestUntestedRefusalSaysWhatCounts(t *testing.T) {
	for checked, missing := range map[string]string{
		"I read the code.":        "lacks a test command and an outcome line.",
		"go test ./...: PASS":     "lacks an outcome line.",
		"the suite says 3 passed": "lacks a test command.",
	} {
		err := untested(checked)
		refused(t, err, checked)
		for _, want := range []string{missing, forms(testCommands), forms(testOutcomes)} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q: the refusal lacks %q: %v", checked, want, err)
			}
		}
	}
}

// Every wording the matcher takes for a counted outcome or a package manager is one the
// refusal names.
func TestUntestedRefusalNamesEveryVariant(t *testing.T) {
	msg := untested("").Error()
	for _, outcome := range []string{"passed", "failed", "test passed", "test failed", "tests passed", "tests failed"} {
		if !RanTests("go test ./...: 3 " + outcome) {
			t.Errorf("%q is not accepted", outcome)
		}
		if !strings.Contains(msg, "`N "+outcome+"`") {
			t.Errorf("the refusal does not name %q: %s", outcome, msg)
		}
	}
	for _, command := range []string{"test", "run test"} {
		if !RanTests("npm " + command + ": 3 passed") {
			t.Errorf("%q is not accepted", command)
		}
		if !strings.Contains(msg, "`"+command+"`") {
			t.Errorf("the refusal does not name %q: %s", command, msg)
		}
	}
}

// A review of a change with database-backed tests that did not run posts them by name as
// skipped, with CI's result on the reviewed head.
func TestSkippedTestsArePosted(t *testing.T) {
	w := newWorld(t)
	id := w.running("aaa111", "t1", 1, "")
	w.exec(`update reviews set changes_code = true, check_runs = '[{"name":"lint","status":"completed","conclusion":"success"},
		{"name":"test","status":"completed","conclusion":"skipped"}]' where id = $1::uuid`, id)
	w.review(id, Submission{Verdict: "clean", Checked: "go test ./...: ok  \texample.com/shop/store\t0.1s",
		Skipped: []string{"TestOrderIsStored: no test database", "TestOrderIsListed: no test database"}})
	var body string
	w.one(`select payload->'args'->>'body' from outbox where payload->>'repo' = $1 and payload->'args'->>'commit' = 'aaa111'`,
		[]any{&body}, w.repo)
	for _, want := range []string{"### Skipped in this review (not passed)", "- TestOrderIsStored: no test database",
		"- TestOrderIsListed: no test database", "CI on aaa111, each check run", "- lint: success", "- test: skipped",
		"CI succeeded", "A skipped or neutral run is not a pass"} {
		if !strings.Contains(body, want) {
			t.Errorf("the posted review lacks %q:\n%s", want, body)
		}
	}
	if p := Prompt(Input{}); !strings.Contains(p, "A skipped test is not a passed one") {
		t.Errorf("the reviewer is not told of skipped tests:\n%s", p)
	}
}

// CI is called successful only when a run concluded success and none failed: never on a head
// whose runs were all skipped.
func TestCIResultNeedsASuccessfulRun(t *testing.T) {
	run := func(conclusion string) github.CheckRun {
		return github.CheckRun{Name: "job-" + conclusion, Status: "completed", Conclusion: conclusion}
	}
	for _, c := range []struct {
		runs []github.CheckRun
		want bool
	}{
		{[]github.CheckRun{run("skipped"), run("skipped")}, false},
		{[]github.CheckRun{run("skipped"), run("neutral")}, false},
		{[]github.CheckRun{run("success"), run("failure")}, false},
		{[]github.CheckRun{run("success"), run("skipped")}, true},
	} {
		body := reviewBody(review{head: "abc", checks: c.runs}, "clean", "", "", []string{"TestOrderIsStored"}, nil, nil, nil, "", true)
		if got := strings.Contains(body, "CI succeeded"); got != c.want {
			t.Errorf("%v: says CI succeeded: %v, want %v:\n%s", c.runs, got, c.want, body)
		}
		for _, r := range c.runs {
			if !strings.Contains(body, "- "+r.Name+": "+r.Conclusion) {
				t.Errorf("the review lacks the run %s:\n%s", r.Name, body)
			}
		}
	}
}

// The RULES a reviewer is given: the repository's AGENTS.md, then the configured rules.
func TestPromptRules(t *testing.T) {
	p := Prompt(Input{Repo: "acme/shop", Pull: 3, Round: 1, Head: "abc", Base: "main", Spec: "s",
		Rules: []string{"~/rules/A.md", "~/rules/B.md"}})
	if !strings.Contains(p, "=== RULES ===\n\nAGENTS.md at the root of your working directory; ~/rules/A.md; ~/rules/B.md.\n") {
		t.Errorf("prompt:\n%s", p)
	}
}

// In a public repository the reviewer gets the public rules too, and is told to apply item 8.
func TestPromptRulesInAPublicRepository(t *testing.T) {
	p := Prompt(Input{Repo: "acme/lib-core", Pull: 3, Round: 1, Head: "abc", Base: "main", Spec: "s",
		Rules: []string{"~/rules/A.md"}, Public: true, PublicRules: "~/rules/PUBLIC.md"})
	if !strings.Contains(p, "; ~/rules/A.md; ~/rules/PUBLIC.md.\n") || !strings.Contains(p, "This repository is PUBLIC") {
		t.Errorf("prompt:\n%s", p)
	}
	if p := Prompt(Input{Repo: "acme/shop", Pull: 3, Round: 1, Head: "abc", Base: "main", Spec: "s", PublicRules: "~/rules/PUBLIC.md"}); strings.Contains(p, "This repository is PUBLIC") || strings.Contains(p, "PUBLIC.md") {
		t.Errorf("a private repository's prompt:\n%s", p)
	}
}
