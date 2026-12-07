package reviews

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// Again has a pull request's head reviewed afresh (the owner's word, `coordinator review-again`: new
// rules, a stronger model, a review that failed):
//   - a review that failed is set aside, and its head is reviewed again (no round to undo);
//   - otherwise the posted review of the loop's last reviewed head is set aside and its round
//     undone: the findings it raised are withdrawn (kept with their numbers, as the posted review
//     named them; neither open nor settled, so the new review may raise them again), the ones it
//     closed are open again, the loop has one round less, a stop it caused is lifted;
//   - with all, every review of the pull request is set aside and the loop starts over: every
//     finding withdrawn, no round, no last reviewed head (a review from scratch).
//
// Refused while a review or arbitration is under way, when a finding concerned was answered,
// decided or judged (those stand), and, without all, while a review it set aside is newer than
// every live posted one (so a repeated call never walks back a second round). Its labels come off
// (review:clean, review:stuck, and the changes it asked for while still its own), and the pull
// request is told. The dispatcher then queues the new review.
func Again(ctx context.Context, s *store.Store, repo string, pull int, all bool) (string, error) {
	var msg string
	err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		// The loop first (queueReviews takes it in the same order), then the reviews and findings.
		var lastHead, requestedBy *string
		var requested bool // the review stage's request stands (requested_by may be unknown for an older one)
		err := tx.QueryRow(ctx, `select last_head, case when requested_at is not null then requested_by::text end, requested_at is not null
			  from review_loops where repo = $1 and pull = $2 for update`, repo, pull).Scan(&lastHead, &requestedBy, &requested)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var busy int
		if err := tx.QueryRow(ctx, `select count(*) from reviews where repo = $1 and pull = $2 and state in ('waiting', 'running')`,
			repo, pull).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return fmt.Errorf("%s#%d: a review or arbitration is under way; try again once it is done", repo, pull)
		}
		// The review to set aside: the newest live one (all: every live one).
		var id, head, state string
		var round, issue int
		var mergeOnly bool
		err = tx.QueryRow(ctx, `select id::text, head_sha, state, round, issue, merge_only from reviews
			 where kind = 'review' and repo = $1 and pull = $2 and state in ('posted', 'failed')
			 order by created_at desc limit 1 for update`, repo, pull).Scan(&id, &head, &state, &round, &issue, &mergeOnly)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s#%d has no review to do again", repo, pull)
		}
		if err != nil {
			return err
		}
		ours := false
		switch {
		case all:
			// Every finding of the pull request, locked, then read anew.
			if _, err := tx.Exec(ctx, `select 1 from review_findings where repo = $1 and pull = $2 for update`, repo, pull); err != nil {
				return err
			}
			if err := standing(ctx, tx, `repo = $1 and pull = $2`, repo, pull); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update reviews set state = 'superseded', token_hash = null, failed_reason = 'set aside'
				 where kind = 'review' and repo = $1 and pull = $2 and state in ('posted', 'failed')`, repo, pull); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update review_findings set state = 'withdrawn' where repo = $1 and pull = $2 and state <> 'withdrawn'`,
				repo, pull); err != nil {
				return err
			}
			ours = requested // starting over takes back whatever the review stage asked
			if err := undoLoop(ctx, tx, repo, pull, `rounds = 0, last_head = null`, ours); err != nil {
				return err
			}
			msg = fmt.Sprintf("%s#%d: every review is set aside; the dispatcher reviews it from scratch.", repo, pull)
		case state == "failed":
			if _, err := tx.Exec(ctx, `update reviews set state = 'superseded', failed_reason = 'set aside' where id = $1::uuid`, id); err != nil {
				return err
			}
			if err := undoLoop(ctx, tx, repo, pull, `rounds = rounds`, false); err != nil { // lifts a stop
				return err
			}
			msg = fmt.Sprintf("%s#%d: the failed review of %s is set aside; the dispatcher reviews the head again.", repo, pull, short(head))
		default:
			var again bool
			if err := tx.QueryRow(ctx, `select exists (select 1 from reviews s where s.kind = 'review' and s.repo = $1 and s.pull = $2
				   and s.state = 'superseded' and s.failed_reason = 'set aside'
				   and s.created_at > coalesce((select max(p.created_at) from reviews p where p.kind = 'review' and p.repo = $1
				                                  and p.pull = $2 and p.state = 'posted'), '-infinity'))`, repo, pull).Scan(&again); err != nil {
				return err
			}
			if again {
				return fmt.Errorf("%s#%d: its last review is set aside already; the new one is on its way", repo, pull)
			}
			if lastHead == nil || *lastHead != head {
				return fmt.Errorf("%s#%d: its newest review is not of its last reviewed head; nothing to undo", repo, pull)
			}
			if _, err := tx.Exec(ctx, `select 1 from review_findings where review_id = $1::uuid for update`, id); err != nil {
				return err
			}
			if err := standing(ctx, tx, `review_id = $1::uuid`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update reviews set state = 'superseded', token_hash = null, failed_reason = 'set aside'
				 where id = $1::uuid`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update review_findings set state = 'withdrawn' where review_id = $1::uuid`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update review_findings set state = 'open', closed_round = null
				 where repo = $1 and pull = $2 and state = 'fixed' and closed_round = $3 and not $4`, repo, pull, round, mergeOnly); err != nil {
				return err
			}
			ours = requestedBy != nil && *requestedBy == id
			decrement := "1"
			if mergeOnly {
				decrement = "0"
			}
			if err := undoLoop(ctx, tx, repo, pull, `rounds = greatest(rounds - `+decrement+`, 0),
				last_head = (select head_sha from reviews where kind = 'review' and repo = $1 and pull = $2 and state = 'posted'
				             order by created_at desc limit 1)`, ours); err != nil {
				return err
			}
			msg = fmt.Sprintf("%s#%d: the review of %s (round %d) is set aside; the dispatcher reviews the head again.", repo, pull, short(head), round)
		}
		writes := []outbox.Write{
			{Repo: repo, Issue: pull, Key: "again:" + id, Payload: outbox.Comment{Body: "On the owner's word, " +
				msg[len(fmt.Sprintf("%s#%d: ", repo, pull)):] + " The findings concerned are withdrawn."}},
			{Repo: repo, Issue: pull, Payload: outbox.Label{Name: Label, Present: false}},
			{Repo: repo, Issue: pull, Payload: outbox.Label{Name: StuckLabel, Present: false}}}
		if ours {
			writes = append(writes, outbox.Write{Repo: repo, Issue: issue, Payload: outbox.Label{Name: "changes-requested", Present: false}})
		}
		return outbox.Enqueue(ctx, tx, writes...)
	})
	return msg, err
}

// standing refuses when a finding concerned was answered, decided or judged: those stand.
func standing(ctx context.Context, tx pgx.Tx, where string, args ...any) error {
	var n int
	if err := tx.QueryRow(ctx, `select count(*) from review_findings g where `+where+`
		   and g.state <> 'withdrawn' and (g.answer is not null or g.decision is not null
		        or exists (select 1 from reviews a where a.finding_id = g.id)
		        or exists (select 1 from reproductions p where p.finding_id = g.id))`, args...).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: %d finding(s) concerned were answered, decided or judged; they stand", ErrRefused, n)
	}
	return nil
}

// undoLoop moves the loop back (set: the rounds and last head), lifts a stop, and takes back the
// changes request when it is the review stage's own (ours).
func undoLoop(ctx context.Context, tx pgx.Tx, repo string, pull int, set string, ours bool) error {
	_, err := tx.Exec(ctx, `update review_loops set `+set+`, stuck_at = null, stuck_reason = null,
		requested_at = case when $3 then null else requested_at end,
		requested_seen = case when $3 then false else requested_seen end,
		requested_by = case when $3 then null else requested_by end
		 where repo = $1 and pull = $2`, repo, pull, ours)
	return err
}
