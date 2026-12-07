// Package reconcile keeps labels and Status on GitHub in step with the coordinator's state, and
// turns the owner's edits in the browser into state changes, without the two ever ping-ponging
// (docs/DESIGN.md §1).
//
// Each round compares, for every field the coordinator owns or has written, the desired value
// with the mirror. Only a field that differs is looked at closely:
//
//	rule 0: a write of that field is still in the outbox: skip it, our write is on its way;
//	rule 1: its last change on GitHub is not later than our last confirmed write: lag; after the
//	        settle time, write the desired value again (a repair, a new generation);
//	rule 2: its last change is later than our confirmed write: someone else's edit, which wins:
//	        an open claim whose label or Status the owner changed is released. Only a change the
//	        timeline shows a person made is the owner's. A bot's, an app's or a board workflow's
//	        is written again, except In Review on a working claim, which its pull request
//	        explains. While the timeline does not show who made it, nothing is done.
//
// GitHub's timestamps are compared only with GitHub's (field_writes.written_at is the reply's
// Date header). Reads happen outside transactions; every change is one transaction that starts
// with the leader guard.
package reconcile

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// Reconciler runs the rounds, on the leader.
type Reconciler struct {
	Store  *store.Store
	GitHub *github.Client
	Leader *leader.Lease
	Board  board.IDs
	Claims *claims.Service
	// Repos are the watched repositories ("owner/name"), as the poller has them: reconcile looks
	// at nothing else.
	Repos []string
	Log   *slog.Logger
	// Settle is how long a difference that is our own lag may last before the write is repaired
	// (DESIGN §1: settle_timeout, default 10 min).
	Settle time.Duration
	// Lookback is how far back fields written for closed claims are still checked (default 7 days).
	Lookback time.Duration

	// conceded remembers differences already decided as the owner's, so that the same difference
	// is not read from GitHub every round; it is forgotten when the observed value or our write
	// changes, and on a restart (then read once more).
	mu       sync.Mutex
	conceded map[string]bool

	beforeDecide func() // tests: runs between the snapshot and the decisions
}

func concession(f *field) string {
	at := time.Time{}
	if f.written != nil {
		at = f.written.at
	}
	return fmt.Sprintf("%s#%d|%s|%s|%s|%d", f.repo, f.issue, f.name, f.observed, f.desired, at.Unix())
}

func (r *Reconciler) isConceded(f *field) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.conceded[concession(f)]
}

func (r *Reconciler) concede(f *field) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conceded == nil {
		r.conceded = map[string]bool{}
	}
	r.conceded[concession(f)] = true
}

func (r *Reconciler) settle() time.Duration {
	if r.Settle == 0 {
		return 10 * time.Minute
	}
	return r.Settle
}

func (r *Reconciler) lookback() time.Duration {
	if r.Lookback == 0 {
		return 7 * 24 * time.Hour
	}
	return r.Lookback
}

func (r *Reconciler) log() *slog.Logger {
	if r.Log == nil {
		return slog.Default()
	}
	return r.Log
}

// Run reconciles every interval until ctx ends; a failed round is logged and tried again.
func (r *Reconciler) Run(ctx context.Context, every time.Duration) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := r.Round(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.log().Warn("reconcile: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// field is one field of one issue the round looks at.
type field struct {
	repo   string
	issue  int
	nodeID string
	name   string // as the outbox names fields: "label:owner:claude", "board:Status"
	label  string // for a label field, the label
	// desired: for a label, the label (present) or "" (absent); for Status, the option name.
	desired string
	// observed: the same, from the mirror.
	observed string
	// statusAt is the Status value's updatedAt on GitHub (for a Status field).
	statusAt time.Time
	// claim is the open claim this field belongs to, if any.
	claim *openClaim
	// written is our last confirmed write of the field, if any.
	written *confirmed
	pending bool
	// others are the other `owner:*` labels on an open claim's issue (for the owner-label field).
	others []string
}

type openClaim struct {
	id, agent, state string
	openedAt         time.Time // database time
	settledFor       bool      // opened longer ago than the settle time
}

type confirmed struct {
	value      string
	at         time.Time // GitHub's clock: ordered only against GitHub's timestamps
	settledFor bool      // confirmed longer ago than the settle time, by the database's clock
}

// Round is one pass over every field the coordinator owns or wrote.
func (r *Reconciler) Round(ctx context.Context) error {
	fields, err := r.snapshot(ctx)
	if err != nil {
		return err
	}
	if r.beforeDecide != nil {
		r.beforeDecide()
	}
	var errs []error
	for i := range fields {
		f := &fields[i]
		if len(f.others) > 0 && !f.pending {
			// The owner put another owner label on a claimed issue: a reassignment, if it came
			// after our confirmed label write (DESIGN §1, two owner labels with a claim open).
			released, err := r.reassigned(ctx, f)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s#%d %s: %w", f.repo, f.issue, f.name, err))
			}
			if released {
				continue
			}
		}
		if f.desired == f.observed || f.pending || r.isConceded(f) {
			continue // in step, our write is on its way (rule 0), or already the owner's
		}
		if err := r.decide(ctx, f); err != nil {
			errs = append(errs, fmt.Errorf("%s#%d %s: %w", f.repo, f.issue, f.name, err))
		}
	}
	if err := r.recoverRound(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := r.twoOwners(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := r.blockedRound(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// decide applies rules 1 and 2 to a field that differs.
func (r *Reconciler) decide(ctx context.Context, f *field) error {
	last, err := r.lastChange(ctx, f)
	if err != nil {
		return err
	}
	switch {
	case f.written != nil && last.At.After(f.written.at):
		// Rule 2 first: changed on GitHub after our confirmed write: someone else's edit, even if
		// it happens to look like our old value (removed, then put back by the owner).
		return r.edited(ctx, f, last)
	case f.written != nil && f.observed == f.written.value:
		// GitHub shows exactly our last write and nothing changed since, but the state wants
		// another value and no write of it is queued (rule 0 passed): a write is missing. Send it.
		return r.repair(ctx, f, "our state moved on without a write")
	case f.written != nil:
		// Rule 1: the mirror is older than our write: lag. Repair it once it lasted the settle time.
		if f.written.settledFor {
			return r.repair(ctx, f, "lag past the settle time")
		}
		return nil
	case f.claim != nil:
		// No confirmed write of a field the claim did write (a lost record): never taken as the
		// owner's edit without evidence; repaired once the claim is older than the settle time.
		if f.claim.settledFor {
			return r.repair(ctx, f, "no confirmed write")
		}
		return nil
	}
	return nil // a field we never wrote and no claim wants: not ours
}

// reassigned releases the claim when one of the other owner labels was added after our last
// confirmed write of the claim's own label.
func (r *Reconciler) reassigned(ctx context.Context, f *field) (bool, error) {
	for _, other := range f.others {
		last, err := r.GitHub.LastLabelEdit(ctx, github.Repo(f.repo), f.issue, other)
		if err != nil {
			return false, err
		}
		// Positive evidence: put on after our confirmed write. Or no evidence either way (our
		// write unconfirmed, or the same second) for longer than the settle time: the coordinator
		// never writes another owner label on a claimed issue, so it is the owner's, and the
		// claim does not keep an issue with two owners.
		if !last.ByPerson() {
			continue // an app's label, or nobody's known, is not the owner's assignment
		}
		evidence := f.written != nil && last.At.After(f.written.at)
		lasting := f.claim.settledFor && (f.written == nil || f.written.settledFor)
		if evidence || lasting {
			return true, r.release(ctx, f, "assigned it to "+other)
		}
	}
	return false, nil
}

// lastChange is when the field last changed on GitHub (GitHub's clock), and for a label by whom.
func (r *Reconciler) lastChange(ctx context.Context, f *field) (github.Change, error) {
	if f.label != "" {
		return r.GitHub.LastLabelEdit(ctx, github.Repo(f.repo), f.issue, f.label)
	}
	return github.Change{At: f.statusAt}, nil
}

// edited turns the owner's edit into a state change: an open claim whose label or Status the
// owner changed is released and its session ended; the owner's values stand. A field of a claim
// that has ended already is the owner's now: nothing to do. A bot's or a workflow's change is
// nobody's edit, and one whose author is not known yet waits for the timeline.
func (r *Reconciler) edited(ctx context.Context, f *field, by github.Change) error {
	if f.claim == nil {
		r.concede(f) // a closed claim's field the owner changed: theirs now
		return nil
	}
	what := "removed the owner:" + f.claim.agent + " label"
	if f.name == "board:Status" {
		what = "moved its Status to " + orNone(f.observed)
		// The board value does not say who set it: the issue's timeline does.
		changes, err := r.GitHub.StatusChanges(ctx, github.Repo(f.repo), f.issue, r.Board.ProjectID)
		if err != nil {
			return err
		}
		by = github.Change{}
		for _, c := range changes {
			if c.Status == f.observed && !c.At.Before(f.written.at) {
				by = c
			}
		}
		// Opening the claim's pull request moves the Status before the claim is seen in review:
		// only a person's move there counts.
		if f.observed == "In Review" && f.claim.state == "working" && by.ByMachine() {
			r.concede(f)
			return nil
		}
	}
	switch {
	case by.ByMachine():
		return r.repair(ctx, f, "changed by a bot or a board workflow")
	case !by.ByPerson():
		r.log().Info("reconcile: the timeline does not show who changed a field", "repo", f.repo, "issue", f.issue,
			"claim", f.claim.id, "field", f.name, "observed", f.observed)
		return nil
	}
	return r.release(ctx, f, what)
}

// release closes the claim of f because of the owner's edit, described by what. The owner's
// values stand. On a reassignment (what starts with "assigned it to"), the agent's own label is
// also taken off: it is the coordinator's, and it contradicts the owner's assignment.
func (r *Reconciler) release(ctx context.Context, f *field, what string) error {
	r.log().Info("reconcile: the owner's edit releases a claim", "repo", f.repo, "issue", f.issue,
		"claim", f.claim.id, "field", f.name, "edit", what)
	return r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		if ok, err := r.unchanged(ctx, tx, f); err != nil || !ok {
			return err // something moved since the snapshot: decide again next round
		}
		// The owner's values stand: the claim ends without giving anything back on GitHub.
		err := r.Claims.CloseForOwnerEdit(ctx, tx, f.claim.id,
			r.releasedComment(f, what))
		if errors.Is(err, claims.ErrReleased) {
			return nil // closed meanwhile
		}
		if err != nil || !strings.HasPrefix(what, "assigned it to") {
			return err
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: f.repo, Issue: f.issue,
			Payload: outbox.Label{Name: r.Claims.OwnerLabel(f.repo, f.claim.agent), Present: false}})
	})
}

// unchanged re-reads, under the claim's row lock and then the issue's lock (the order claims uses),
// everything a decision about f rests on, and reports whether it is still as in the snapshot: the
// claim open and in the same state (or, for a closed claim's field, no claim opened since), no
// write of the field queued, the same confirmed write.
func (r *Reconciler) unchanged(ctx context.Context, tx pgx.Tx, f *field) (bool, error) {
	if f.claim != nil {
		var state string
		var open bool
		err := tx.QueryRow(ctx, `select state, closed_at is null from claims where id = $1::uuid for update`, f.claim.id).Scan(&state, &open)
		if err != nil || !open || state != f.claim.state {
			return false, ignoreNoRows(err)
		}
	} else {
		var opened bool
		if err := tx.QueryRow(ctx, `select exists (select 1 from claims where repo = $1 and issue = $2 and closed_at is null)`,
			f.repo, f.issue).Scan(&opened); err != nil || opened {
			return false, err
		}
	}
	if err := lockIssue(ctx, tx, f.repo, f.issue); err != nil {
		return false, err
	}
	return fieldUnchanged(ctx, tx, f.repo, f.issue, f.name, f.written)
}

// lockIssue takes the issue's outbox lock (the one Enqueue takes) for the rest of the transaction.
func lockIssue(ctx context.Context, tx pgx.Tx, repo string, issue int) error {
	if _, err := tx.Exec(ctx, `insert into issue_state (repo, issue) values ($1, $2) on conflict do nothing`, repo, issue); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `select 1 from issue_state where repo = $1 and issue = $2 for update`, repo, issue)
	return err
}

// fieldUnchanged: no write of the field is queued, and its confirmed write is the one seen before.
func fieldUnchanged(ctx context.Context, tx pgx.Tx, repo string, issue int, name string, seen *confirmed) (bool, error) {
	var queued bool
	if err := tx.QueryRow(ctx, `select exists (select 1 from outbox where order_key = $1 and field = $2
		and deployment is not distinct from nullif(current_setting('coordinator.deployment', true), '')
		and (state in ('pending', 'inflight') or (state = 'held' and not `+store.WriteAllowedSQL("(outbox.payload->>'repo')", "(outbox.payload->>'issue')::int")+`)))`, fmt.Sprintf("%s#%d", repo, issue), name).Scan(&queued); err != nil || queued {
		return false, err
	}
	var value string
	var at time.Time
	err := tx.QueryRow(ctx, `select written_value, written_at from field_writes where repo = $1 and issue = $2 and field = $3`,
		repo, issue, name).Scan(&value, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return seen == nil, nil
	case err != nil:
		return false, err
	}
	return seen != nil && seen.value == value && seen.at.Equal(at), nil
}

func ignoreNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// repair writes the desired value again: a new row of the field (a new generation).
func (r *Reconciler) repair(ctx context.Context, f *field, why string) error {
	w, err := r.write(f)
	if err != nil {
		return err
	}
	r.log().Info("reconcile: repairing a field", "repo", f.repo, "issue", f.issue, "field", f.name,
		"desired", f.desired, "observed", f.observed, "why", why)
	return r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		// The desired value rests on the claim's state and the field's writes: if any of them
		// moved since the snapshot (a release, a newer write queued), this repair is stale.
		if ok, err := r.unchanged(ctx, tx, f); err != nil || !ok {
			return err
		}
		return outbox.Enqueue(ctx, tx, w)
	})
}

func (r *Reconciler) write(f *field) (outbox.Write, error) {
	if f.label != "" {
		return outbox.Write{Repo: f.repo, Issue: f.issue, Payload: outbox.Label{Name: f.label, Present: f.desired != ""}}, nil
	}
	opt, err := r.Board.Status.Option(f.desired)
	if err != nil {
		return outbox.Write{}, err
	}
	return outbox.Write{Repo: f.repo, Issue: f.issue, Payload: outbox.BoardField{Project: r.Board.ProjectID,
		ContentID: f.nodeID, FieldID: r.Board.Status.ID, FieldName: "Status", OptionID: opt, OptionName: f.desired}}, nil
}

func (r *Reconciler) boardKey() string { return fmt.Sprintf("%s/%d", r.Board.Login, r.Board.Number) }

// snapshot reads, in one read-only transaction, the fields to compare:
//   - for every open claim: its agent's owner label (present) and Status (In Progress while
//     working, In Review in review);
//   - for claims the coordinator closed within the lookback, whose issue has no open claim: the
//     agent's owner label (absent) and Status (Todo), but only where we wrote them;
//
// with the mirror's values, our confirmed writes and the writes still queued.
func (r *Reconciler) snapshot(ctx context.Context) ([]field, error) {
	var out []field
	err := r.Store.InTx(ctx, pgx.RepeatableRead, func(ctx context.Context, tx pgx.Tx) error {
		out = out[:0]
		// Only the leader reconciles: a stale instance stops here, before any GitHub read.
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			with wanted as (
			  select c.repo, c.issue, c.id::text as claim_id, c.agent, c.state, c.opened_at,
			         c.opened_at < now() - make_interval(secs => $2) as settled, true as open, ''::text as close_reason
			    from claims c where c.closed_at is null and c.repo = any($4)
			  union all
			  select * from (
			    -- each issue's latest closed claim, then only if the coordinator closed it (an
			    -- owner-edit close leaves the fields the owner's)
			    select distinct on (c.repo, c.issue) c.repo, c.issue, c.id::text, c.agent, c.state, c.opened_at,
			           false as settled, false as open, c.close_reason
			      from claims c
			     where c.closed_at > now() - make_interval(secs => $3) and c.repo = any($4)
			       and not exists (select 1 from claims o where o.repo = c.repo and o.issue = c.issue and o.closed_at is null)
			     order by c.repo, c.issue, c.closed_at desc) latest
			   where latest.close_reason in ('released', 'expired', 'dead', 'stalled', 'session-ended')
			)
			select w.repo, w.issue, w.claim_id, w.agent, w.state, w.opened_at, w.settled, w.open,
			       i.node_id, i.labels, b.item_id is not null,
			       coalesce(b.fields->'Status'->>'Name', ''),
			       coalesce((b.fields->'Status'->>'UpdatedAt')::timestamptz, 'epoch'::timestamptz)
			  from wanted w
			  join issues i on i.repo = w.repo and i.number = w.issue and i.state = 'open'
			  left join board_items b on b.board = $1 and b.repo = w.repo and b.number = w.issue`,
			r.boardKey(), r.settle().Seconds(), r.lookback().Seconds(), r.Repos)
		if err != nil {
			return err
		}
		type row struct {
			repo, claimID, agent, state, nodeID, status string
			issue                                       int
			openedAt, statusAt                          time.Time
			settled, open, onBoard                      bool
			labels                                      []string
		}
		got, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (row, error) {
			var x row
			return x, cr.Scan(&x.repo, &x.issue, &x.claimID, &x.agent, &x.state, &x.openedAt, &x.settled, &x.open,
				&x.nodeID, &x.labels, &x.onBoard, &x.status, &x.statusAt)
		})
		if err != nil {
			return err
		}
		for _, x := range got {
			label := r.Claims.OwnerLabel(x.repo, x.agent)
			var c *openClaim
			wantLabel, wantStatus := "", "Todo"
			if x.open {
				c = &openClaim{id: x.claimID, agent: x.agent, state: x.state, openedAt: x.openedAt, settledFor: x.settled}
				wantLabel, wantStatus = label, "In Progress"
				if x.state == "review" {
					wantStatus = "In Review"
				}
			}
			observedLabel := ""
			if slices.Contains(x.labels, label) {
				observedLabel = label
			}
			var others []string
			if x.open {
				for _, l := range x.labels {
					// The agent's own label on its public claim is not another owner: the claim takes it
					// off (an /assign label), and until that is delivered and mirrored it is still there.
					// Nor is the neutral label of public claims anyone's.
					if strings.HasPrefix(l, "owner:") && l != label && l != "owner:"+x.agent && l != r.Claims.NeutralLabel() {
						others = append(others, l)
					}
				}
			}
			out = append(out, field{repo: x.repo, issue: x.issue, nodeID: x.nodeID, name: "label:" + label, label: label,
				desired: wantLabel, observed: observedLabel, claim: c, others: others})
			// Status only for an issue on the board (a repair would put a removed item back), and
			// never Done: that is GitHub's automation closing the issue, not the owner's edit.
			if x.onBoard && x.status != "Done" {
				out = append(out, field{repo: x.repo, issue: x.issue, nodeID: x.nodeID, name: "board:Status",
					desired: wantStatus, observed: x.status, statusAt: x.statusAt, claim: c})
			}
		}
		for i := range out {
			f := &out[i]
			var w confirmed
			err := tx.QueryRow(ctx, `select written_value, written_at, confirmed_at < now() - make_interval(secs => $4)
				from field_writes where repo = $1 and issue = $2 and field = $3`, f.repo, f.issue, f.name, r.settle().Seconds()).
				Scan(&w.value, &w.at, &w.settledFor)
			switch {
			case err == nil:
				f.written = &w
			case !errors.Is(err, pgx.ErrNoRows):
				return err
			}
			if err := tx.QueryRow(ctx, `select exists (select 1 from outbox where order_key = $1 and field = $2
				and deployment is not distinct from nullif(current_setting('coordinator.deployment', true), '')
		and (state in ('pending', 'inflight') or (state = 'held' and not `+store.WriteAllowedSQL("(outbox.payload->>'repo')", "(outbox.payload->>'issue')::int")+`)))`, fmt.Sprintf("%s#%d", f.repo, f.issue), f.name).Scan(&f.pending); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// A closed claim's fields are checked only where we wrote them: otherwise they are the owner's.
	return slices.DeleteFunc(out, func(f field) bool { return f.claim == nil && f.written == nil }), nil
}

// lost is a claim that may have been released by mistake, with what GitHub last confirmed of the
// coordinator's writes for it.
type lost struct {
	claimID, agent    string
	pull              claims.Pull
	labels            []string
	statusAt, ownerAt time.Time // GitHub's clock
}

// recoverRound reopens a claim that was released as the owner's edit although only a bot or a board
// workflow had moved its Status: it was working, its branch has an open pull request, and its owner
// label is still the only one. The pull request being open bounds this, not the release's age.
func (r *Reconciler) recoverRound(ctx context.Context) error {
	var found []lost
	err := r.Store.InTx(ctx, pgx.RepeatableRead, func(ctx context.Context, tx pgx.Tx) error {
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			select c.id::text, c.agent, c.repo, c.issue, p.number, c.branch, i.labels, w.written_at
			  from claims c
			  join issues i on i.repo = c.repo and i.number = c.issue and i.state = 'open'
			  join board_items b on b.board = $1 and b.repo = c.repo and b.number = c.issue
			   and b.fields->'Status'->>'Name' = 'In Review'
			  join pull_requests p on p.repo = c.repo and p.head_ref = c.branch and p.state = 'open'
			   and lower(p.head_repo) = lower(c.repo)
			  join field_writes w on w.repo = c.repo and w.issue = c.issue and w.field = 'board:Status'
			 where c.close_reason = 'owner-edit' and c.state = 'working' and c.repo = any($2)
			   and not exists (select 1 from claims o where o.repo = c.repo and o.issue = c.issue
			                      and (o.closed_at is null or o.opened_at > c.opened_at))`,
			r.boardKey(), r.Repos)
		if err != nil {
			return err
		}
		all, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (lost, error) {
			var x lost
			return x, cr.Scan(&x.claimID, &x.agent, &x.pull.Repo, &x.pull.Issue, &x.pull.Number, &x.pull.Branch,
				&x.labels, &x.statusAt)
		})
		if err != nil {
			return err
		}
		found = found[:0]
		for _, x := range all {
			label := r.Claims.OwnerLabel(x.pull.Repo, x.agent)
			if !slices.Contains(x.labels, label) || slices.ContainsFunc(x.labels, func(l string) bool {
				return strings.HasPrefix(l, "owner:") && l != label && l != r.Claims.NeutralLabel()
			}) {
				continue // the owner took the label off or assigned it: that release stands
			}
			err := tx.QueryRow(ctx, `select written_at from field_writes where repo = $1 and issue = $2 and field = $3`,
				x.pull.Repo, x.pull.Issue, "label:"+label).Scan(&x.ownerAt)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			found = append(found, x)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range found {
		mistaken, err := r.releasedByMistake(ctx, x)
		if err != nil || !mistaken {
			errs = append(errs, err)
			continue
		}
		x.pull.HeadRepo, x.pull.Cause = x.pull.Repo, "recover:"+x.claimID
		errs = append(errs, r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := r.Leader.Guard(ctx, tx); err != nil {
				return err
			}
			return r.Claims.Reopen(ctx, tx, x.claimID, x.pull)
		}))
	}
	return errors.Join(errs...)
}

// releasedByMistake reads the issue's timeline: since the coordinator's own writes, no person put
// the owner label on or off, every Status change was a bot's or a workflow's, and the last one set
// In Review. A person's move (to Backlog, say) therefore stands, whatever an automation does later.
func (r *Reconciler) releasedByMistake(ctx context.Context, x lost) (bool, error) {
	repo := github.Repo(x.pull.Repo)
	label, err := r.GitHub.LastLabelEdit(ctx, repo, x.pull.Issue, r.Claims.OwnerLabel(x.pull.Repo, x.agent))
	if err != nil || (label.At.After(x.ownerAt) && !label.ByMachine()) {
		return false, err
	}
	changes, err := r.GitHub.StatusChanges(ctx, repo, x.pull.Issue, r.Board.ProjectID)
	if err != nil {
		return false, err
	}
	last := ""
	for _, c := range changes {
		if !c.At.After(x.statusAt) {
			continue
		}
		if !c.ByMachine() {
			return false, nil
		}
		last = c.Status
	}
	return last == "In Review", nil
}

// twoOwners comments, once per set of labels, on an unclaimed open issue with more than one
// `owner:*` label: nothing is assigned until the owner keeps one (DESIGN §1).
func (r *Reconciler) twoOwners(ctx context.Context) error {
	return r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			select i.repo, i.number, array(select l from unnest(i.labels) l where l like 'owner:%' and l <> $2 order by l)
			  from issues i
			 where i.state = 'open' and not i.is_pr and i.repo = any($1)
			   -- the neutral label of public claims ($2) is nobody's
			   and (select count(*) from unnest(i.labels) l where l like 'owner:%' and l <> $2) > 1
			   and not exists (select 1 from claims c where c.repo = i.repo and c.issue = i.number and c.closed_at is null)`, r.Repos, r.Claims.NeutralLabel())
		if err != nil {
			return err
		}
		type two struct {
			repo   string
			issue  int
			owners []string
		}
		found, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (two, error) {
			var x two
			return x, cr.Scan(&x.repo, &x.issue, &x.owners)
		})
		if err != nil {
			return err
		}
		for _, x := range found {
			key := fmt.Sprintf("reconcile:owners:%s#%d:%s", x.repo, x.issue, strings.Join(x.owners, ","))
			if r.Claims.IsPublic(x.repo) {
				// The key is a hidden marker on the comment: the same set of owners, without their names.
				sum := sha256.Sum256([]byte(strings.Join(x.owners, ",")))
				key = fmt.Sprintf("reconcile:owners:%s#%d:%x", x.repo, x.issue, sum[:8])
			}
			if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: x.repo, Issue: x.issue, Key: key, Payload: outbox.Comment{
				Body: r.ownersComment(x.repo, x.owners),
			}}); err != nil {
				return err
			}
		}
		return nil
	})
}

// blockedIssue is an open issue whose `blocked` label differs from its links.
type blockedIssue struct {
	repo         string
	issue        int
	labelled     bool     // the mirror shows `blocked`
	openBlockers []string // "owner/repo#n" of each blocker not known to be closed
	anyBlocker   bool     // by link or by text, open or closed (claims.IssueBlockersSQL)
	written      *confirmed
	pending      bool
}

// blockedRound keeps `blocked` in step with the "Blocked by" links, whose truth is GitHub's
// (DESIGN §1). The sweep owns the other direction on a blocker's closure, with its
// "Unblocked by" comment; reconcile takes the two cases it leaves:
//   - an open (or unknown) blocker and no label: the label is added; if someone removed it, one
//     comment per set of open blockers says why it came back;
//   - no blocker at all, by link or text, and the label ours (the coordinator wrote it, intake included, and nobody put
//     it on again since): removed. A `blocked` the owner put on by hand without a blocker stays.
func (r *Reconciler) blockedRound(ctx context.Context) error {
	var issues []blockedIssue
	err := r.Store.InTx(ctx, pgx.RepeatableRead, func(ctx context.Context, tx pgx.Tx) error {
		issues = issues[:0]
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		// Only the issues whose label differs from their links, found by the database.
		rows, err := tx.Query(ctx, blockedQuery+` and x.repo = any($1)`, r.Repos)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, scanBlocked)
		if err != nil {
			return err
		}
		for _, b := range found {
			if err := readFieldState(ctx, tx, b.repo, b.issue, r.settle(), &b); err != nil {
				return err
			}
			issues = append(issues, b)
		}
		return nil
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range issues {
		if b.pending {
			continue // rule 0
		}
		if err := r.blocked(ctx, b); err != nil {
			errs = append(errs, fmt.Errorf("%s#%d blocked: %w", b.repo, b.issue, err))
		}
	}
	return errors.Join(errs...)
}

// blockedQuery selects open issues with their `blocked` label, open (or unknown) linked blockers
// and whether they have any blocker, keeping those with an open link and no label, or the label and
// no blocker. Issues whose blockers are all closed are the sweep's; one that only the text names
// holds the label but does not add it.
const blockedQuery = `
	select * from (
	  select i.repo, i.number, 'blocked' = any(i.labels) as labelled,
	         array(select d.blocker_repo || '#' || d.blocker_issue
	                 from dependencies d
	                 left join issues b on b.repo = d.blocker_repo and b.number = d.blocker_issue
	                where d.repo = i.repo and d.issue = i.number
	                  and coalesce(b.state, d.blocker_state) <> 'closed'
	                order by 1) as open_blockers,
	         exists (` + claims.IssueBlockersSQL + `) as any_blocker
	    from issues i
	   where i.state = 'open' and not i.is_pr
	) x
	 where ((cardinality(open_blockers) > 0 and not labelled)
	    or (not any_blocker and labelled))`

func scanBlocked(cr pgx.CollectableRow) (blockedIssue, error) {
	var b blockedIssue
	return b, cr.Scan(&b.repo, &b.issue, &b.labelled, &b.openBlockers, &b.anyBlocker)
}

func readFieldState(ctx context.Context, tx pgx.Tx, repo string, issue int, settle time.Duration, b *blockedIssue) error {
	var w confirmed
	err := tx.QueryRow(ctx, `select written_value, written_at, confirmed_at < now() - make_interval(secs => $4)
		from field_writes where repo = $1 and issue = $2 and field = $3`, repo, issue, "label:blocked", settle.Seconds()).
		Scan(&w.value, &w.at, &w.settledFor)
	switch {
	case err == nil:
		b.written = &w
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	return tx.QueryRow(ctx, `select exists (select 1 from outbox where order_key = $1 and field = 'label:blocked'
		and deployment is not distinct from nullif(current_setting('coordinator.deployment', true), '')
		and (state in ('pending', 'inflight') or (state = 'held' and not `+store.WriteAllowedSQL("(outbox.payload->>'repo')", "(outbox.payload->>'issue')::int")+`)))`, fmt.Sprintf("%s#%d", repo, issue)).Scan(&b.pending)
}

func (r *Reconciler) blocked(ctx context.Context, b blockedIssue) error {
	want := len(b.openBlockers) > 0
	if !want && (b.written == nil || b.written.value != "blocked") {
		return nil // no blocker, and the label is not ours: the owner's
	}
	last, err := r.GitHub.LastLabelEdit(ctx, github.Repo(b.repo), b.issue, "blocked")
	if err != nil {
		return err
	}
	if !want && last.At.After(b.written.at) {
		return nil // put on again after our write: the owner's now, even without a blocker
	}
	// Lag: the mirror does not show our last write yet. (A label that is exactly ours, but no
	// longer wanted because the links changed, is not lag: it is simply to be changed.)
	observed := ""
	if b.labelled {
		observed = "blocked"
	}
	lag := b.written != nil && observed != b.written.value && !last.At.After(b.written.at)
	if lag && !b.written.settledFor {
		return nil // our own write, not yet visible: wait (rule 1)
	}
	writes := []outbox.Write{{Repo: b.repo, Issue: b.issue, Payload: outbox.Label{Name: "blocked", Present: want}}}
	if want && b.written != nil && b.written.value == "blocked" && last.At.After(b.written.at) {
		// Someone took our `blocked` off while a blocker is open: put it back, and say why, once
		// per set of open blockers (the owner's action is not repeated, so this ends here). A
		// removal that was our own (the sweep's, or ours when the links changed) gets no comment.
		key := fmt.Sprintf("reconcile:blocked:%s#%d:%s", b.repo, b.issue, strings.Join(b.openBlockers, ","))
		writes = append(writes, outbox.Write{Repo: b.repo, Issue: b.issue, Key: key, Payload: outbox.Comment{
			Body: fmt.Sprintf("`blocked` is back: still blocked by %s. To unblock it, remove the \"Blocked by\" link.",
				strings.Join(b.openBlockers, ", ")),
		}})
	}
	return r.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := r.Leader.Guard(ctx, tx); err != nil {
			return err
		}
		// Re-read under the issue's lock what the decision rests on: the links and the label in
		// the mirror (the sweep may have removed the label on a closure meanwhile), and the
		// field's queued and confirmed writes. Anything moved: decide again next round.
		if err := lockIssue(ctx, tx, b.repo, b.issue); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, blockedQuery+` and x.repo = $1 and x.number = $2`, b.repo, b.issue)
		if err != nil {
			return err
		}
		now, err := pgx.CollectRows(rows, scanBlocked)
		if err != nil {
			return err
		}
		if len(now) != 1 || now[0].labelled != b.labelled || !slices.Equal(now[0].openBlockers, b.openBlockers) {
			return nil
		}
		if ok, err := fieldUnchanged(ctx, tx, b.repo, b.issue, "label:blocked", b.written); err != nil || !ok {
			return err
		}
		r.log().Info("reconcile: blocked follows the links", "repo", b.repo, "issue", b.issue, "present", want,
			"open_blockers", b.openBlockers)
		return outbox.Enqueue(ctx, tx, writes...)
	})
}

// releasedComment says the owner's edit ended a claim; in a public repository without the agents'
// names (what may name them: "removed the owner:<agent> label", "assigned it to owner:<agent>").
func (r *Reconciler) releasedComment(f *field, what string) string {
	if r.Claims.IsPublic(f.repo) {
		return "Released: the owner changed the issue's owner or Status; the claim ended."
	}
	return fmt.Sprintf("Released: the owner %s; the claim of %s ended.", what, f.claim.agent)
}

// ownersComment says an issue has more than one owner label.
func (r *Reconciler) ownersComment(repo string, owners []string) string {
	if r.Claims.IsPublic(repo) {
		return "This issue has more than one owner label: nobody takes it until one of them is left."
	}
	return fmt.Sprintf("This issue has %s: nobody takes it until one of them is left.", strings.Join(owners, " and "))
}
