package reviews

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// WorkerAnswer is the worker's answer to one blocking finding: fixed (with the commit) or
// disputed (with the reason and the evidence: a test, a command and its output, or the SPEC or
// RULE line that says otherwise).
type WorkerAnswer struct {
	Finding  string `json:"finding" jsonschema:"the finding's id, e.g. F3"`
	Answer   string `json:"answer" jsonschema:"fixed or disputed"`
	Commit   string `json:"commit,omitempty" jsonschema:"fixed: the commit that fixes it"`
	Reason   string `json:"reason,omitempty" jsonschema:"disputed: why the finding is wrong"`
	Evidence string `json:"evidence,omitempty" jsonschema:"disputed: the test, the command and its output, or the SPEC or RULE line; fixed: optionally the test that shows it"`
}

var commitLike = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// AnswerFindings records a worker's answers to the blocking findings on its claim's pull request. Only
// the claim's holder (its agent and current fence) may answer, only an open finding that no
// decision has settled, and each answer once per round (a later one replaces it).
func AnswerFindings(ctx context.Context, s *store.Store, agent, claimID string, fence int64, answers []WorkerAnswer) error {
	return s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var repo string
		var pull *int
		var session *string
		err := tx.QueryRow(ctx, `select repo, pull_number, session_id::text from claims where id = $1::uuid and agent = $2 and fence = $3
			and closed_at is null for update`, claimID, agent, fence).Scan(&repo, &pull, &session)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no open claim %s with that fence is yours", ErrRefused, claimID)
		}
		if err != nil {
			return err
		}
		if pull == nil {
			return fmt.Errorf("%w: the claim has no pull request", ErrRefused)
		}
		all, err := findings(ctx, tx, repo, *pull)
		if err != nil {
			return err
		}
		for _, a := range answers {
			n := findingNumber(a.Finding)
			i := -1
			for j, f := range all {
				if f.n == n {
					i = j
				}
			}
			switch {
			case i < 0 || all[i].severity != "blocking":
				return fmt.Errorf("%w: %s is not a blocking finding of this pull request", ErrRefused, a.Finding)
			case all[i].state != "open":
				return fmt.Errorf("%w: F%d is %s; nothing to answer", ErrRefused, n, all[i].state)
			case all[i].decision != "" && a.Answer == "disputed":
				return fmt.Errorf("%w: F%d was decided (%s); the decision is final, fix it", ErrRefused, n, all[i].decision)
			case a.Answer == "fixed" && !commitLike.MatchString(a.Commit):
				return fmt.Errorf("%w: F%d: fixed needs the commit that fixes it", ErrRefused, n)
			case a.Answer == "disputed" && (strings.TrimSpace(a.Reason) == "" || strings.TrimSpace(a.Evidence) == ""):
				return fmt.Errorf("%w: F%d: disputed needs a reason and evidence", ErrRefused, n)
			case a.Answer != "fixed" && a.Answer != "disputed":
				return fmt.Errorf("%w: F%d: the answer is fixed or disputed", ErrRefused, n)
			}
			if _, err := tx.Exec(ctx, `update review_findings set answer = $2, answer_commit = nullif($3, ''),
				answer_reason = nullif($4, ''), answer_evidence = nullif($5, ''), answered_at = clock_timestamp(),
				answered_session_id = $6::uuid where id = $1::uuid`,
				all[i].id, a.Answer, a.Commit, a.Reason, a.Evidence, session); err != nil {
				return err
			}
		}
		return nil
	})
}

// decide settles a finding (final for the pull request): upheld keeps it open until fixed;
// dropped closes it; spec_unclear waits for the owner. Evidence and the arbiter decide only a
// finding nobody has decided yet (a late outcome never overrides the owner); the owner decides
// any finding not fixed.
func decide(ctx context.Context, tx pgx.Tx, findingID, verdict, by, reason string) (bool, error) {
	state := map[string]string{"upheld": "open", "dropped": "dropped", "spec_unclear": "spec_unclear"}[verdict]
	decision := map[string]any{"upheld": "upheld", "dropped": "dropped", "spec_unclear": nil}[verdict]
	var repo string
	var pull int
	err := tx.QueryRow(ctx, `update review_findings set state = $2, decision = $3,
		decided_by = case when $3::text is null then null else $4 end, decision_reason = $5, decided_at = now()
		 where id = $1::uuid and state in ('open', 'spec_unclear')
		   and ($4 = 'owner' or (decision is null and (state = 'open' or $4 = 'arbiter')))
		returning repo, pull`, findingID, state, decision, by, reason).Scan(&repo, &pull)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // decided or fixed meanwhile: it stands
	}
	if err != nil {
		return false, err
	}
	return true, Reconcile(ctx, tx, repo, pull, true)
}

// UnansweredSQL is the predicate for an open finding that still needs a worker's answer.
// A fixed answer awaits review; a pending dispute awaits a decision, not another fix session.
const UnansweredSQL = `(answer is null or (answer = 'disputed' and decision = 'upheld'))`

// Reconcile moves the pull request on after a decision, or after a fix round ended without a
// push. Nothing blocking left: the worker's changes are no longer requested, also while a round
// is under way (it is left to end), and the pull request can be reviewed on its current head.
// After a decision (resume), unanswered findings left and no dispute pending, while the worker
// is not fixing: it is resumed, once per decision (its
// round's end no longer bars a new one). After a round's end (not resume) it never resumes: that
// would loop. Not while stuck (the owner decides there), nor while a finding is being verified
// (conclude follows).
func Reconcile(ctx context.Context, tx pgx.Tx, repo string, pull int, resume bool) error {
	var stuck bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from review_loops where repo = $1 and pull = $2 and stuck_at is not null)`,
		repo, pull).Scan(&stuck); err != nil {
		return err
	}
	var verifying bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from reviews where kind = 'verify' and repo = $1 and pull = $2
		and state in ('waiting', 'running'))`, repo, pull).Scan(&verifying); err != nil {
		return err
	}
	if stuck || verifying {
		return nil
	}
	var issue int
	var requested, fixing bool
	err := tx.QueryRow(ctx, `select issue, changes_requested, fix_base_sha is not null from claims
		 where repo = $1 and pull_number = $2 and closed_at is null and state = 'review' for update`, repo, pull).Scan(&issue, &requested, &fixing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var all, open, unclear, pending, owed int
	if err := tx.QueryRow(ctx, `select count(*), count(*) filter (where state = 'open'), count(*) filter (where state = 'spec_unclear'),
		       count(*) filter (where state = 'open' and answer = 'disputed' and decision is null),
		       count(*) filter (where state = 'open' and `+UnansweredSQL+`)
		  from review_findings where repo = $1 and pull = $2 and severity = 'blocking'`, repo, pull).Scan(&all, &open, &unclear, &pending, &owed); err != nil {
		return err
	}
	if all == 0 {
		return nil // no independent review on this pull request
	}
	// Only a request the review stage made is the coordinator's to take back (the owner may have
	// asked for changes of their own since).
	var ours bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from review_loops where repo = $1 and pull = $2 and requested_at is not null)`,
		repo, pull).Scan(&ours); err != nil {
		return err
	}
	switch {
	case open == 0 && unclear == 0 && ours:
		// Decisions can settle every finding without a commit. Consume the request once and
		// let the dispatcher review the current head; never start an empty fix round.
		if _, err := tx.Exec(ctx, `update review_loops set review_current = true
			 where repo = $1 and pull = $2`, repo, pull); err != nil {
			return err
		}
		// Withdrawn under a running round too: its push need not come back here, and the request
		// would then start a fix round for findings already settled.
		if err := dropSpentRequest(ctx, tx, repo, pull, true); err != nil {
			return err
		}
		if fixing {
			return nil // the round may still push: the review of the head marks it clean
		}
		if resume && requested { // a decision settled the last finding before a round took the request up
			if err := recordSkippedRound(ctx, tx, repo, pull); err != nil {
				return err
			}
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Payload: outbox.Label{Name: Label, Present: true}})
	case resume && owed > 0 && unclear == 0 && pending == 0 && !fixing: // nothing waits for the owner
		return requestChanges(ctx, tx, repo, issue, pull, requested, "")
	}
	return nil
}

// SkipSettled is asked as a fix round is about to start: when the request is the review stage's
// own and no blocking finding of the pull request is open (or waits for the owner), there is
// nothing to fix. It takes the request back, so that the head can be reviewed as it is, records
// why on the claim and reports true. A request the owner made is left alone. The caller holds the
// claim's lock.
func SkipSettled(ctx context.Context, tx pgx.Tx, repo string, pull int) (bool, error) {
	var settled bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from review_loops where repo = $1 and pull = $2 and requested_at is not null)
		and exists (select 1 from review_findings where repo = $1 and pull = $2 and severity = 'blocking')
		and not exists (select 1 from review_findings where repo = $1 and pull = $2 and severity = 'blocking'
		      and state in ('open', 'spec_unclear'))`, repo, pull).Scan(&settled); err != nil || !settled {
		return false, err
	}
	if _, err := tx.Exec(ctx, `update review_loops set review_current = true where repo = $1 and pull = $2`, repo, pull); err != nil {
		return false, err
	}
	if err := dropSpentRequest(ctx, tx, repo, pull, false); err != nil {
		return false, err
	}
	return true, recordSkippedRound(ctx, tx, repo, pull)
}

// recordSkippedRound notes on the claim that a round for findings was not needed after all.
func recordSkippedRound(ctx context.Context, tx pgx.Tx, repo string, pull int) error {
	_, err := tx.Exec(ctx, `update claims set fix_skipped = 'findings'
		 where repo = $1 and pull_number = $2 and closed_at is null and state = 'review'`, repo, pull)
	return err
}

// dropSpentRequest takes back a changes request that no fix round will answer: the review
// stage's own, or one whose round was abandoned. A request of the owner's not yet worked on
// stays, and so does any while a round is under way, unless underWay.
func dropSpentRequest(ctx context.Context, tx pgx.Tx, repo string, pull int, underWay bool) error {
	var issue int
	err := tx.QueryRow(ctx, `update claims c set changes_requested = false, fix_waiting = null, fix_owed = false
		  from review_loops l
		 where c.repo = $1 and c.pull_number = $2 and c.closed_at is null and c.state = 'review' and (c.fix_base_sha is null or $3)
		   and l.repo = c.repo and l.pull = c.pull_number
		   and (l.requested_at is not null or (c.changes_requested and c.fix_abandoned_at is not null))
		returning c.issue`, repo, pull, underWay).Scan(&issue)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return withdrawRequest(ctx, tx, repo, issue, pull)
}

// AnsweredSQL is the predicate, over a claim in review c and its review_loops row l, for a
// request of the review stage that owes the worker no change: no fix round is under way (nor a
// hand-off waiting), the loop is not stopped or verifying, and each open blocking finding is
// answered fixed and not upheld since. Those wait for the review of a newer head, not for the
// worker.
const AnsweredSQL = `c.closed_at is null and c.state = 'review' and c.changes_requested and c.fix_base_sha is null
	and not c.handoff_waiting and l.requested_at is not null and l.stuck_at is null
	and exists (select 1 from review_findings f where f.repo = c.repo and f.pull = c.pull_number
	      and f.severity = 'blocking' and f.state = 'open')
	and not exists (select 1 from review_findings f where f.repo = c.repo and f.pull = c.pull_number
	      and f.severity = 'blocking' and (f.state = 'spec_unclear' or (f.state = 'open'
	           and (f.answer is distinct from 'fixed' or coalesce(f.decision = 'upheld' and f.answered_at < f.decided_at, false)))))
	and not exists (select 1 from reviews v where v.kind = 'verify' and v.repo = c.repo and v.pull = c.pull_number
	      and v.state in ('waiting', 'running'))`

// unpushedSQL is true for a claim whose fix round ended without a new head, that is owed no
// further round and waits for no maintainer's push.
const unpushedSQL = `(c.fix_base_sha is null and c.fix_abandoned_at is not null and not c.fix_owed
	and not c.handoff_waiting and c.fix_waiting is not distinct from 'unpushed')`

// HeldForFixSQL is the predicate, over a claim in review c, for requested changes that keep a
// review back. The owner's own, once its round ended unpushed, do not hold back the review of a
// head newer than the last reviewed one. (The review stage's request is taken back first, see
// UnpushedSQL.)
const HeldForFixSQL = `(c.changes_requested and not (` + unpushedSQL + ` and exists (select 1 from review_loops u
	where u.repo = c.repo and u.pull = c.pull_number and u.last_head is not null and u.requested_at is null)))`

// UnpushedSQL is AnsweredSQL's other case, over a claim c and its review_loops row l: the review
// stage's own request whose fix round ended without a new head. A newer head takes it back too.
const UnpushedSQL = `c.closed_at is null and c.state = 'review' and c.changes_requested
	and l.requested_at is not null and l.stuck_at is null and ` + unpushedSQL

// ReleaseAnswered takes back such a request once head, the branch's, is not the last reviewed
// one: the answers' fixes (or what was pushed after an unpushed round) are there to review, and
// the request would only hold that review back. An unchanged head holds no fix, so the request
// stays.
func ReleaseAnswered(ctx context.Context, tx pgx.Tx, repo string, pull int, head string) error {
	// The claim's lock: an answer or a decision meanwhile is seen.
	if _, err := tx.Exec(ctx, `select 1 from claims where repo = $1 and pull_number = $2 and closed_at is null for update`,
		repo, pull); err != nil {
		return err
	}
	var release bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from claims c
		  join review_loops l on l.repo = c.repo and l.pull = c.pull_number
		 where c.repo = $1 and c.pull_number = $2 and l.last_head is distinct from $3
		   and ((`+AnsweredSQL+`) or (`+UnpushedSQL+`)))`,
		repo, pull, head).Scan(&release); err != nil || !release {
		return err
	}
	return dropSpentRequest(ctx, tx, repo, pull, false)
}

// FixRoundAbandoned drops the request of a fix round that ended without success while the
// owner's /review waits for it: the round it asked for reviews the head as it is.
func FixRoundAbandoned(ctx context.Context, tx pgx.Tx, repo string, pull int) error {
	var issue int
	err := tx.QueryRow(ctx, `update claims c set changes_requested = false, fix_waiting = null, fix_owed = false
		  from review_loops l
		 where c.repo = $1 and c.pull_number = $2 and c.closed_at is null and c.state = 'review'
		   and l.repo = c.repo and l.pull = c.pull_number and l.review_current and l.stuck_at is null
		   and l.requested_at is not null -- not one withdrawn already, nor the owner's own since
		returning c.issue`, repo, pull).Scan(&issue)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return withdrawRequest(ctx, tx, repo, issue, pull)
}

func withdrawRequest(ctx context.Context, tx pgx.Tx, repo string, issue, pull int) error {
	if _, err := tx.Exec(ctx, `update review_loops set requested_at = null, requested_seen = false, requested_by = null
		 where repo = $1 and pull = $2`, repo, pull); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "changes-requested", Present: false}})
}

// requestChanges asks the worker for a fix as the review stage: the label (unless it is on), the
// fix rounds' bar lifted, and the request marked as the coordinator's.
func requestChanges(ctx context.Context, tx pgx.Tx, repo string, issue, pull int, labelled bool, by string) error {
	if err := resumeWorker(ctx, tx, repo, pull); err != nil {
		return err
	}
	if labelled {
		// The label is on already (the owner's, or ours): the request stays whoever's it was.
		return nil
	}
	// by: the review that asked (none for a decision's resumption): only its undoing takes it back.
	if _, err := tx.Exec(ctx, `insert into review_loops (repo, pull, requested_at, requested_seen, requested_by)
		values ($1, $2, now(), false, nullif($3, '')::uuid)
		on conflict (repo, pull) do update set requested_at = now(), requested_seen = false, requested_by = nullif($3, '')::uuid`,
		repo, pull, by); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "changes-requested", Present: true}})
}

// Reproduced records a reproducer's run on a disputed finding: it failed (the finding stands) or
// passed (it is dropped). A run that could not happen (the worktree, the tool) decides nothing:
// the arbiter takes the finding instead.
func Reproduced(ctx context.Context, tx pgx.Tx, reproID string, exit int, output, runErr string) error {
	var finding string
	err := tx.QueryRow(ctx, `update reproductions set state = 'done', exit_code = case when $4 then null else $2::int end,
		output = left($3, 4000), done_at = now() where id = $1::uuid and state <> 'done' returning finding_id::text`,
		reproID, exit, output+runErr, runErr != "").Scan(&finding)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // reported twice
	}
	if err != nil {
		return err
	}
	if runErr != "" {
		return nil // the dispatcher sends it to the arbiter
	}
	switch Outcome(exit, output) {
	case "fails":
		_, err = decide(ctx, tx, finding, "upheld", "evidence", fmt.Sprintf("the reproducer still fails on the pull request's head (exit %d)", exit))
	case "passes":
		_, err = decide(ctx, tx, finding, "dropped", "evidence", "the reproducer passes on the pull request's head")
	default: // it ran no test, or failed before any test ran: it shows nothing; the arbiter decides
		_, err = tx.Exec(ctx, `update reproductions set exit_code = null where id = $1::uuid`, reproID)
	}
	return err
}

var (
	testFailed = regexp.MustCompile(`(?m)^--- FAIL|test result: FAILED|^FAILED |(?:^|[^0-9])[1-9]\d* failed|panicked at|AssertionError`)
	testsRan   = regexp.MustCompile(`(?m)^ok\s|^--- PASS|test result: ok\. [1-9]|(?:^|[^0-9])[1-9]\d* passed`)
	noTests    = regexp.MustCompile(`no tests to run|no test files|running 0 tests|collected 0 items|(?:^|[^0-9])0 passed`)
	// The test never ran: a build or setup that broke shows nothing about the finding.
	notBuilt = regexp.MustCompile(`\[build failed\]|\[setup failed\]|could not compile|error\[E\d+\]|^# |cannot find package|no required module`)
)

// Outcome reads a reproducer's run: "fails" only when a test failed, "passes" only when tests ran
// and none failed; anything else (a build that broke, a tool missing, no test matching) is ""
// and decides nothing.
func Outcome(exit int, output string) string {
	switch {
	case exit != 0 && testFailed.MatchString(output) && !notBuilt.MatchString(output):
		return "fails"
	case exit == 0 && testsRan.MatchString(output) && !noTests.MatchString(output):
		return "passes"
	}
	return ""
}

// Arbitration is the arbiter's one call.
type Arbitration struct {
	Verdict  string `json:"verdict" jsonschema:"upheld, dropped or spec_unclear"`
	Reason   string `json:"reason" jsonschema:"why, quoting the SPEC or RULE line and the code"`
	Question string `json:"question,omitempty" jsonschema:"spec_unclear: the question the owner must answer"`
}

// Arbitrate takes the arbiter's decision on its finding: final for the pull request.
func Arbitrate(ctx context.Context, s *store.Store, arbiterID string, in Arbitration) (Answer, error) {
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var finding, state string
		if err := tx.QueryRow(ctx, `select finding_id::text, state from reviews where id = $1::uuid and kind = 'arbiter' for update`,
			arbiterID).Scan(&finding, &state); err != nil {
			return err
		}
		if state != "running" {
			return fmt.Errorf("%w: this arbitration is %s; stop", ErrRefused, state)
		}
		switch {
		case in.Verdict != "upheld" && in.Verdict != "dropped" && in.Verdict != "spec_unclear":
			return fmt.Errorf("%w: verdict must be upheld, dropped or spec_unclear", ErrRefused)
		case strings.TrimSpace(in.Reason) == "":
			return fmt.Errorf("%w: give the reason, quoting the SPEC or RULE line", ErrRefused)
		case in.Verdict == "spec_unclear" && strings.TrimSpace(in.Question) == "":
			return fmt.Errorf("%w: spec_unclear needs the question the owner must answer", ErrRefused)
		}
		reason := in.Reason
		if in.Question != "" {
			reason += "\n\nThe question for the owner: " + in.Question
		}
		if _, err := tx.Exec(ctx, `update reviews set state = 'posted', verdict = $2, reason = $3, answered_at = now(),
			posted_at = now(), token_hash = null where id = $1::uuid`, arbiterID, in.Verdict, reason); err != nil {
			return err
		}
		changed, err := decide(ctx, tx, finding, in.Verdict, "arbiter", reason)
		if err != nil || !changed || in.Verdict != "spec_unclear" {
			return err // decided by the owner meanwhile: it stands, and nobody is asked
		}
		// The owner decides: one comment on the pull request with the question and the commands.
		var repo string
		var pull, n int
		if err := tx.QueryRow(ctx, `select repo, pull, n from review_findings where id = $1::uuid`, finding).Scan(&repo, &pull, &n); err != nil {
			return err
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Key: "arbiter:" + arbiterID,
			Payload: outbox.Comment{Body: fmt.Sprintf("The arbiter could not decide finding **F%d** from the SPEC: %s\n\n"+
				"The owner decides: `/uphold %d`, `/drop %d`, or `/spec <text>` to amend the issue.", n, reason, n, n)}})
	})
	return Answer{Message: "Recorded; the coordinator applies it. Stop now: this session is ended."}, err
}

// ToOwner: a finding disputed again after its one arbitration goes to the owner.
func ToOwner(ctx context.Context, tx pgx.Tx, findingID string) error {
	var repo string
	var pull, n int
	var answered string
	err := tx.QueryRow(ctx, `update review_findings set state = 'spec_unclear', decision_reason = 'disputed again after its arbitration'
		 where id = $1::uuid and state = 'open' and decision is null
		returning repo, pull, n, coalesce(to_char(answered_at, 'YYYYMMDDHH24MISSUS'), '')`, findingID).Scan(&repo, &pull, &n, &answered)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// One comment per dispute (keyed by its answer), so a second one after another /spec is told too.
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Key: "to-owner:" + findingID + ":" + answered,
		Payload: outbox.Comment{Body: fmt.Sprintf("Finding **F%d** is disputed again after its one arbitration. The owner decides: "+
			"`/uphold %d`, `/drop %d`, or `/spec <text>` to amend the issue.", n, n, n)}})
}

// ArbiterFailed: the arbiter's sessions ended without a decision, so the owner decides the
// finding (as for spec_unclear), told in one comment on the pull request.
func ArbiterFailed(ctx context.Context, tx pgx.Tx, findingID string) error {
	if changed, err := decide(ctx, tx, findingID, "spec_unclear", "arbiter", "the arbiter's sessions ended without a decision"); err != nil || !changed {
		return err
	}
	var repo string
	var pull, n int
	if err := tx.QueryRow(ctx, `select repo, pull, n from review_findings where id = $1::uuid`, findingID).Scan(&repo, &pull, &n); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Key: "arbiter-failed:" + findingID,
		Payload: outbox.Comment{Body: fmt.Sprintf("The arbiter of finding **F%d** could not decide it. The owner decides: "+
			"`/uphold %d`, `/drop %d`, or `/spec <text>` to amend the issue.", n, n, n)}})
}

// Owner applies the owner's command on a finding of the pull request: /uphold n, /drop n (final),
// /spec <text> (the issue is amended by the owner's comment itself: findings waiting for the
// owner go back to the next round, which reads it), /review (a stuck loop resumes for one more
// round). It returns the reply.
func Owner(ctx context.Context, tx pgx.Tx, repo string, pull int, command, arg, source string) (string, error) {
	switch command {
	case "uphold", "drop":
		n := findingNumber(arg)
		var id, severity, state, earlier string
		err := tx.QueryRow(ctx, `select id::text, severity, state, coalesce(decision || ' by ' || decided_by, '')
			  from review_findings where repo = $1 and pull = $2 and n = $3 for update`,
			repo, pull, n).Scan(&id, &severity, &state, &earlier)
		if errors.Is(err, pgx.ErrNoRows) || severity != "blocking" {
			return fmt.Sprintf("`/%s %s`: no blocking finding F%d on pull request #%d.", command, arg, n, pull), nil
		}
		if err != nil {
			return "", err
		}
		if state == "fixed" || state == "dropped" {
			return fmt.Sprintf("`/%s %s`: F%d is already %s.", command, arg, n, state), nil
		}
		verdict := map[string]string{"uphold": "upheld", "drop": "dropped"}[command]
		if _, err := decide(ctx, tx, id, verdict, "owner", "the owner's /"+command); err != nil {
			return "", err
		}
		over := ""
		if earlier != "" {
			over = " (over the earlier decision: " + earlier + ")"
		}
		return fmt.Sprintf("`/%s %d`: F%d is %s%s; the decision is final for this pull request.", command, n, n, verdict, over), nil
	case "spec":
		if strings.TrimSpace(arg) == "" {
			return "`/spec`: give the amendment after it, on the same line.", nil
		}
		// Every later SPEC of this pull request carries it, wherever the owner wrote it.
		if _, err := tx.Exec(ctx, `insert into review_loops (repo, pull, amendments) values ($1, $2, array[$3])
			on conflict (repo, pull) do update set amendments = review_loops.amendments || excluded.amendments`,
			repo, pull, strings.TrimSpace(arg)); err != nil {
			return "", err
		}
		if source != "" {
			if _, err := tx.Exec(ctx, `insert into review_amendment_sources (repo, pull, n, url)
				select repo, pull, cardinality(amendments), $3 from review_loops where repo = $1 and pull = $2`,
				repo, pull, source); err != nil {
				return "", err
			}
		}
		if ForReviewerOnly(arg) {
			// The worker never reads it, so nothing goes back to the worker.
			return "`/spec reviewer:`: noted for the reviewer; every later review of this pull request reads it, the worker is not given it.", nil
		}
		// The findings waiting for it are open again, their dispute ended: the worker fixes them
		// (or disputes them anew, against the amended SPEC), and its new head is reviewed.
		tag, err := tx.Exec(ctx, `update review_findings set state = 'open', answer = null, answer_reason = null,
			answer_evidence = null where repo = $1 and pull = $2 and state = 'spec_unclear'`, repo, pull)
		if err != nil {
			return "", err
		}
		if err := Reconcile(ctx, tx, repo, pull, true); err != nil {
			return "", err
		}
		return fmt.Sprintf("`/spec`: the SPEC of this pull request is amended; every later review reads it. %d finding(s) waiting for it are open again.", tag.RowsAffected()), nil
	case "review":
		// A loop stopped before its round was posted: the head is reviewed again, no round added.
		again, err := tx.Exec(ctx, `update reviews set state = 'superseded', failed_reason = 'set aside'
			 where kind = 'review' and repo = $1 and pull = $2 and state = 'failed' and failed_reason = $3
			   and exists (select 1 from review_loops where repo = $1 and pull = $2 and stuck_at is not null)`, repo, pull, UnprovenTests)
		if err != nil {
			return "", err
		}
		// A loop at its round limit with findings open and no review under way is as stopped,
		// whether or not it says so: no round would follow by itself.
		tag, err := tx.Exec(ctx, `update review_loops set stuck_at = null, stuck_reason = null,
			   max_rounds = case when $3 then max_rounds else rounds + 1 end
			 where repo = $1 and pull = $2 and (stuck_at is not null or (rounds >= max_rounds
			   and exists (select 1 from review_findings f where f.repo = $1 and f.pull = $2
			         and f.severity = 'blocking' and f.state in ('open', 'spec_unclear'))
			   and not exists (select 1 from reviews v where v.repo = $1 and v.pull = $2 and v.kind in ('review', 'verify')
			         and v.state in ('waiting', 'running'))))`, repo, pull, again.RowsAffected() > 0)
		if err != nil {
			return "", err
		}
		var waiting bool
		if tag.RowsAffected() == 0 {
			// A queued round may still name an older head. Refresh it without spending or
			// granting another round, and clear a spent fix request that would bar the check.
			if err := tx.QueryRow(ctx, `select exists (select 1 from reviews where repo = $1 and pull = $2
				and kind = 'review' and state = 'waiting')`, repo, pull).Scan(&waiting); err != nil {
				return "", err
			}
		}
		if tag.RowsAffected() == 0 {
			asked, err := askAtLimit(ctx, tx, repo, pull)
			if err != nil {
				return "", err
			}
			if asked {
				return fmt.Sprintf("`/review`: the review loop of #%d is at its round limit. What it queues depends on the head: "+
					"another comment says which, once the dispatcher has read it and nothing else holds the review back "+
					"(a fix round, requested changes).", pull), nil
			}
		}
		if tag.RowsAffected() == 0 && !waiting {
			var head string
			if err := tx.QueryRow(ctx, `select coalesce((select last_head from review_loops where repo = $1 and pull = $2), '')`, repo, pull).Scan(&head); err != nil {
				return "", err
			}
			clean, err := CleanHead(ctx, tx, repo, pull, head, "")
			if err != nil {
				return "", err
			}
			if clean {
				return fmt.Sprintf("`/review`: the dispatcher checks #%d for a new merge-of-base head and queues a merge-only review once CI passes, without spending a round.", pull), nil
			}
			return fmt.Sprintf("`/review`: the review loop of #%d is not stopped; nothing to do.", pull), nil
		}
		if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: pull, Payload: outbox.Label{Name: StuckLabel, Present: false}}); err != nil {
			return "", err
		}
		// Nothing may ever be pushed, so the round reviews the head as it is, or a newer one. A fix
		// is owed first for a finding the worker has not answered, or upheld since it answered: the
		// round then waits for that fix round to end, whatever it pushed.
		var open, owed, issue int
		if err := tx.QueryRow(ctx, `select count(*), count(*) filter (where answer is null
			  or (decision = 'upheld' and answered_at < decided_at))
			  from review_findings where repo = $1 and pull = $2 and severity = 'blocking' and state = 'open'`,
			repo, pull).Scan(&open, &owed); err != nil {
			return "", err
		}
		if err := tx.QueryRow(ctx, `select coalesce((select issue from claims where repo = $1 and pull_number = $2 and closed_at is null
			and state = 'review' limit 1), 0)`, repo, pull).Scan(&issue); err != nil {
			return "", err
		}
		// A waiting round already authorizes its head. Do not leave a second authorization
		// behind if it is still current when the dispatcher checks it.
		if !waiting || owed > 0 {
			if _, err := tx.Exec(ctx, `update review_loops set review_current = true where repo = $1 and pull = $2`, repo, pull); err != nil {
				return "", err
			}
		}
		if owed > 0 && issue > 0 {
			if err := requestChanges(ctx, tx, repo, issue, pull, false, ""); err != nil {
				return "", err
			}
			return fmt.Sprintf("`/review`: the review loop of #%d resumes for one more round: the worker fixes the %d open finding(s), and the head is reviewed when that fix round ends, pushed or not.", pull, open), nil
		}
		if open == 0 {
			if err := Reconcile(ctx, tx, repo, pull, true); err != nil {
				return "", err
			}
		}
		// No fix is owed: a request left by an earlier fix round would hold the round back.
		if err := dropSpentRequest(ctx, tx, repo, pull, false); err != nil {
			return "", err
		}
		if waiting {
			return fmt.Sprintf("`/review`: the dispatcher refreshes the waiting round of #%d on its current head once its checks are green.", pull), nil
		}
		return fmt.Sprintf("`/review`: the review loop of #%d resumes for one more round, on its current head (or a newer one, if pushed) once its checks are green.", pull), nil
	}
	return "", fmt.Errorf("reviews: unknown owner command %q", command)
}

// askAtLimit takes the owner's /review of a loop that used all its rounds on a clean review
// without stopping. What it queues depends on the head: only a merge of the base into the last
// reviewed head gets a merge-only review, anything more one full round. That takes reading
// GitHub, so the request is left for the dispatcher, which says in a comment what it queued.
// It reports false for every other loop.
func askAtLimit(ctx context.Context, tx pgx.Tx, repo string, pull int) (bool, error) {
	var head string
	err := tx.QueryRow(ctx, `select coalesce(last_head, '') from review_loops
		 where repo = $1 and pull = $2 and rounds >= max_rounds`, repo, pull).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if clean, err := CleanHead(ctx, tx, repo, pull, head, ""); err != nil || !clean {
		return false, err
	}
	if _, err := tx.Exec(ctx, `update review_loops set review_current = true where repo = $1 and pull = $2`, repo, pull); err != nil {
		return false, err
	}
	return true, dropSpentRequest(ctx, tx, repo, pull, false)
}

// StuckSummary is the one comment for the owner when a loop stops: why, and each open finding
// with the worker's answer, the evidence and the arbiter's view.
func StuckSummary(ctx context.Context, tx pgx.Tx, repo string, pull int, why string) (string, error) {
	rows, err := tx.Query(ctx, `select coalesce((select v.reason from reviews v where v.kind = 'verify' and v.finding_id = f.id
		         and v.verdict = 'still_open' order by v.posted_at desc limit 1), ''),
		       f.n, f.file, coalesce(f.line, 0), f.claim, coalesce(f.proof_kind, ''), coalesce(f.proof, ''),
		       coalesce(f.answer, ''), coalesce(f.answer_reason, ''), coalesce(f.answer_evidence, ''), coalesce(f.decision, ''),
		       coalesce(f.decided_by, ''), coalesce(f.decision_reason, ''), f.state
		  from review_findings f where f.repo = $1 and f.pull = $2 and f.severity = 'blocking' and f.state in ('open', 'spec_unclear')
		 order by f.n`, repo, pull)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "**The review loop of this pull request stopped for the owner:** %s. No further automatic rounds.\n\n", why)
	listed := false
	for rows.Next() {
		listed = true
		var n, line int
		var verified, file, claim, kind, proof, answer, reason, evidence, decision, by, view, state string
		if err := rows.Scan(&verified, &n, &file, &line, &claim, &kind, &proof, &answer, &reason, &evidence, &decision, &by, &view, &state); err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "**F%d** %s%s\n- Proof (%s): %s\n", n, where(file, line), claim, kind, oneLine(proof))
		switch answer {
		case "":
			b.WriteString("- The worker: no answer\n")
		case "fixed":
			b.WriteString("- The worker: fixed\n")
		default:
			fmt.Fprintf(&b, "- The worker disputes it: %s Evidence: %s\n", oneLine(reason), oneLine(evidence))
		}
		if verified != "" {
			fmt.Fprintf(&b, "- Verified still open: %s\n", oneLine(verified))
		}
		if decision != "" || state == "spec_unclear" {
			fmt.Fprintf(&b, "- Decided: %s by %s. %s\n", or(decision, "spec unclear"), or(by, "the arbiter"), oneLine(view))
		}
		b.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if listed {
		b.WriteString("The owner decides each: `/uphold n`, `/drop n`, or `/spec <text>` to amend the issue; then `/review` for one more round.")
	} else {
		b.WriteString("No finding is open: `/review` for one more round.")
	}
	return b.String(), nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 600 {
		s = s[:600] + "…"
	}
	return s
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
