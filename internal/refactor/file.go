package refactor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/intake"
	"github.com/white07S/coordinator-core/internal/requests"
	"github.com/white07S/coordinator-core/internal/store"
)

// Marker is the line of a sweep issue's Context that names its finding: claim_next keeps one
// refactor issue in progress per repository by it.
const Marker = "Refactor sweep fingerprint: "

// Submitter files a task (intake.Service.Submit).
type Submitter interface {
	Submit(ctx context.Context, agent string, task intake.Task) (intake.Result, error)
}

// File files the repository's findings as issues through intake (in Backlog, for the owner's
// approval), each once ever and at most perWeek in seven days, in order. It says what it filed.
// A finding intake refuses (a duplicate of an open issue, say) is skipped this time.
func File(ctx context.Context, s *store.Store, in Submitter, agent, repo string, findings []Finding, perWeek int) ([]string, error) {
	var filed []string
	for _, f := range findings {
		fp := f.Fingerprint()
		var known bool
		var week int
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `select exists (select 1 from refactor_findings where repo = $1 and fingerprint = $2)`,
				repo, fp).Scan(&known); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `select count(*) from refactor_findings where repo = $1 and at > now() - interval '7 days'
				and status in ('accepted_pending', 'created')`, repo).Scan(&week)
		}); err != nil {
			return filed, err
		}
		if known {
			continue
		}
		if week >= perWeek {
			break
		}
		task := Task(repo, f)
		res, err := in.Submit(ctx, agent, task) // its request id is the finding's: a retry is the same request
		if errors.Is(err, requests.ErrRequestReused) {
			// Submitted before (its lines have moved since), and not recorded then: it is filed.
			res, err = intake.Result{Status: "accepted_pending"}, nil
		}
		if err != nil {
			return filed, err
		}
		if res.Status != "accepted_pending" && res.Status != "created" {
			// Refused (a duplicate of an open issue, the repository not writable now): not
			// recorded, so a later week may file it; it never counts against the cap.
			continue
		}
		if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `insert into refactor_findings (repo, fingerprint, kind, request_id, status)
				values ($1, $2, $3, $4::uuid, $5) on conflict (repo, fingerprint) do nothing`, repo, fp, f.Kind, task.RequestID, res.Status)
			return err
		}); err != nil {
			return filed, err
		}
		filed = append(filed, task.Title)
	}
	return filed, nil
}

// requestID is the finding's intake request id, made from its repository and fingerprint.
func requestID(repo, fp string) string {
	b := sha256.Sum256([]byte("refactor-sweep|" + repo + "|" + fp))
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Task is the finding as a Task form: size S, behaviour-preserving, its files as its Touches (so
// it never runs beside a claim touching them).
func Task(repo string, f Finding) intake.Task {
	var where, files []string
	seen := map[string]bool{}
	for _, p := range f.Places {
		where = append(where, "- `"+p.String()+"`")
		if !seen[p.File] {
			seen[p.File] = true
			files = append(files, p.File)
		}
	}
	t := intake.Task{RequestID: requestID(repo, f.Fingerprint()), Repository: repo, Type: "chore", Size: "S",
		Who: "agents may take it", Prefers: "any", BlockedBy: "none", Touches: strings.Join(files, "\n"),
		Requirements: "- Behaviour-preserving only: the existing tests pass unchanged. Where the code has none, first add " +
			"tests that pin its current behaviour, then refactor.\n- No other change in the same pull request.",
		NotInScope: "Any change of behaviour; code outside the places named here."}
	evidence := "Found by the coordinator's weekly refactor sweep on main:\n\n" + strings.Join(where, "\n") +
		"\n\n" + Marker + f.Fingerprint()
	switch f.Kind {
	case "duplicate":
		var names []string
		for _, p := range f.Places {
			if p.Func != "" && !slices.Contains(names, p.Func) {
				names = append(names, p.Func)
			}
		}
		if len(names) > 3 {
			names = append(names[:3], "…")
		}
		t.Title = "Refactor: merge the copies in " + strings.Join(names, ", ")
		if len(names) == 0 {
			t.Title = "Refactor: merge the copies in " + strings.Join(files, ", ")
		}
		// Title and goal say mostly what is particular to it: intake's duplicate check compares them.
		t.Goal = "One implementation for " + strings.Join(where, " ")
		t.Context = "Agents working in parallel wrote the same logic more than once (the duplicate detector, dupl, found " +
			"them). Merge them into one function where they mean the same thing; if on reading they are not the same " +
			"thing, say so on this issue and close it.\n\n" + evidence
		t.DoneWhen = "- [ ] One implementation, used by every place listed\n- [ ] The existing tests pass unchanged"
	default:
		p := f.Places[0]
		t.Title = fmt.Sprintf("Refactor: split %s in %s (%d lines)", p.Func, p.File, p.End-p.Start+1)
		t.Goal = fmt.Sprintf("%s (%s:%d-%d) in named parts.", p.Func, p.File, p.Start, p.End)
		t.Context = "A function this long is where parallel work adds lines around logic instead of reusing a part of " +
			"it. Extract the meaningful sub-operations; keep its contract.\n\n" + evidence
		t.DoneWhen = "- [ ] " + p.Func + " delegates to named parts, each testable alone\n- [ ] The existing tests pass unchanged"
	}
	return t
}
