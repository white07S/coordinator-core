package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/board"
	"github.com/white07S/coordinator-core/internal/claims"
	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/outbox"
	"github.com/white07S/coordinator-core/internal/requests"
	"github.com/white07S/coordinator-core/internal/store"
)

// Service owns intake policy. Configuration is fixed for its lifetime.
// Only parent preflight reads GitHub, outside transactions.
type Service struct {
	Store  *store.Store
	GitHub *github.Client
	// Public says whether a repository is public (nil: none is): the follow-up comments there
	// carry no refusal detail and no link to where the owner approved.
	Public            func(repo string) bool
	beforeAdvanceLock func() // tests: overlap scans before their locked recheck
	Repositories      []string
	Board             board.IDs
	// Wait bounds the response's wait for creation, after acceptance commits. Zero returns pending.
	Wait time.Duration
	// PendingBlockerTimeout bounds unresolved request links from task acceptance.
	PendingBlockerTimeout time.Duration
	// Duplicates are the similarity thresholds; zero means DefaultDuplicates.
	Duplicates Duplicates
	Log        *slog.Logger
	// ReadyAgents are the agents that may pass a task's ready, the owner's approval for Todo
	// a maintainer's and a maintainer's identities; nobody else (workers included).
	ReadyAgents []string

	beforeDuplicateCheck func() // tests: runs under graph_lock, before the duplicate check
}

// New checks configuration before any task can be accepted.
func New(s *store.Store, repositories []string, ids board.IDs) (*Service, error) {
	if ids.ProjectID == "" {
		return nil, errors.New("intake: board project_id is required")
	}
	for _, repo := range repositories {
		if p := ids.Projects[repo]; p != "" {
			if _, err := ids.Project.Option(p); err != nil {
				return nil, fmt.Errorf("intake: %s's Project %q (from the repositories file) is not an option of the board's Project field: %w", repo, p, err)
			}
		}
	}
	for _, f := range []struct {
		field board.Field
		names []string
	}{
		{ids.Project, []string{ids.ProjectName}}, {ids.Status, []string{"Backlog", "Todo"}}, {ids.Size, []string{"S", "M", "L"}},
	} {
		if f.field.ID == "" {
			return nil, errors.New("intake: Project, Status and Size field ids are required")
		}
		for _, name := range f.names {
			if name == "" {
				return nil, errors.New("intake: project_name is required")
			}
			if _, err := f.field.Option(name); err != nil {
				return nil, err
			}
		}
	}
	return &Service{Store: s, Repositories: slices.Clone(repositories), Board: ids, Wait: 2 * time.Second,
		PendingBlockerTimeout: 24 * time.Hour, Duplicates: DefaultDuplicates}, nil
}

// Result is persisted in requests, including field-only refusals. Accepted results advance
// to created or failed; the original task never executes twice.
type Result struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"` // refused, accepted_pending, created, failed
	Reason    string `json:"reason,omitempty"`
	// PossibleDuplicateOf names the candidate an accepted task was found similar to.
	PossibleDuplicateOf string `json:"possible_duplicate_of,omitempty"`
	// Warning is what the submitter should put right in an accepted task.
	Warning    string `json:"warning,omitempty"`
	Number     int    `json:"number,omitempty"`
	Repository string `json:"repository,omitempty"`
}

// Submit first settles a retry by request id, then validates and records intent atomically.
func (s *Service) Submit(ctx context.Context, agent string, task Task) (Result, error) {
	task.RequestID = strings.ToLower(task.RequestID)
	task.normalize()
	args, err := json.Marshal(task)
	if err != nil {
		return Result{}, err
	}
	// This read is deliberately outside the transaction. Its verdict applies only to a new
	// request: an accepted retry still returns its recorded result.
	var parentReason string
	var parentErr error
	if task.validate() == "" && slices.Contains(s.Repositories, task.Repository) {
		parentReason, parentErr = s.checkParents(ctx, task)
	}
	var result Result
	err = s.Store.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		fresh := false
		var blockers []string
		var flagged *candidate
		err := requests.Once(ctx, tx, task.RequestID, agent, "submit_task", string(args), &result, func() error {
			result = Result{RequestID: task.RequestID, Repository: task.Repository, Status: "refused", Reason: task.validate()}
			if result.Reason != "" {
				return nil
			}
			if task.Ready != nil && !slices.Contains(s.ReadyAgents, agent) {
				result.Reason = "ready: " + agent + " may not mark a task ready; only the agents in intake.ready_agents may pass the owner's approval"
				return nil
			}
			if !slices.Contains(s.Repositories, task.Repository) {
				result.Reason = "repository is not watched: " + task.Repository
				return errTransientRefusal
			}
			// Watched but not writable (the write scope, DESIGN §3): the issue could not be
			// created, so the task is refused now rather than held for ever. Not stored: the
			// owner's switch may make it writable.
			var writable bool
			if err := tx.QueryRow(ctx, `select `+store.WriteAllowedSQL("$1::text", "0")+``, task.Repository).Scan(&writable); err != nil {
				return err
			}
			if !writable {
				result.Reason = "the coordinator does not write in " + task.Repository + " yet (it only watches it until the owner switches it on); open the issue there by hand"
				return errTransientRefusal
			}
			if parentErr != nil {
				return parentErr
			}
			if parentReason != "" {
				result.Reason = parentReason
				return errTransientRefusal
			}
			if _, err := tx.Exec(ctx, `select id from graph_lock where id=1 for update`); err != nil {
				return err
			}
			var err error
			blockers, result.Reason, err = checkTask(ctx, tx, task)
			if err != nil {
				return err
			}
			if result.Reason != "" {
				return errTransientRefusal
			}
			// Duplicates depend on the mirror: a refusal is not stored, like the others above.
			if s.beforeDuplicateCheck != nil {
				s.beforeDuplicateCheck()
			}
			found, err := s.duplicates(ctx, tx, agent, task)
			if err != nil {
				return err
			}
			if result.Reason, flagged = s.judgeDuplicates(task, found); result.Reason != "" {
				return errTransientRefusal
			}
			if flagged != nil {
				result.PossibleDuplicateOf = flagged.ref()
			}
			if len(claims.Touches(task.body())) == 0 {
				result.Warning = emptyTouches
			}
			result.Status = "accepted_pending"
			fresh = true
			return nil
		})
		if err != nil {
			return err
		}
		if !fresh {
			return refreshResult(ctx, tx, &result)
		}
		key := creationKey(task.RequestID)
		if err := outbox.Enqueue(ctx, tx, outbox.Write{Repo: task.Repository, OrderKey: "intake:" + task.RequestID, Key: key, Payload: outbox.CreateIssue{Title: task.Title, Body: task.body()}}); err != nil {
			return err
		}
		body, err := json.Marshal(task)
		if err != nil {
			return err
		}
		var duplicateOf any
		if flagged != nil {
			b, err := json.Marshal(flagged)
			if err != nil {
				return err
			}
			duplicateOf = string(b)
		}
		if _, err := tx.Exec(ctx, `insert into intake(request_id,repo,task,creation_key,duplicate_of) values($1,$2,$3,$4,$5)`,
			task.RequestID, task.Repository, string(body), key, duplicateOf); err != nil {
			return err
		}
		for _, blocker := range blockers {
			if _, err := tx.Exec(ctx, `insert into intake_edges(request_id,blocker) values($1,$2)`, task.RequestID, blocker); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errTransientRefusal) {
		return result, nil
	}
	if err != nil || result.Status != "accepted_pending" {
		return result, err
	}
	// No transaction is held during the bounded wait. Delivery belongs to the outbox worker.
	if s.Wait <= 0 {
		return result, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, s.Wait)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			return result, nil
		case <-ticker.C:
		}
		latest := result
		err = s.Store.InTx(waitCtx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			return refreshResult(ctx, tx, &latest)
		})
		if err != nil {
			if waitCtx.Err() != nil && ctx.Err() == nil {
				return result, nil
			}
			return result, err
		}
		result = latest
		if result.Status != "accepted_pending" {
			return result, nil
		}
	}
}

const emptyTouches = "Touches is empty, which means everything: nothing else in the repository starts while this " +
	"issue is worked or in review, and it waits for all work there. Edit the issue's Touches section to list the paths it changes."

func creationKey(id string) string { return "intake:" + id + ":create" }

var errTransientRefusal = errors.New("intake: refusal depends on current state")

func (s *Service) checkParents(ctx context.Context, task Task) (string, error) {
	for _, child := range task.SubIssues {
		ref, err := parseIssue(child, task.Repository)
		if err != nil {
			return "", err
		}
		if s.GitHub == nil {
			return "", errors.New("intake: GitHub parent reader is not configured")
		}
		parent, err := s.GitHub.Parent(ctx, github.Repo(ref.Repo), ref.Number)
		if err != nil {
			return "", err
		}
		if parent != nil {
			return fmt.Sprintf("child %s already has parent %s#%d", ref, parent.Repo, parent.Number), nil
		}
	}
	return "", nil
}

func refreshResult(ctx context.Context, tx pgx.Tx, result *Result) error {
	if result.Status == "refused" {
		return nil
	}
	var state string
	var reason string
	var number *int
	err := tx.QueryRow(ctx, `select o.state,coalesce(o.last_error,''),(o.result->>'number')::int
 from intake i join outbox o on o.idem_key=i.creation_key where i.request_id=$1`, result.RequestID).Scan(&state, &reason, &number)
	if err != nil {
		return err
	}
	result.Status, result.Reason, result.Number = "accepted_pending", "", 0
	switch state {
	case "done":
		if number == nil || *number <= 0 {
			return errors.New("intake: invalid creation receipt")
		}
		result.Status, result.Number = "created", *number
	case "dead":
		result.Status, result.Reason = "failed", reason
	case "held": // accepted before the repository left the write scope: never created
		result.Status, result.Reason = "failed", "held: the coordinator does not write in "+result.Repository+" now"
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `update requests set result=$2 where request_id=$1`, result.RequestID, string(data))
	return err
}

// issueInfo resolves only mirror data (or an intake creation receipt), never a network read.
type issueInfo struct {
	Ref    issueRef
	ID     int64
	NodeID string
	State  string
}

func resolveIssue(ctx context.Context, tx pgx.Tx, ref issueRef) (issueInfo, error) {
	info := issueInfo{Ref: ref}
	err := tx.QueryRow(ctx, `select database_id,node_id,state from issues where repo=$1 and number=$2 and not is_pr`, ref.Repo, ref.Number).Scan(&info.ID, &info.NodeID, &info.State)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `select (o.result->>'id')::bigint,o.result->>'node_id','open' from intake i join outbox o on o.idem_key=i.creation_key where i.repo=$1 and (o.result->>'number')::int=$2 and o.state='done'`, ref.Repo, ref.Number).Scan(&info.ID, &info.NodeID, &info.State)
	}
	return info, err
}

func requiredIssue(ctx context.Context, tx pgx.Tx, value, repo string) (issueInfo, string, error) {
	ref, err := parseIssue(value, repo)
	if err != nil {
		return issueInfo{}, err.Error(), nil
	}
	info, err := resolveIssue(ctx, tx, ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return info, fmt.Sprintf("issue %s is not in the mirror; wait for a poll", ref), nil
	}
	return info, "", err
}
