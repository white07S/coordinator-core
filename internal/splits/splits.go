// Package splits proposes how to split a size L issue: the coordinator asks
// the runner to draft sub-issues (a model drafts text only: Claude Code with no tools, as a Unix
// user of its own, never the owner); the
// draft is posted on the issue as a comment; the owner's /split-ok (internal/commands) approves
// it, and the sub-issues are then created through intake, each with the issue as its parent.
// Nothing is split without that approval.
package splits

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/leader"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/store"
)

// SubTask is one proposed sub-issue.
type SubTask struct {
	Title    string `json:"title"`
	Goal     string `json:"goal"`
	DoneWhen string `json:"done_when"`
	Size     string `json:"size"` // S or M
	Type     string `json:"type"` // feature, bug, chore
}

// Job is a draft the runner is asked for.
type Job struct {
	Repo    string `json:"repo"`
	Issue   int    `json:"issue"`
	Attempt int    `json:"attempt"` // which take this is (split_proposals.takes): only its own answer counts
	Title   string `json:"title"`
	Body    string `json:"body"`
}

// Report is the runner's answer: the draft, or why there is none.
type Report struct {
	Repo    string    `json:"repo"`
	Issue   int       `json:"issue"`
	Attempt int       `json:"attempt"`
	Tasks   []SubTask `json:"tasks,omitempty"`
	Error   string    `json:"error,omitempty"`
	// Unusable: Error is about the model's answer (no JSON, a failed Check), which spends an
	// attempt; otherwise the drafter could not run, which does not.
	Unusable bool `json:"unusable,omitempty"`
}

// ErrUnusable marks a proposer's error about the model's answer, not about running the drafter.
var ErrUnusable = errors.New("unusable answer")

// Check says whether a draft can be posted: 2 to 6 sub-issues, each titled, with a goal, a
// Done-when checkbox (intake's own rule), size S or M and a known type, none too long (the
// whole within what one comment and the runner's report hold).
func Check(tasks []SubTask) error {
	if len(tasks) < 2 || len(tasks) > 6 {
		return fmt.Errorf("%d sub-issues; 2 to 6 make a split", len(tasks))
	}
	for i, t := range tasks {
		if why := unsafeText(t.Title + "\n" + t.Goal + "\n" + t.DoneWhen + t.Size + t.Type); why != "" {
			return fmt.Errorf("sub-issue %d: %s", i+1, why)
		}
		switch {
		case strings.TrimSpace(t.Title) == "" || len(t.Title) > 120:
			return fmt.Errorf("sub-issue %d: a title of 1 to 120 characters", i+1)
		case strings.TrimSpace(t.Goal) == "" || len(t.Goal) > 1000:
			return fmt.Errorf("sub-issue %d: a goal of 1 to 1000 characters", i+1)
		case !intake.HasCheckbox(t.DoneWhen) || len(t.DoneWhen) > 2000:
			return fmt.Errorf("sub-issue %d: Done when needs a checkbox, within 2000 characters", i+1)
		case t.Size != "S" && t.Size != "M":
			return fmt.Errorf("sub-issue %d: size %q, want S or M", i+1, t.Size)
		case t.Type != "feature" && t.Type != "bug" && t.Type != "chore":
			return fmt.Errorf("sub-issue %d: type %q", i+1, t.Type)
		}
	}
	return nil
}

// unsafeText says why a model's text may not be posted ("" if it may): control characters (the
// database refuses a NUL), HTML comments (hidden from the owner who approves the draft, but read
// by the coordinator's own markers and by workers), and @mentions (they would notify people as
// the owner).
func unsafeText(s string) string {
	for _, r := range s {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return "a control character"
		}
	}
	switch {
	case strings.Contains(s, "<!--"):
		return "an HTML comment"
	case strings.Contains(s, "@"):
		return "an @mention"
	}
	return ""
}

// maxAttempts: a draft asked for this often without a usable answer fails (said on the issue).
const maxAttempts = 3

// Detect asks for a draft for each open issue of size L in Backlog or Todo that nobody holds and
// has none yet, in the write scope (a few a round). In the caller's transaction.
func Detect(ctx context.Context, tx pgx.Tx, board string) error {
	_, err := tx.Exec(ctx, `
		insert into split_proposals (repo, issue)
		select i.repo, i.number from issues i
		  join board_items b on b.board = $1 and b.repo = i.repo and b.number = i.number
		 where i.state = 'open' and not i.is_pr and b.fields->'Size'->>'Name' = 'L'
		   and b.fields->'Status'->>'Name' in ('Backlog', 'Todo')
		   and not ('who:human-only' = any(i.labels)) and not `+claims.HumanOnlySQL+`
		   and not exists (select 1 from claims c where c.repo = i.repo and c.issue = i.number and c.closed_at is null)
		   and not exists (select 1 from split_proposals p where p.repo = i.repo and p.issue = i.number)
		   -- made through intake with its sub-issues (intake requires them for L): split already
		   and not exists (select 1 from intake k where k.repo = i.repo and k.issue_number = i.number
		                    and jsonb_array_length(coalesce(k.task->'sub_issues', '[]'::jsonb)) > 0)
		   and `+store.WriteAllowedSQL("i.repo", "i.number")+`
		 order by i.number limit 3
		on conflict do nothing`, board)
	return err
}

// dueSQL is a draft that may be handed out: asked for, checked, attempts left, not taken or taken
// more than ten minutes ago without an answer, and the issue still one to split (as ineligible
// says: open, size L in Backlog or Todo, nobody on it, not human-only; $2 is the board key).
const dueSQL = `select p.repo, p.issue from split_proposals p
	  join issues i on i.repo = p.repo and i.number = p.issue
	  join board_items b on b.board = $2 and b.repo = i.repo and b.number = i.number
	 where p.state = 'requested' and p.checked and p.attempts < $1
	   and (p.taken_at is null or p.taken_at < now() - interval '10 minutes')
	   and i.state = 'open' and b.fields->'Size'->>'Name' = 'L' and b.fields->'Status'->>'Name' in ('Backlog', 'Todo')
	   and not ('who:human-only' = any(i.labels)) and not ` + claims.HumanOnlySQL + `
	   and not exists (select 1 from claims c where c.repo = i.repo and c.issue = i.number and c.closed_at is null)`

// Due says whether a draft could be handed out now (any board: Take checks its own).
func Due(ctx context.Context, tx pgx.Tx) (bool, error) {
	var due bool
	err := tx.QueryRow(ctx, `select exists (select 1 from split_proposals where state = 'requested' and checked and attempts < $1
		and (taken_at is null or taken_at < now() - interval '10 minutes'))`, maxAttempts).Scan(&due)
	return due, err
}

// Take hands out the drafts due (one a sync: each costs a model run). In the caller's transaction.
func Take(ctx context.Context, tx pgx.Tx, board string) ([]Job, error) {
	rows, err := tx.Query(ctx, `
		update split_proposals p set taken_at = now(), attempts = attempts + 1, takes = takes + 1
		  from issues i
		 where i.repo = p.repo and i.number = p.issue and (p.repo, p.issue) = (
		       `+dueSQL+`
		        order by p.created_at limit 1 for update of p skip locked)
		returning p.repo, p.issue, p.takes, i.title, i.body`, maxAttempts, board)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Job, error) {
		var j Job
		return j, r.Scan(&j.Repo, &j.Issue, &j.Attempt, &j.Title, &j.Body)
	})
}

// Record takes a runner's report: a usable draft is stored and posted on the issue; otherwise it
// is asked for again, or after the last attempt the proposal fails, said on the issue. In the
// caller's transaction.
func Record(ctx context.Context, tx pgx.Tx, board string, r Report, public func(repo string) bool) error {
	var attempts, takes int
	err := tx.QueryRow(ctx, `select attempts, takes from split_proposals where repo = $1 and issue = $2 and state = 'requested'
		for update`, r.Repo, r.Issue).Scan(&attempts, &takes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // already recorded
	}
	if err != nil {
		return err
	}
	if r.Attempt != takes {
		return nil // the answer to an earlier take (sent again after a lost reply): the current one decides
	}
	if r.Error != "" && !r.Unusable {
		// The runner or the drafter could not draft (not logged in, a timeout, sudo refused): no
		// fault of the issue, so no attempt is spent and nothing is said on it; it is taken again
		// after ten minutes. The status page and the log show the error.
		_, err := tx.Exec(ctx, `update split_proposals set attempts = greatest(attempts - 1, 0), taken_at = now(), error = $3
			 where repo = $1 and issue = $2`, r.Repo, r.Issue, clip("the drafter: "+r.Error))
		return err
	}
	if why, err := ineligible(ctx, tx, board, r.Repo, r.Issue); err != nil || why != "" {
		if err != nil {
			return err
		}
		// No longer one to split (closed, resized, claimed, human-only since): nothing is posted.
		_, err := tx.Exec(ctx, `update split_proposals set state = 'failed', error = $3 where repo = $1 and issue = $2`,
			r.Repo, r.Issue, clip(why))
		return err
	}
	var problem string
	if r.Error != "" {
		problem = "the answer: " + r.Error
	} else if err := Check(r.Tasks); err != nil {
		problem = "the draft: " + err.Error()
	}
	if problem != "" {
		if attempts < maxAttempts {
			_, err := tx.Exec(ctx, `update split_proposals set taken_at = null, error = $3 where repo = $1 and issue = $2`,
				r.Repo, r.Issue, clip(problem))
			return err
		}
		if _, err := tx.Exec(ctx, `update split_proposals set state = 'failed', error = $3 where repo = $1 and issue = $2`,
			r.Repo, r.Issue, clip(problem)); err != nil {
			return err
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: r.Repo, Issue: r.Issue, Key: fmt.Sprintf("split:%s#%d:failed", r.Repo, r.Issue),
			Payload: outbox.Comment{Body: noSplitComment(problem, public != nil && public(r.Repo))}})
	}
	tasks, _ := json.Marshal(r.Tasks)
	if _, err := tx.Exec(ctx, `update split_proposals set state = 'proposed', tasks = $3, error = null, proposed_at = now()
		 where repo = $1 and issue = $2`, r.Repo, r.Issue, string(tasks)); err != nil {
		return err
	}
	return outbox.Enqueue(ctx, tx, outbox.Write{Repo: r.Repo, Issue: r.Issue, Key: fmt.Sprintf("split:%s#%d:proposal", r.Repo, r.Issue),
		Payload: outbox.Comment{Body: proposalText(r.Tasks)}})
}

func proposalText(tasks []SubTask) string {
	var b strings.Builder
	b.WriteString("This issue is size L. A proposed split into sub-issues (drafted by a model; nothing is created yet):\n\n")
	for i, t := range tasks {
		fmt.Fprintf(&b, "%d. **%s** (%s, %s)\n   %s\n", i+1, t.Title, t.Size, t.Type, strings.ReplaceAll(strings.TrimSpace(t.Goal), "\n", " "))
		for _, l := range strings.Split(strings.TrimSpace(t.DoneWhen), "\n") {
			fmt.Fprintf(&b, "   %s\n", strings.TrimSpace(l))
		}
	}
	b.WriteString("\nSay `/split-ok` to create them, each in Backlog with this issue as its parent. To change the split, " +
		"edit this issue's text and split it by hand instead.")
	return b.String()
}

// Approve marks the issue's proposal approved (/split-ok); it says what it did. board is the
// board key of board_items (the issue's Size).
func Approve(ctx context.Context, tx pgx.Tx, board, repo string, issue int) (string, error) {
	var state string
	var n int
	err := tx.QueryRow(ctx, `select state, coalesce(jsonb_array_length(tasks), 0) from split_proposals
		 where repo = $1 and issue = $2 for update`, repo, issue).Scan(&state, &n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "`/split-ok`: there is no proposed split for this issue.", nil
	}
	if err != nil {
		return "", err
	}
	switch state {
	case "proposed":
		if why, err := ineligible(ctx, tx, board, repo, issue); err != nil || why != "" {
			if err != nil {
				return "", err
			}
			return "`/split-ok`: not now: " + why + ".", nil
		}
		in, err := inheritOf(ctx, tx, repo, issue)
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(in)
		_, err = tx.Exec(ctx, `update split_proposals set state = 'approved', approved_at = now(), inherit = $3
			 where repo = $1 and issue = $2`, repo, issue, string(b))
		return fmt.Sprintf("`/split-ok`: creating the %d sub-issues of the proposal.", n), err
	case "approved", "applied":
		return "`/split-ok`: the split is already approved.", nil
	case "requested":
		return "`/split-ok`: the split is still being drafted; say it again once the proposal is here.", nil
	}
	var why string
	if err := tx.QueryRow(ctx, `select coalesce(error, '') from split_proposals where repo = $1 and issue = $2`, repo, issue).Scan(&why); err != nil {
		return "", err
	}
	if why == "" {
		why = state
	}
	return "`/split-ok`: there is no split to approve for this issue (" + why + ").", nil
}

// Inherit is what the sub-issues take from their parent: its open blockers (so a part does
// not start before them), its Touches, Prefers and Layer.
type Inherit struct {
	BlockedBy string `json:"blocked_by"` // "none" or references (owner/repo#n, ...)
	Touches   string `json:"touches,omitempty"`
	Prefers   string `json:"prefers,omitempty"`
	Layer     string `json:"layer,omitempty"`
}

func inheritOf(ctx context.Context, tx pgx.Tx, repo string, issue int) (Inherit, error) {
	in := Inherit{BlockedBy: "none"}
	var body string
	var blockers, fromBody []string
	if err := tx.QueryRow(ctx, `select coalesce(i.body, ''),
		       coalesce((select array_agg(x.blocker_repo || '#' || x.blocker_issue order by x.blocker_repo, x.blocker_issue)
		                   from dependencies x left join issues bi on bi.repo = x.blocker_repo and bi.number = x.blocker_issue
		                  where x.repo = i.repo and x.issue = i.number
		                    -- open, or not known closed (a blocker the mirror does not hold)
		                    and coalesce(bi.state, case when x.blocker_state = 'closed' then 'closed' else 'open' end) = 'open'), '{}'),
		       -- and those its own text names (an issue made by hand has no links for them)
		       coalesce((select array_agg(o.brepo || '#' || o.bnum order by o.brepo, o.bnum) from (`+claims.OpenBodyBlockersSQL+`) o), '{}')
		  from issues i where i.repo = $1 and i.number = $2`, repo, issue).Scan(&body, &blockers, &fromBody); err != nil {
		return in, err
	}
	for _, b := range fromBody {
		if !slices.Contains(blockers, b) {
			blockers = append(blockers, b)
		}
	}
	if len(blockers) > 0 {
		in.BlockedBy = strings.Join(blockers, ", ")
	}
	in.Touches = strings.Join(claims.Touches(body), "\n")
	in.Prefers, in.Layer = section(body, "Prefers"), section(body, "Layer")
	return in, nil
}

// section is the form's answer under the last "### <name>" heading ("" when none or "_No response_").
func section(body, name string) string {
	var value string
	in := false
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "### "+name:
			in, value = true, ""
		case strings.HasPrefix(line, "### "):
			in = false
		case in && value == "" && line != "":
			value = line
		}
	}
	if value == "_No response_" {
		return ""
	}
	return value
}

// ineligible says why the issue is no longer one to split now ("" when it is): closed, no longer
// size L, held by someone, or human-only.
func ineligible(ctx context.Context, tx pgx.Tx, board, repo string, issue int) (string, error) {
	var open, human, claimed bool
	var size string
	err := tx.QueryRow(ctx, `select i.state = 'open', 'who:human-only' = any(i.labels) or `+claims.HumanOnlySQL+`,
		       exists (select 1 from claims c where c.repo = i.repo and c.issue = i.number and c.closed_at is null),
		       coalesce((select b.fields->'Size'->>'Name' from board_items b where b.board = $3 and b.repo = i.repo and b.number = i.number), '')
		  from issues i where i.repo = $1 and i.number = $2`, repo, issue, board).Scan(&open, &human, &claimed, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		return "the issue is not in the coordinator's mirror", nil
	}
	switch {
	case err != nil:
		return "", err
	case !open:
		return "the issue is closed", nil
	case size != "L":
		return "the issue is no longer size L", nil
	case claimed:
		return "someone holds the issue", nil
	case human:
		return "the issue is human-only", nil
	}
	return "", nil
}

// Creator is the leader part that creates the sub-issues of approved proposals through intake.
type Creator struct {
	Store  *store.Store
	Lease  *leader.Lease
	Intake interface {
		Submit(ctx context.Context, agent string, task intake.Task) (intake.Result, error)
	}
	Board string // board key of board_items
	// Public says whether a repository is public (nil: none is): a stopped split's comment there
	// carries no detail.
	Public func(repo string) bool
	// SubIssues reads an issue's sub-issues from GitHub (github.Client): one with some is split.
	SubIssues func(ctx context.Context, repo string, issue int) (int, error)
	Log       *slog.Logger
}

// Run detects L issues and creates approved splits every minute until ctx ends.
func (c *Creator) Run(ctx context.Context) error {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		if err := c.Round(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, leader.ErrNotLeader) {
			c.log().Warn("splits: round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Creator) guarded(ctx context.Context, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return c.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		if err := c.Lease.Guard(ctx, tx); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// Round asks for drafts of new L issues, then creates the sub-issues of approved proposals: each
// through intake.Submit with a request id derived from the proposal and its index (a retry, or
// another leader, gets the same issue back, never a second one).
func (c *Creator) Round(ctx context.Context) error {
	if err := c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error { return Detect(ctx, tx, c.Board) }); err != nil {
		return err
	}
	if err := c.checkNew(ctx); err != nil {
		return err
	}
	// A draft asked for three times without an answer (a lost runner): failed, said on the issue.
	if err := c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `update split_proposals set state = 'failed', error = 'no answer from the runner'
			 where state = 'requested' and attempts >= $1 and taken_at < now() - interval '10 minutes'
			 returning repo, issue`, maxAttempts)
		if err != nil {
			return err
		}
		type ri struct {
			repo  string
			issue int
		}
		failed, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ri, error) {
			var x ri
			return x, r.Scan(&x.repo, &x.issue)
		})
		if err != nil {
			return err
		}
		for _, f := range failed {
			if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: f.repo, Issue: f.issue, Key: fmt.Sprintf("split:%s#%d:failed", f.repo, f.issue),
				Payload: outbox.Comment{Body: "This issue is size L, but no split could be drafted (no answer). Split it by hand, or make it smaller."}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	type approved struct {
		repo    string
		issue   int
		tasks   []SubTask
		created []int
		inherit Inherit
	}
	var list []approved
	if err := c.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select repo, issue, tasks, created, coalesce(inherit, '{"blocked_by": "none"}')
			  from split_proposals where state = 'approved'`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (approved, error) {
			var a approved
			var tasks, created, inherit []byte
			if err := r.Scan(&a.repo, &a.issue, &tasks, &created, &inherit); err != nil {
				return a, err
			}
			if err := json.Unmarshal(inherit, &a.inherit); err != nil {
				return a, err
			}
			if err := json.Unmarshal(tasks, &a.tasks); err != nil {
				return a, err
			}
			return a, json.Unmarshal(created, &a.created)
		})
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		errs = append(errs, c.create(ctx, a.repo, a.issue, a.tasks, a.created, a.inherit))
	}
	return errors.Join(errs...)
}

// checkNew asks GitHub whether each newly detected issue has sub-issues already: one that has is
// split (made through intake, or by hand), and gets no draft, silently.
func (c *Creator) checkNew(ctx context.Context) error {
	type ri struct {
		repo  string
		issue int
	}
	var list []ri
	if err := c.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select repo, issue from split_proposals where state = 'requested' and not checked limit 10`)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ri, error) {
			var x ri
			return x, r.Scan(&x.repo, &x.issue)
		})
		return err
	}); err != nil {
		return err
	}
	for _, x := range list {
		n, err := c.SubIssues(ctx, x.repo, x.issue)
		if err != nil { // this issue waits for the next round; the others go on
			c.log().Warn("splits: could not read the sub-issues", "repo", x.repo, "issue", x.issue, "err", err)
			continue
		}
		if err := c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if n > 0 {
				_, err := tx.Exec(ctx, `update split_proposals set state = 'failed', error = 'already has sub-issues'
					 where repo = $1 and issue = $2 and state = 'requested'`, x.repo, x.issue)
				return err
			}
			_, err := tx.Exec(ctx, `update split_proposals set checked = true where repo = $1 and issue = $2`, x.repo, x.issue)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (c *Creator) create(ctx context.Context, repo string, issue int, tasks []SubTask, created []int, in Inherit) error {
	stop := func(why string) error {
		return c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `update split_proposals set state = 'failed', error = $3 where repo = $1 and issue = $2`,
				repo, issue, clip(why)); err != nil {
				return err
			}
			return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Key: fmt.Sprintf("split:%s#%d:stopped", repo, issue),
				Payload: outbox.Comment{Body: c.stoppedComment(repo, why, created)}})
		})
	}
	for i := len(created); i < len(tasks); i++ {
		// Still one to split, before each part (closed, resized, claimed or human-only since: stop).
		var why string
		if err := c.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
			why, err = ineligible(ctx, tx, c.Board, repo, issue)
			return err
		}); err != nil {
			return err
		}
		if why != "" {
			return stop(why)
		}
		t := tasks[i]
		res, err := c.Intake.Submit(ctx, intake.SplitAgent, intake.Task{
			RequestID: RequestID(repo, issue, i), Repository: repo, Title: t.Title, Goal: t.Goal,
			Context:  fmt.Sprintf("Part %d of %d of the split of #%d, approved by the owner (/split-ok).", i+1, len(tasks), issue),
			DoneWhen: t.DoneWhen, NotInScope: fmt.Sprintf("The other parts of #%d.", issue), BlockedBy: in.BlockedBy,
			Type: t.Type, Size: t.Size, Who: "agents may take it", Parent: fmt.Sprintf("#%d", issue), Status: "Backlog",
			Touches: in.Touches, Prefers: in.Prefers, Layer: in.Layer})
		if err != nil {
			return err
		}
		switch res.Status {
		case "created":
			created = append(created, res.Number)
			b, _ := json.Marshal(created)
			if err := c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `update split_proposals set created = $3 where repo = $1 and issue = $2`, repo, issue, string(b))
				return err
			}); err != nil {
				return err
			}
		case "accepted_pending":
			return nil // the same request id again next round
		default:
			// A refusal may pass (the write scope, the mirror catching up): tried again a few
			// rounds, then the split stops, said on the issue.
			var tries int
			if err := c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
				return tx.QueryRow(ctx, `update split_proposals set create_attempts = create_attempts + 1, error = $3
					 where repo = $1 and issue = $2 returning create_attempts`, repo, issue,
					clip(fmt.Sprintf("sub-issue %d: %s %s", i+1, res.Status, res.Reason))).Scan(&tries)
			}); err != nil {
				return err
			}
			if tries < maxAttempts {
				return nil
			}
			return stop(fmt.Sprintf("at sub-issue %d intake said %s (%s)", i+1, res.Status, res.Reason))
		}
	}
	return c.guarded(ctx, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `update split_proposals set state = 'applied', applied_at = now() where repo = $1 and issue = $2 and state = 'approved'`,
			repo, issue)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return outbox.Enqueue(ctx, tx, outbox.Write{Repo: repo, Issue: issue, Key: fmt.Sprintf("split:%s#%d:applied", repo, issue),
			Payload: outbox.Comment{Body: "Split as proposed: " + refs(created) + ", each in Backlog with this issue as its parent."}})
	})
}

// RequestID is a sub-issue's intake request id: a UUID from the proposal and the index.
func RequestID(repo string, issue, index int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("split:%s#%d:%d", repo, issue, index)))
	h[6] = (h[6] & 0x0f) | 0x50 // version 5 style
	h[8] = (h[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func refs(ns []int) string {
	if len(ns) == 0 {
		return "none"
	}
	var s []string
	for _, n := range ns {
		s = append(s, fmt.Sprintf("#%d", n))
	}
	return strings.Join(s, ", ")
}

func clip(s string) string {
	if len(s) > 300 {
		return strings.ToValidUTF8(s[:300], "") // never half a character: Postgres refuses it
	}
	return s
}

func (c *Creator) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// noSplitComment says no split could be drafted; why only outside a public repository (the
// drafter's error may name the deployment).
func noSplitComment(problem string, public bool) string {
	if public {
		return "This issue is size L, but no split could be drafted. Split it by hand, or make it smaller."
	}
	return "This issue is size L, but no split could be drafted (" + clip(problem) + "). Split it by hand, or make it smaller."
}

// stoppedComment says a split stopped; why only outside a public repository.
func (c *Creator) stoppedComment(repo, why string, created []int) string {
	if c.Public != nil && c.Public(repo) {
		return fmt.Sprintf("The split stopped. Created so far: %s.", refs(created))
	}
	return fmt.Sprintf("The split stopped: %s. Created so far: %s.", why, refs(created))
}
