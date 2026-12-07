package reviews

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// A finding the worker answered fixed and the next round keeps open is not yet a repetition: a
// reviewer that did not find the fix quotes the finding again. One session of the reviewer's
// provider checks that finding alone on the reviewed head, and only what it confirms counts.

// queueVerifications queues one verification of each finding the round quoted again.
func queueVerifications(ctx context.Context, tx pgx.Tx, r review, requoted []stored) error {
	for _, f := range requoted {
		if _, err := tx.Exec(ctx, `insert into reviews (kind, repo, pull, issue, claim_id, head_sha, base_ref, author_provider,
			reviewer_provider, round, finding_id, verifies)
			select 'verify', repo, pull, issue, claim_id, head_sha, base_ref, author_provider, reviewer_provider, round, $2::uuid, id
			  from reviews where id = $1::uuid`, r.id, f.id); err != nil {
			return err
		}
	}
	return nil
}

// Verification is the verifier's one call.
type Verification struct {
	Verdict string `json:"verdict" jsonschema:"still_open or fixed"`
	File    string `json:"file,omitempty" jsonschema:"still_open: the file where it holds, at the checked-out commit"`
	Line    int    `json:"line,omitempty" jsonschema:"still_open: the line where it holds"`
	Reason  string `json:"reason" jsonschema:"why, naming the code you read and what you ran"`
}

// Verify takes a verifier's verdict. fixed closes the finding; still_open moves it to where it
// holds now. A finding the owner decided after the verification was queued stays as decided.
func Verify(ctx context.Context, s *store.Store, id string, in Verification) (Answer, error) {
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var finding, parent, state string
		var round int
		if err := tx.QueryRow(ctx, `select finding_id::text, verifies::text, state, round from reviews
			where id = $1::uuid and kind = 'verify' for update`, id).Scan(&finding, &parent, &state, &round); err != nil {
			return err
		}
		switch {
		case state != "running":
			return fmt.Errorf("%w: this verification is %s; stop", ErrRefused, state)
		case in.Verdict != "still_open" && in.Verdict != "fixed":
			return fmt.Errorf("%w: verdict must be still_open or fixed", ErrRefused)
		case strings.TrimSpace(in.Reason) == "":
			return fmt.Errorf("%w: give the reason", ErrRefused)
		case in.Verdict == "still_open" && (strings.TrimSpace(in.File) == "" || in.Line <= 0):
			return fmt.Errorf("%w: still_open needs the file and line where it holds", ErrRefused)
		}
		reason := in.Reason
		if in.Verdict == "still_open" {
			reason = where(in.File, in.Line) + reason
		}
		if _, err := tx.Exec(ctx, `update reviews set state = 'posted', verdict = $2, reason = $3, answered_at = now(),
			posted_at = now(), token_hash = null where id = $1::uuid`, id, in.Verdict, reason); err != nil {
			return err
		}
		set, args := `state = 'fixed', closed_round = $3`, []any{finding, id, round}
		if in.Verdict == "still_open" {
			set, args = `file = $3, line = $4`, []any{finding, id, in.File, in.Line}
		}
		if _, err := tx.Exec(ctx, `update review_findings f set `+set+` where f.id = $1::uuid and f.state = 'open'
			and (f.decided_by is distinct from 'owner' or f.decided_at < (select created_at from reviews where id = $2::uuid))`,
			args...); err != nil {
			return err
		}
		return conclude(ctx, tx, parent)
	})
	return Answer{Message: "Recorded; the coordinator applies it. Stop now: this session is ended."}, err
}

// VerificationFailed follows a verification that ended without a verdict (already marked
// failed): its finding is neither confirmed nor closed, so the owner decides.
func VerificationFailed(ctx context.Context, tx pgx.Tx, id string) error {
	var parent string
	if err := tx.QueryRow(ctx, `select verifies::text from reviews where id = $1::uuid`, id).Scan(&parent); err != nil {
		return err
	}
	return conclude(ctx, tx, parent)
}

// conclude does what follows a round that waited for verifications, once the last is done.
func conclude(ctx context.Context, tx pgx.Tx, reviewID string) error {
	// The review's lock makes its verifications conclude one at a time.
	r, err := loadReview(ctx, tx, reviewID)
	if err != nil || r.state != "posted" {
		return err
	}
	var pending, claimOpen, progressed bool
	var verdict, deferred string
	if err := tx.QueryRow(ctx, `select exists (select 1 from reviews where verifies = v.id and state in ('waiting', 'running')),
		       c.closed_at is null and c.state = 'review',
		       coalesce(v.progressed, false) or exists (select 1 from reviews where verifies = v.id and verdict = 'fixed'),
		       v.verdict, coalesce(v.reason, '')
		  from reviews v join claims c on c.id = v.claim_id where v.id = $1::uuid`, reviewID).
		Scan(&pending, &claimOpen, &progressed, &verdict, &deferred); err != nil {
		return err
	}
	if pending || !claimOpen {
		return nil
	}
	rows, err := tx.Query(ctx, `select f.n, coalesce(v.verdict, ''), f.state in ('open', 'spec_unclear')
		  from reviews v join review_findings f on f.id = v.finding_id where v.verifies = $1::uuid order by f.n`, reviewID)
	if err != nil {
		return err
	}
	var trips, lines []string
	var n int
	var found string
	var open bool
	if _, err := pgx.ForEachRow(rows, []any{&n, &found, &open}, func() error {
		switch {
		case !open:
			lines = append(lines, fmt.Sprintf("- F%d: closed", n))
		case found == "still_open":
			lines = append(lines, fmt.Sprintf("- F%d: still open", n))
			trips = append(trips, fmt.Sprintf("repetition: F%d was answered fixed and is still open", n))
		case found == "fixed": // the owner upheld it meanwhile
			lines = append(lines, fmt.Sprintf("- F%d: upheld by the owner, it stands", n))
		default:
			lines = append(lines, fmt.Sprintf("- F%d: not verified", n))
			trips = append(trips, fmt.Sprintf("F%d was answered fixed, quoted again, and its verification ended without a verdict", n))
		}
		return nil
	}); err != nil {
		return err
	}
	if !progressed {
		trips = append(trips, noProgress)
	}
	if deferred != "" {
		trips = append(trips, deferred)
	}
	var stillOpen bool
	var rounds, maxRounds int
	if err := tx.QueryRow(ctx, `select exists (select 1 from review_findings where repo = $1 and pull = $2 and severity = 'blocking'
		and state in ('open', 'spec_unclear')), rounds, max_rounds from review_loops where repo = $1 and pull = $2`,
		r.repo, r.pull).Scan(&stillOpen, &rounds, &maxRounds); err != nil {
		return err
	}
	if !stillOpen { // nothing left to stop for, whatever the round itself closed
		verdict, trips = "clean", nil
	}
	why := strings.Join(trips, "; ")
	if stillOpen && rounds >= maxRounds && why == "" {
		why = roundsOut(maxRounds)
	}
	if _, err := tx.Exec(ctx, `update reviews set verdict = $2, reason = nullif($3, '') where id = $1::uuid`, reviewID, verdict, why); err != nil {
		return err
	}
	return follow(ctx, tx, r, why, verdict == "clean", stillOpen, outbox.Write{Repo: r.repo, Issue: r.pull, Key: "verify:" + reviewID,
		Payload: outbox.Comment{Body: fmt.Sprintf("Verification of the findings quoted again on %s:\n\n%s", r.head, strings.Join(lines, "\n"))}})
}
