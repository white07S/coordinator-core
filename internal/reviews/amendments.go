package reviews

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
)

// Amendment is a recorded addition to a pull request's SPEC, in recording order.
type Amendment struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// reviewerOnly marks an amendment for the reviewer alone (`/spec reviewer: ...`).
var reviewerOnly = regexp.MustCompile(`(?i)^\s*reviewer\s*:`)

// ForReviewerOnly says whether an amendment's text is a note to the reviewer, which no worker is
// given.
func ForReviewerOnly(text string) bool { return reviewerOnly.MatchString(text) }

// workersAmendments is the SQL condition, on an amendment's text a.body, of ForReviewerOnly's
// opposite: what workers are given and what their deliveries count.
const workersAmendments = `a.body !~* '^\s*reviewer\s*:'`

// Amendments are those a worker is given: the reviewers' text, with its source, but for the notes
// to the reviewer alone. Old amendments without source metadata link to the pull request's
// conversation.
func Amendments(ctx context.Context, tx pgx.Tx, repo string, pull int) ([]Amendment, error) {
	rows, err := tx.Query(ctx, `select a.body, coalesce(s.url, $3)
		from review_loops l cross join lateral unnest(l.amendments) with ordinality a(body, n)
		left join review_amendment_sources s on s.repo = l.repo and s.pull = l.pull and s.n = a.n
		where l.repo = $1 and l.pull = $2 and `+workersAmendments+` order by a.n`, repo, pull,
		fmt.Sprintf("https://github.com/%s/pull/%d", repo, pull))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Amendment])
}

// RecordAmendmentDelivery records the first delivery of each amendment to a session. A prompt
// counts only after the runner confirms its start; a heartbeat counts when its response is
// issued. Heartbeats replay all amendments so a lost response never consumes an update.
func RecordAmendmentDelivery(ctx context.Context, tx pgx.Tx, repo string, pull int, session string, count int, via string) error {
	_, err := tx.Exec(ctx, `insert into review_amendment_deliveries (repo, pull, n, session_id, via)
		select $1, $2, a.n, $3::uuid, $5
		from review_loops l cross join lateral unnest(l.amendments) with ordinality a(body, n)
		where l.repo = $1 and l.pull = $2 and `+workersAmendments+` order by a.n limit $4
		on conflict (repo, pull, n, session_id) do nothing`, repo, pull, session, count, via)
	return err
}

// FixHeartbeat delivers amendments only to the current fix session of an open claim. A taken
// start may heartbeat before the runner's success report arrives.
// It does not renew a claim in review or allow any of the working-claim operations.
func FixHeartbeat(ctx context.Context, s *store.Store, agent, claim string, fence int64) (out []Amendment, err error) {
	err = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		var repo, session string
		var pull int
		err := tx.QueryRow(ctx, `select c.repo, c.pull_number, s.id::text
			from claims c join sessions s on s.id = c.session_id
			where c.id = $1::uuid and c.agent = $2 and c.fence = $3 and c.closed_at is null
			and c.state = 'review' and c.pull_number is not null
			and (c.fix_base_sha is not null or exists (select 1 from dispatches d
			     where d.session_id = s.id and d.kind = 'start' and d.state = 'done'
			       and (d.payload->>'fix_pull')::int = c.pull_number))
			and c.paused_at is null and s.state in ('starting', 'running') and s.ended_at is null and s.gone_at is null
			and (s.state = 'running' or exists (select 1 from dispatches d
			     where d.session_id = s.id and d.kind = 'start' and d.state = 'taken'))
			for update of c, s`, claim, agent, fence).Scan(&repo, &pull, &session)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: no running fix session with that claim and fence is yours", ErrRefused)
		}
		if err != nil {
			return err
		}
		if out, err = Amendments(ctx, tx, repo, pull); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `update sessions set last_seen_at = now() where id = $1::uuid`, session); err != nil {
			return err
		}
		return RecordAmendmentDelivery(ctx, tx, repo, pull, session, len(out), "heartbeat")
	})
	return out, err
}
