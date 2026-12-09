package poller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
)

// mirrorIssues batches one stream's rows in bounded, short transactions. Unlike event handlers,
// these idempotent cache upserts do not need one transaction per row.
func (p *Poller) mirrorIssues(ctx context.Context, repo github.Repo, issues []github.Issue) error {
	for len(issues) > 0 {
		page := issues[:min(100, len(issues))]
		trusted, err := p.trustedLabels(ctx, repo, page)
		if err != nil {
			return err
		}
		if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			batch := &pgx.Batch{}
			for i, is := range page {
				batch.Queue(`insert into issues(repo,number,database_id,node_id,title,body,state,labels,is_pr,created_at,updated_at,closed_at,github_labels,labels_read_at)
                    values($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,now())
                    on conflict(repo,number) do update set database_id=excluded.database_id,node_id=excluded.node_id,
                        title=excluded.title,body=excluded.body,state=excluded.state,labels=excluded.labels,github_labels=excluded.github_labels,labels_read_at=excluded.labels_read_at,
                        is_pr=excluded.is_pr,created_at=excluded.created_at,updated_at=excluded.updated_at,closed_at=excluded.closed_at,
                        state_observed_at=case when (issues.state,issues.closed_at) is distinct from
                            (excluded.state,excluded.closed_at) then now() else issues.state_observed_at end
                    where issues.updated_at <= excluded.updated_at`,
					string(repo), is.Number, is.ID, is.NodeID, is.Title, is.Body, is.State, trusted[i], is.IsPR, is.CreatedAt, is.UpdatedAt, is.ClosedAt, nonNil(is.Labels))
			}
			results := tx.SendBatch(ctx, batch)
			accepted := make([]int, 0, len(page))
			for _, is := range page {
				tag, err := results.Exec()
				if err != nil {
					_ = results.Close()
					return err
				}
				if tag.RowsAffected() > 0 {
					accepted = append(accepted, is.Number)
				}
			}
			if err := results.Close(); err != nil {
				return err
			}
			if p.IssuesMirrored != nil && len(accepted) > 0 {
				return p.IssuesMirrored(ctx, tx, repo, accepted)
			}
			return nil
		}); err != nil {
			return err
		}
		issues = issues[len(page):]
	}
	return nil
}

type snapshot struct {
	github, trusted []string
	updatedAt       time.Time
	readAt          *time.Time // when the label history behind trusted was read; nil: never
}

// trustedLabels is, for each issue, the labels the coordinator decides by (its `labels`): its labels on GitHub
// less the edits of the workers' account (github.TrustedLabels). The timeline is read only for an
// issue that changed since the last snapshot; a pull request has none.
func (p *Poller) trustedLabels(ctx context.Context, repo github.Repo, page []github.Issue) ([][]string, error) {
	out := make([][]string, len(page))
	stored := map[int]snapshot{}
	if p.Config.WorkerLogin != "" {
		if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			clear(stored)
			numbers := make([]int, len(page))
			for i, is := range page {
				numbers[i] = is.Number
			}
			rows, err := tx.Query(ctx, `select number, github_labels, labels, updated_at, labels_read_at from issues where repo=$1 and number=any($2)`, string(repo), numbers)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var n int
				var l snapshot
				if err := rows.Scan(&n, &l.github, &l.trusted, &l.updatedAt, &l.readAt); err != nil {
					return err
				}
				stored[n] = l
			}
			return rows.Err()
		}); err != nil {
			return nil, err
		}
	}
	for i, is := range page {
		raw := nonNil(is.Labels)
		out[i] = raw
		if p.Config.WorkerLogin == "" || is.IsPR {
			continue
		}
		// An issue's snapshot that has not moved has the same timeline; one that has may hold a
		// worker's add and remove that cancel out, so it is read again even if its labels are equal.
		// A snapshot whose history was never read (kept from before the upgrade) is read too.
		if old, ok := stored[is.Number]; ok && old.readAt != nil && old.updatedAt.Equal(is.UpdatedAt) && slices.Equal(old.github, raw) {
			out[i] = old.trusted
			continue
		}
		changes, err := p.GitHub.LabelChanges(ctx, repo, is.Number)
		if err != nil {
			return nil, err
		}
		out[i] = nonNil(github.TrustedLabels(raw, changes, p.Config.WorkerLogin))
	}
	return out, nil
}

func nonNil(l []string) []string { // a null array would break the not-null column
	if l == nil {
		return []string{}
	}
	return l
}

func (p *Poller) mirrorPull(ctx context.Context, repo github.Repo, pr github.Pull) (bool, error) {
	var accepted bool
	err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		accepted = false
		tag, err := tx.Exec(ctx, `insert into pull_requests(repo,number,state,merged_at,head_ref,head_repo,body,updated_at,head_sha)
            values($1,$2,$3,$4,$5,$8,$6,$7,$9)
            on conflict(repo,number) do update set state=excluded.state,merged_at=excluded.merged_at,
                head_ref=excluded.head_ref,head_repo=excluded.head_repo,body=excluded.body,updated_at=excluded.updated_at,
                head_sha=excluded.head_sha
            where pull_requests.updated_at <= excluded.updated_at`,
			string(repo), pr.Number, pr.State, pr.MergedAt, pr.Head.Ref, pr.Body, pr.UpdatedAt, pr.Head.Repo.FullName, pr.Head.SHA)
		accepted = tag.RowsAffected() > 0
		if err == nil && accepted && p.PullMirrored != nil {
			return p.PullMirrored(ctx, tx, repo, pr)
		}
		return err
	})
	return accepted, err
}

// openIssueNumbers reads open tracked objects; historical closed objects do not add per-round calls.
func (p *Poller) openIssueNumbers(ctx context.Context, repo github.Repo) ([]int, error) {
	var out []int
	err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		out = nil
		query := `select number from issues where repo=$1 and not is_pr and state='open' order by number`
		rows, err := tx.Query(ctx, query, string(repo))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

func (p *Poller) pollDependencies(ctx context.Context, repo github.Repo) error {
	// Use the database clock for both observation and read order. A read already in flight
	// when closure is observed cannot establish that the dependency list is fresh.
	var readStarted time.Time
	if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select clock_timestamp()`).Scan(&readStarted)
	}); err != nil {
		return err
	}
	lists, err := p.GitHub.OpenIssueDependencies(ctx, repo)
	if err != nil {
		return err
	}
	known, err := p.openIssueNumbers(ctx, repo)
	if err != nil {
		return err
	}
	// Absence from OPEN is not proof of deletion: it may have closed, transferred, or lagged.
	for _, n := range known {
		if _, ok := lists[n]; ok {
			continue
		}
		is, _, err := p.GitHub.GetIssue(ctx, repo, n)
		if github.IsGone(err) {
			if err := p.deleteIssue(ctx, repo, n); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := p.mirrorIssues(ctx, repo, []github.Issue{is}); err != nil {
			return err
		}
		if is.State == "closed" {
			lists[n] = nil
		}
	}
	type edge struct {
		Issue            int        `json:"issue"`
		BlockerRepo      string     `json:"blocker_repo"`
		BlockerIssue     int        `json:"blocker_issue"`
		BlockerState     string     `json:"blocker_state"`
		BlockerUpdatedAt *time.Time `json:"blocker_updated_at"`
		BlockerClosedAt  *time.Time `json:"blocker_closed_at"`
	}
	edges := []edge{}
	numbers := []int{}
	for n, refs := range lists {
		numbers = append(numbers, n)
		for _, ref := range refs {
			if ref.Repo == "" {
				return fmt.Errorf("poller: dependency of %d has no repository", n)
			}
			var updated *time.Time
			if !ref.UpdatedAt.IsZero() {
				updated = &ref.UpdatedAt
			}
			edges = append(edges, edge{n, string(ref.Repo), ref.Number, ref.State, updated, ref.ClosedAt})
		}
	}
	data, err := json.Marshal(edges)
	if err != nil {
		return err
	}
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Intake uses the same graph lock for cycle checking (DESIGN §5). Replace only this
		// repository's successfully read lists, atomically, including removals.
		if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from dependencies d where repo=$1 and
            (issue=any($2) or issue in (select number from issues where repo=$1 and state='closed'))
            and not exists (select 1 from jsonb_to_recordset($3::jsonb)
                as e(issue int,blocker_repo text,blocker_issue int)
                where (d.issue,d.blocker_repo,d.blocker_issue)=(e.issue,e.blocker_repo,e.blocker_issue))`, string(repo), numbers, string(data)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `insert into dependencies(repo,issue,blocker_repo,blocker_issue,blocker_state,blocker_updated_at,blocker_closed_at,read_started_at)
            select $1,issue,blocker_repo,blocker_issue,blocker_state,blocker_updated_at,blocker_closed_at,$3 from jsonb_to_recordset($2::jsonb)
                as e(issue int,blocker_repo text,blocker_issue int,blocker_state text,blocker_updated_at timestamptz,blocker_closed_at timestamptz)
            on conflict(repo,issue,blocker_repo,blocker_issue) do update set
                blocker_state=excluded.blocker_state,blocker_updated_at=excluded.blocker_updated_at,blocker_closed_at=excluded.blocker_closed_at,
                read_started_at=excluded.read_started_at,
                observed_at=case when (dependencies.blocker_state,dependencies.blocker_closed_at) is distinct from
                    (excluded.blocker_state,excluded.blocker_closed_at) then now() else dependencies.observed_at end
            where dependencies.blocker_updated_at is null or dependencies.blocker_updated_at <= excluded.blocker_updated_at`, string(repo), string(data), readStarted)
		return err
	})
}

// An issue cannot become a PR. Known types can safely classify comments; a comment on an object
// not yet visible in the issue stream still requires a direct GitHub read before dispatch.
func (p *Poller) issueTypes(ctx context.Context, repo github.Repo) (map[int]bool, error) {
	var types map[int]bool
	err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		types = map[int]bool{}
		rows, err := tx.Query(ctx, `select number,is_pr from issues where repo=$1`, string(repo))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int
			var isPR bool
			if err := rows.Scan(&n, &isPR); err != nil {
				return err
			}
			types[n] = isPR
		}
		return rows.Err()
	})
	return types, err
}

func (p *Poller) boardKey() string {
	return fmt.Sprintf("%s/%d", p.Config.BoardLogin, p.Config.BoardNumber)
}

func (p *Poller) pollBoard(ctx context.Context) error {
	board, err := p.GitHub.ReadBoard(ctx, p.Config.BoardLogin, p.Config.BoardNumber)
	if err != nil {
		return err
	}
	// A complete snapshot and its cursor commit together, so deleted items cannot be applied
	// from a known older board revision. Per-item and per-field guards protect their readings.
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		key := p.boardKey()
		if _, err := tx.Exec(ctx, `insert into cursors(repo,stream) values($1,'board') on conflict do nothing`, key); err != nil {
			return err
		}
		var previous *time.Time
		if err := tx.QueryRow(ctx, `select since from cursors where repo=$1 and stream='board' for update`, key).Scan(&previous); err != nil {
			return err
		}
		if previous != nil && board.UpdatedAt.Before(*previous) {
			return nil
		}
		ids := []string{}
		batch := &pgx.Batch{}
		for _, item := range board.Items {
			ids = append(ids, item.ItemID)
			fields, err := json.Marshal(item.Fields)
			if err != nil {
				return err
			}
			batch.Queue(`insert into board_items(board,item_id,repo,number,fields,position,updated_at)
                values($1,$2,$3,$4,$5,$6,$7)
                on conflict(board,item_id) do update set repo=excluded.repo,number=excluded.number,
                    position=excluded.position,updated_at=excluded.updated_at,
                    fields=excluded.fields || coalesce((
                        select jsonb_object_agg(old.key,old.value) from jsonb_each(board_items.fields) old
                        where (excluded.fields ? old.key and
                            (old.value->>'UpdatedAt')::timestamptz > (excluded.fields->old.key->>'UpdatedAt')::timestamptz)
                            or (not (excluded.fields ? old.key) and
                            (old.value->>'UpdatedAt')::timestamptz > excluded.updated_at)
                    ),'{}'::jsonb)
                where board_items.updated_at <= excluded.updated_at`,
				key, item.ItemID, string(item.Repo), item.Number, string(fields), item.Position, item.UpdatedAt)
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from board_items where board=$1 and not(item_id=any($2)) and updated_at <= $3`, key, ids, board.UpdatedAt); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update cursors set since=$2,updated_at=now() where repo=$1 and stream='board'`, key, board.UpdatedAt)
		return err
	})
}

// A disappeared object loses both incoming and outgoing edges under the intake graph lock.
func (p *Poller) deleteIssue(ctx context.Context, repo github.Repo, n int) error {
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `delete from dependencies where (repo=$1 and issue=$2) or (blocker_repo=$1 and blocker_issue=$2)`, string(repo), n); err != nil {
			return err
		}
		for _, table := range []string{"issues", "pull_requests", "board_items"} {
			if _, err := tx.Exec(ctx, `delete from `+table+` where repo=$1 and number=$2`, string(repo), n); err != nil {
				return err
			}
		}
		return nil
	})
}

// A closed PR needs one final read per observed revision. The separate marker is not the
// review-event watermark: advancing one must not narrow the other stream's dispatch window.
type reviewTarget struct {
	Number    int
	UpdatedAt time.Time
	Pending   bool
	Closed    bool
}

func (p *Poller) reviewTargets(ctx context.Context, repo github.Repo, window []int) ([]reviewTarget, error) {
	var targets []reviewTarget
	err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		targets = nil
		rows, err := tx.Query(ctx, `select p.number,p.updated_at,(c.stream is null or (p.state='open' and c.since is not null)),p.state='closed'
   from pull_requests p left join cursors c on c.repo=p.repo and c.stream='reviewed-pull:'||p.number
   where p.repo=$1 and (p.state='open' or
    ((c.stream is not null or p.number=any($2)) and (c.since is null or c.since<p.updated_at)))
   order by p.number`, string(repo), window)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var target reviewTarget
			if err := rows.Scan(&target.Number, &target.UpdatedAt, &target.Pending, &target.Closed); err != nil {
				return err
			}
			targets = append(targets, target)
		}
		return rows.Err()
	})
	return targets, err
}

// An observed open state clears a previous final-read marker. Parent timestamps have second
// precision, so closing (or reopening) need not strictly advance the timestamp.
func (p *Poller) markReviewPending(ctx context.Context, repo github.Repo, stream string) error {
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `insert into cursors(repo,stream) values($1,$2)
   on conflict(repo,stream) do update set since=null,updated_at=now()`, string(repo), stream)
		return err
	})
}

// readStoredLabels reads the label history of every open issue whose `labels` were never made
// from it (the issues stored before the upgrade that added github_labels), so that a label the
// workers' account added then does not steer the board until the issue changes. Without a
// workers' account there is nothing to discount: the issues are marked as they stand.
func (p *Poller) readStoredLabels(ctx context.Context, repo github.Repo) error {
	type row struct {
		number int
		raw    []string
	}
	var todo []row
	if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select number, github_labels from issues
			where repo = $1 and state = 'open' and not is_pr and labels_read_at is null`, string(repo))
		if err != nil {
			return err
		}
		defer rows.Close()
		todo = nil
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.number, &r.raw); err != nil {
				return err
			}
			todo = append(todo, r)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	for _, r := range todo {
		trusted := r.raw
		if p.Config.WorkerLogin != "" {
			changes, err := p.GitHub.LabelChanges(ctx, repo, r.number)
			if err != nil {
				return err
			}
			trusted = nonNil(github.TrustedLabels(r.raw, changes, p.Config.WorkerLogin))
		}
		// Only if the issue still shows what was read: a newer snapshot has its own history read.
		if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `update issues set labels = $4, labels_read_at = now()
				where repo = $1 and number = $2 and github_labels = $3 and labels_read_at is null`, string(repo), r.number, r.raw, trusted)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}
