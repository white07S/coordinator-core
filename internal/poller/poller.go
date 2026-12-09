// Package poller mirrors GitHub and delivers inputs to registered handlers. It makes no work
// decisions. Network reads finish before guarded database transactions begin (DESIGN §4–5).
package poller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/store"
)

const overlap = 5 * time.Minute

// DefaultInterval is shared with the release sweep freshness check.
const DefaultInterval = 45 * time.Second

// Config names the watched repositories and a user-owned Projects board. Interval defaults to
// 45 seconds. The caller owns configuration discovery and leader lease renewal.
type Config struct {
	Repositories []github.Repo
	BoardLogin   string
	BoardNumber  int
	Interval     time.Duration
	// WorkerLogin is the workers' account. Labels it added or removed do not count: issues
	// carry trusted_labels, the labels less its edits. Empty: every label counts.
	WorkerLogin string
}

// Kind identifies a handler registration and the inbox source namespace.
type Kind string

const (
	IssueComment Kind = "issue_comment"
	// PullComment is a comment in a pull request's conversation: only the review stage's
	// commands are taken from it; it never dispatches an issue command.
	PullComment Kind = "pull_comment"
	PullReview  Kind = "pull_review"
	PullOpened  Kind = "pull_opened"
	PullMerged  Kind = "pull_merged"
	PullClosed  Kind = "pull_closed"
)

// Event has exactly one payload, selected by Kind. SourceID includes the repository so PR
// numbers (and fake IDs in isolated tests) cannot collide across repositories.
type Event struct {
	Kind     Kind
	SourceID string
	Repo     github.Repo
	Number   int
	Comment  *github.Comment
	Review   *github.Review
	Pull     *github.Pull
}

// Handler applies an input inside the inbox transaction. It must use only tx (no network or
// other external effects), and enqueue any GitHub writes with outbox.Enqueue in that transaction.
type Handler interface {
	Handle(context.Context, pgx.Tx, Event) error
}

// Poller is used by one loop. Set dependencies and handlers before calling Poll or Run; do not
// call them concurrently. A new instance, or a changed leader fence, first performs a full poll.
type Poller struct {
	Store    *store.Store
	GitHub   *github.Client
	Leader   *leader.Lease
	Config   Config
	Handlers map[Kind]Handler
	Log      *slog.Logger
	// IssuesMirrored observes accepted issue snapshots in their mirror transaction. It must
	// only use tx; unlike events it may run repeatedly and must be state-checked/idempotent.
	IssuesMirrored func(context.Context, pgx.Tx, github.Repo, []int) error

	// PullMirrored observes each accepted PR snapshot under the same rules as IssuesMirrored.
	PullMirrored func(context.Context, pgx.Tx, github.Repo, github.Pull) error

	rebuilt      map[string]int64
	beforeCursor func(string) error // crash injection after handling, before cursor commit
}

// Run polls immediately, then every Interval. A failed poll is retried on the next tick; a lost
// lease forces another rebuild when leadership returns. Cancellation stops reads and waits.
func (p *Poller) Run(ctx context.Context) error {
	interval := p.Config.Interval
	if interval == 0 {
		interval = DefaultInterval
	}
	if interval < 0 {
		return errors.New("poller: interval must be positive")
	}
	log := p.Log
	if log == nil {
		log = slog.Default()
	}
	ticks := time.NewTicker(interval)
	defer ticks.Stop()
	for {
		if err := p.Poll(ctx); err != nil && ctx.Err() == nil {
			log.Warn("poller: poll failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks.C:
		}
	}
}

// Poll reads every watched stream once. Each successful stream leaves rebuild mode
// independently; sibling failures do not stop polling or reset its cursor.
func (p *Poller) Poll(ctx context.Context) (err error) {
	defer func() {
		if errors.Is(err, leader.ErrNotLeader) {
			p.rebuilt = nil
		}
	}()
	if p.Store == nil || p.GitHub == nil || p.Leader == nil {
		return errors.New("poller: store, GitHub and leader are required")
	}
	if p.Config.BoardLogin == "" || p.Config.BoardNumber <= 0 {
		return errors.New("poller: board login and number are required")
	}
	if err := p.inTx(ctx, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		p.rebuilt = nil
		return err
	}
	// The client pauses writes on secondary limits. The poll loop also respects that pause
	// before starting another read round, including Retry-After values longer than Interval.
	if delay := time.Until(p.GitHub.PausedUntil()); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	var failures []error
	for _, repo := range p.Config.Repositories {
		if err := p.pollRepository(ctx, repo); err != nil {
			failures = append(failures, fmt.Errorf("poller: %s: %w", repo, err))
		}
	}
	if err := p.pollBoard(ctx); err != nil {
		failures = append(failures, fmt.Errorf("poller: board: %w", err))
	}
	return errors.Join(failures...)
}

// A failed stream retries its rebuild; successful siblings keep their incremental cursors.
func (p *Poller) stream(repo github.Repo, name string, poll func(bool) error) error {
	key := string(repo) + ":" + name
	fence := p.Leader.Fence()
	if err := poll(p.rebuilt[key] != fence); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if p.rebuilt == nil {
		p.rebuilt = map[string]int64{}
	}
	p.rebuilt[key] = fence
	return nil
}

func (p *Poller) inTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return p.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := p.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

func (p *Poller) since(ctx context.Context, repo github.Repo, stream string) (time.Time, error) {
	var at *time.Time
	err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		at = nil
		err := tx.QueryRow(ctx, `select since from cursors where repo=$1 and stream=$2`, string(repo), stream).Scan(&at)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if at == nil {
		return time.Time{}, err
	}
	return at.Add(-overlap), err
}

func (p *Poller) saveCursor(ctx context.Context, repo github.Repo, stream string, at time.Time) error {
	if p.beforeCursor != nil {
		if err := p.beforeCursor(stream); err != nil {
			return err
		}
	}
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var value any
		if !at.IsZero() {
			value = at
		}
		_, err := tx.Exec(ctx, `insert into cursors(repo,stream,since) values($1,$2,$3)
            on conflict(repo,stream) do update set since=greatest(cursors.since,excluded.since), updated_at=now()`,
			string(repo), stream, value)
		return err
	})
}

func (p *Poller) handle(ctx context.Context, e Event, baseline bool) error {
	h := p.Handlers[e.Kind]
	return p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		// Progress uses the GitHub revision even when a command/lifecycle ID was
		// already handled. Re-reading the same revision cannot extend inactivity.
		if err := recordProgress(ctx, tx, e); err != nil {
			return err
		}
		if h == nil && !baseline {
			return nil
		} // Only baseline exclusions consume IDs without a registered handler.
		tag, err := tx.Exec(ctx, `insert into inbox(source,source_id) values($1,$2) on conflict do nothing`, string(e.Kind), e.SourceID)
		if err != nil || tag.RowsAffected() == 0 || baseline {
			return err
		}
		return h.Handle(ctx, tx, e)
	})
}

func (p *Poller) pollRepository(ctx context.Context, repo github.Repo) error {
	// Capture the dispatch floor before this round advances the pulls watermark.
	pullsSince, err := p.since(ctx, repo, "pulls")
	if err != nil {
		return err
	}
	var failures []error
	var window []int
	repositoryReadable := false
	streams := []struct {
		name string
		poll func(bool) error
	}{
		{"issues", func(full bool) error { return p.pollIssues(ctx, repo, full) }},
		{"labels", func(bool) error { return p.readStoredLabels(ctx, repo) }},
		{"dependencies", func(bool) error { return p.pollDependencies(ctx, repo) }},
		{"pulls", func(full bool) error {
			var err error
			window, err = p.pollPulls(ctx, repo, full, pullsSince)
			return err
		}},
		// Mirror PR branches before matching their conversation comments to claims.
		{"comments", func(full bool) error { return p.pollComments(ctx, repo, full) }},
	}
	for _, s := range streams {
		if err := p.stream(repo, s.name, s.poll); err != nil {
			failures = append(failures, err)
		} else if s.name == "issues" || s.name == "pulls" {
			repositoryReadable = true
		}
	}
	if err := p.pollReviews(ctx, repo, window, pullsSince, repositoryReadable); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func readSince(since time.Time, full bool) time.Time {
	if full {
		return time.Time{}
	}
	return since
}

func (p *Poller) pollIssues(ctx context.Context, repo github.Repo, full bool) error {
	since, err := p.since(ctx, repo, "issues")
	if err != nil {
		return err
	}
	issues, err := p.GitHub.ListIssuesSince(ctx, repo, readSince(since, full))
	if err != nil {
		return err
	} // no partial-page cursor advancement
	if err := p.mirrorIssues(ctx, repo, issues); err != nil {
		return err
	}
	var latest time.Time
	for _, is := range issues {
		latest = later(latest, is.UpdatedAt)
	}
	return p.saveCursor(ctx, repo, "issues", latest)
}

func (p *Poller) pollComments(ctx context.Context, repo github.Repo, full bool) error {
	since, err := p.since(ctx, repo, "comments")
	if err != nil {
		return err
	}
	started := time.Now().UTC()
	comments, err := p.GitHub.ListCommentsSince(ctx, repo, readSince(since, full))
	if err != nil {
		return err
	}
	// GitHub can repeat or reorder entries across pages. Deliver a deterministic order within
	// this reading; events that only become visible in a later round still arrive later.
	slices.SortFunc(comments, func(a, b github.Comment) int {
		if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	types, err := p.issueTypes(ctx, repo)
	if err != nil {
		return err
	}
	var latest time.Time
	if since.IsZero() {
		latest = started
	}
	for _, c := range comments {
		latest = later(latest, c.UpdatedAt)
		if !since.IsZero() && c.UpdatedAt.Before(since) {
			continue
		}
		if since.IsZero() {
			// Exclude every historical ID from commands, including comments that
			// are currently marked or cannot be classified. Progress below is
			// timestamped evidence and is safe to observe during the rebuild.
			if err := p.handle(ctx, Event{Kind: IssueComment, SourceID: fmt.Sprintf("%s:%d", repo, c.ID)}, true); err != nil {
				return err
			}
		}
		if strings.Contains(c.Body, "<!-- coordinator:") {
			continue
		}
		n := c.IssueNumber()
		isPR, known := types[n]
		if !known {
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
			isPR = is.IsPR
			types[n] = isPR
		}
		if isPR {
			// PR conversation is progress, but must never dispatch issue commands.
			if err := p.inTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return recordProgress(ctx, tx, Event{Kind: IssueComment, Repo: repo, Number: n, Comment: &c})
			}); err != nil {
				return err
			}
			if err := p.handle(ctx, Event{Kind: PullComment, SourceID: fmt.Sprintf("%s:%d", repo, c.ID),
				Repo: repo, Number: n, Comment: &c}, since.IsZero()); err != nil {
				return err
			}
			continue
		}
		if err := p.handle(ctx, Event{Kind: IssueComment, SourceID: fmt.Sprintf("%s:%d", repo, c.ID),
			Repo: repo, Number: n, Comment: &c}, since.IsZero()); err != nil {
			return err
		}
	}
	return p.saveCursor(ctx, repo, "comments", latest)
}

func (p *Poller) pollPulls(ctx context.Context, repo github.Repo, full bool, since time.Time) ([]int, error) {
	started := time.Now().UTC()
	pulls, err := p.GitHub.ListPullsUpdatedSince(ctx, repo, readSince(since, full))
	if err != nil {
		return nil, err
	}
	var latest time.Time
	if since.IsZero() {
		latest = started
	}
	var window []int
	for _, listed := range pulls {
		pr, err := p.GitHub.GetPull(ctx, repo, listed.Number)
		if github.IsGone(err) {
			if err := p.deleteIssue(ctx, repo, listed.Number); err != nil {
				return window, err
			}
			continue
		}
		if err != nil {
			return window, err
		}
		accepted, err := p.mirrorPull(ctx, repo, pr)
		if err != nil {
			return window, err
		}
		latest = later(latest, pr.UpdatedAt)
		// A rebuild's historical closed PRs need no review read. Open PRs are selected separately.
		if !since.IsZero() && !pr.UpdatedAt.Before(since) {
			window = append(window, pr.Number)
		}
		if !accepted || (!since.IsZero() && pr.UpdatedAt.Before(since)) {
			continue
		}
		kind := PullOpened
		if pr.MergedAt != nil {
			kind = PullMerged
		} else if pr.State == "closed" {
			kind = PullClosed
		}
		if err := p.handle(ctx, Event{Kind: kind, SourceID: fmt.Sprintf("%s:pr:%d:%s", repo, pr.Number, kind), Repo: repo, Number: pr.Number, Pull: &pr}, since.IsZero()); err != nil {
			return window, err
		}
	}
	return window, p.saveCursor(ctx, repo, "pulls", latest)
}

func (p *Poller) pollReviews(ctx context.Context, repo github.Repo, window []int, pullsSince time.Time, repositoryReadable bool) error {
	targets, err := p.reviewTargets(ctx, repo, window)
	if err != nil {
		return err
	}
	var failures []error
	for _, target := range targets {
		n := target.Number
		stream := "reviews:" + strconv.Itoa(n)
		revisionStream := "reviewed-pull:" + strconv.Itoa(n)
		err := p.stream(repo, stream, func(bool) error {
			// A null revision records pending work before the network read. A failed final read
			// survives cursor movement in the pulls stream and a process restart.
			if target.Pending {
				if err := p.markReviewPending(ctx, repo, revisionStream); err != nil {
					return err
				}
			}
			if err := p.pollPullReviews(ctx, repo, n, stream, pullsSince, repositoryReadable); err != nil {
				return err
			}
			if target.Closed {
				return p.saveCursor(ctx, repo, revisionStream, target.UpdatedAt)
			}
			return nil
		})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *Poller) pollPullReviews(ctx context.Context, repo github.Repo, n int, stream string, pullsSince time.Time, repositoryReadable bool) error {
	since, err := p.since(ctx, repo, stream)
	if err != nil {
		return err
	}
	if since.IsZero() && !pullsSince.IsZero() {
		// A new PR in an established repository is live work, not another baseline.
		// Keep its starting floor across failed reads and later pulls-window movement.
		since = pullsSince
		if err := p.saveCursor(ctx, repo, stream, since.Add(overlap)); err != nil {
			return err
		}
	}
	started := time.Now().UTC()
	reviews, err := p.GitHub.ListReviews(ctx, repo, n)
	if github.IsGone(err) && repositoryReadable {
		return p.deleteIssue(ctx, repo, n)
	}
	if err != nil {
		return err
	}
	slices.SortFunc(reviews, func(a, b github.Review) int {
		if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var latest time.Time
	if since.IsZero() {
		latest = started
	}
	for _, r := range reviews {
		latest = later(latest, r.UpdatedAt)
		if r.SubmittedAt.IsZero() || (!since.IsZero() && r.UpdatedAt.Before(since)) {
			continue
		}
		if err := p.handle(ctx, Event{Kind: PullReview, SourceID: fmt.Sprintf("%s:%d", repo, r.ID), Repo: repo, Number: n, Review: &r}, since.IsZero()); err != nil {
			return err
		}
	}
	return p.saveCursor(ctx, repo, stream, latest)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
