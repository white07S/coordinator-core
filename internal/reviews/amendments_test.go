package reviews

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestFixHeartbeatDeliversAmendments(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	session := w.session()
	w.exec(`update claims set session_id = $2::uuid, fix_base_sha = 'aaa111' where id = $1::uuid`, w.claim, session)
	w.review(w.running("aaa111", "t1", 1, ""), Submission{Verdict: "changes", Findings: []Finding{leak}})
	const text = "Examples may name fictional customers."
	const source = "https://github.com/acme/shop/issues/7#issuecomment-123"
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := Owner(ctx, tx, w.repo, 8, "spec", text, source)
		return err
	})
	for range 2 { // An unknown response outcome can be retried without losing the amendment.
		got, err := FixHeartbeat(ctx, w.s, w.agent, w.claim, 5)
		if err != nil || len(got) != 1 || got[0] != (Amendment{Text: text, URL: source}) {
			t.Fatalf("heartbeat: %+v, %v", got, err)
		}
	}
	var count int
	var delivered time.Time
	w.one(`select count(*), min(delivered_at) from review_amendment_deliveries
		where repo = $1 and pull = 8 and n = 1 and session_id = $2::uuid and via = 'heartbeat'`,
		[]any{&count, &delivered}, w.repo, session)
	if count != 1 || delivered.IsZero() {
		t.Fatalf("delivery: %d at %s", count, delivered)
	}
	if err := AnswerFindings(ctx, w.s, w.agent, w.claim, 5, []WorkerAnswer{{Finding: "F1", Answer: "fixed", Commit: "aaa1234"}}); err != nil {
		t.Fatal(err)
	}
	// An amendment that arrives after the answer must not be counted as known at answer time.
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		_, err := Owner(ctx, tx, w.repo, 8, "spec", "Keep all examples in tests.", source)
		return err
	})
	if got, err := FixHeartbeat(ctx, w.s, w.agent, w.claim, 5); err != nil || len(got) != 2 {
		t.Fatalf("second amendment: %+v, %v", got, err)
	}
	inTx(t, w.s, func(ctx context.Context, tx pgx.Tx) error {
		_, open, err := Lists(ctx, tx, w.repo, 8)
		if err == nil && !strings.Contains(open, "before its answer: 1/2") {
			t.Fatalf("delivery evidence missing: %s", open)
		}
		return err
	})
}

func TestFixHeartbeatRefusesInactiveOrForeignClaims(t *testing.T) {
	for name, change := range map[string]string{
		"no fix":   `update claims set fix_base_sha = null where id = $1::uuid`,
		"closed":   `update claims set closed_at = now(), close_reason = 'merged' where id = $1::uuid`,
		"paused":   `update claims set paused_at = now() where id = $1::uuid`,
		"ended":    `update sessions set state = 'ended', ended_at = now() where id = (select session_id from claims where id = $1::uuid)`,
		"gone":     `update sessions set gone_at = now() where id = (select session_id from claims where id = $1::uuid)`,
		"starting": `update sessions set state = 'starting' where id = (select session_id from claims where id = $1::uuid)`,
		"fence":    `update claims set fence = fence + 1 where id = $1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.exec(`update claims set session_id = $2::uuid, fix_base_sha = 'aaa111' where id = $1::uuid`, w.claim, w.session())
			if _, err := FixHeartbeat(context.Background(), w.s, "someone-else", w.claim, 5); !errors.Is(err, ErrRefused) {
				t.Fatalf("foreign claim: %v", err)
			}
			w.exec(change, w.claim)
			if _, err := FixHeartbeat(context.Background(), w.s, w.agent, w.claim, 5); !errors.Is(err, ErrRefused) {
				t.Fatalf("inactive claim: %v", err)
			}
		})
	}
}

func TestFixHeartbeatBeforeStartConfirmation(t *testing.T) {
	w := newWorld(t)
	session := w.session()
	w.exec(`update sessions set state = 'starting' where id = $1::uuid`, session)
	w.exec(`update claims set session_id = $2::uuid, fix_base_sha = 'aaa111' where id = $1::uuid`, w.claim, session)
	w.exec(`insert into dispatches (session_id, kind, state, payload) values ($1::uuid, 'start', 'taken', '{}')`, session)
	if _, err := FixHeartbeat(context.Background(), w.s, w.agent, w.claim, 5); err != nil {
		t.Fatalf("heartbeat before the runner reports success: %v", err)
	}
}
