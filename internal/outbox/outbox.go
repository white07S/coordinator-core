// Package outbox is the only way the coordinator writes to GitHub (docs/DESIGN.md §3). A state
// change enqueues its writes in its own transaction; one worker delivers them after the commit,
// at least once, in order per issue, each write idempotent.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kinds of write. Each has its payload type below and its delivery in deliver.go.
const (
	KindLabelGroup   = "label_group"   // field: make one label of a group present, the others absent
	KindLabel        = "label"         // field: one label present or absent
	KindBoardField   = "board_field"   // field: a single-select field of the issue's board item
	KindComment      = "comment"       // a comment, with a marker
	KindCreateIssue  = "create_issue"  // an issue, with a marker
	KindBlockedBy    = "blocked_by"    // a "Blocked by" link
	KindSubIssue     = "sub_issue"     // a sub-issue link
	KindBoardAdd     = "board_add"     // the issue on a board
	KindLinkedBranch = "linked_branch" // a branch created and linked to the issue
	KindIssueState   = "issue_state"   // the issue opened or closed
	KindPullReview   = "pull_review"   // a review of a pull request's commit, with a marker
	KindLand         = "land"          // a pull request's head put on its base branch
)

// LabelGroup makes Value the one label of the issue that starts with Prefix ("owner:"), or none
// when Value is empty.
type LabelGroup struct {
	Prefix string `json:"prefix"`
	Value  string `json:"value"`
}

// Label makes one label present or absent.
type Label struct {
	Name    string `json:"name"`
	Present bool   `json:"present"`
}

// BoardField sets a single-select field of the issue's item on a board. The item is found (or
// made) with AddToBoard, which returns the existing item, so the row needs only the issue's node
// id.
type BoardField struct {
	Project    string `json:"project"`
	ContentID  string `json:"content_id"`
	FieldID    string `json:"field_id"`
	FieldName  string `json:"field_name"`
	OptionID   string `json:"option_id"`
	OptionName string `json:"option_name"`
}

// IssueState opens or closes the issue; Reason is GitHub's state_reason for a closed one
// (completed, not_planned, duplicate). Doing it twice is harmless.
type IssueState struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Comment posts Body; the worker appends the row's marker. Since, when set, is when its cause
// happened (a command's comment): the marker is looked for from then on, not only from the row's
// creation, so a reply re-enqueued after a lossy failover is still found.
type Comment struct {
	Body  string     `json:"body"`
	Since *time.Time `json:"since,omitempty"`
}

// PullReview posts a review (event COMMENT) of Commit on the row's issue, which is a pull
// request; the worker appends the row's marker to Body and looks for it before a retry.
type PullReview struct {
	Commit string `json:"commit"`
	Body   string `json:"body"`
}

// Land puts Head, a pull request's reviewed commit, on its base branch Base by Method; the row's
// issue is the pull request. Evidence is why it may land, for the record. The worker's Land does
// it.
type Land struct {
	Method   string   `json:"method"`
	Head     string   `json:"head"`
	Base     string   `json:"base"`
	Evidence []string `json:"evidence"`
}

// CreateIssue opens an issue; the worker appends the row's marker to Body.
type CreateIssue struct {
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Labels []string `json:"labels"`
}

// BlockedBy records that the row's issue is blocked by the issue with database id BlockerID.
type BlockedBy struct {
	BlockerID int64 `json:"blocker_id"`
}

// SubIssue makes the issue with database id SubID a sub-issue of the row's issue.
type SubIssue struct {
	SubID int64 `json:"sub_id"`
}

// BoardAdd puts the issue (node id) on a board.
type BoardAdd struct {
	Project   string `json:"project"`
	ContentID string `json:"content_id"`
}

// LinkedBranch creates branch Name at the default branch's head and links it to the issue.
type LinkedBranch struct {
	IssueNodeID string `json:"issue_node_id"`
	Name        string `json:"name"`
}

// Write is one write owed to GitHub.
type Write struct {
	Repo  string // "owner/name"
	Issue int    // the issue it is about; 0 if none (then OrderKey)
	// OrderKey orders writes that are not about an issue yet (intake: "intake:<request id>").
	OrderKey string
	// Key is the idempotency key, derived from the cause ("cmd:<comment id>:reply"), never
	// random: a cause handled twice enqueues the same key, and the second insert does nothing.
	// Field writes (label group, label, board field) leave it empty: they are keyed by the
	// issue's generation (DESIGN §1).
	Key string
	// Payload is one of the payload types above; it decides the kind.
	Payload any
}

func (w Write) kind() string {
	switch w.Payload.(type) {
	case LabelGroup:
		return KindLabelGroup
	case Label:
		return KindLabel
	case BoardField:
		return KindBoardField
	case Comment:
		return KindComment
	case CreateIssue:
		return KindCreateIssue
	case BlockedBy:
		return KindBlockedBy
	case SubIssue:
		return KindSubIssue
	case BoardAdd:
		return KindBoardAdd
	case LinkedBranch:
		return KindLinkedBranch
	case IssueState:
		return KindIssueState
	case PullReview:
		return KindPullReview
	case Land:
		return KindLand
	}
	return ""
}

// envelope is what a row's payload column holds.
type envelope struct {
	Repo  string          `json:"repo"`
	Issue int             `json:"issue,omitempty"`
	Args  json.RawMessage `json:"args"`
}

// field is the mirrored field a field write sets, "" for other kinds.
func (w Write) field() string {
	switch p := w.Payload.(type) {
	case LabelGroup:
		return "label:" + p.Prefix
	case Label:
		return "label:" + p.Name
	case BoardField:
		return "board:" + p.FieldName
	}
	return ""
}

func (w Write) orderKey() string {
	if w.Issue != 0 {
		return fmt.Sprintf("%s#%d", w.Repo, w.Issue)
	}
	return w.OrderKey
}

func (w Write) check() error {
	if w.kind() == "" {
		return fmt.Errorf("outbox: unknown payload type %T", w.Payload)
	}
	if w.Repo == "" {
		return fmt.Errorf("outbox: %s write without a repository", w.kind())
	}
	if w.orderKey() == "" {
		return fmt.Errorf("outbox: %s write has neither an issue nor an order key", w.kind())
	}
	if w.field() == "" && w.Key == "" {
		return fmt.Errorf("outbox: %s write for %s has no idempotency key", w.kind(), w.orderKey())
	}
	if w.Issue == 0 && w.kind() != KindCreateIssue {
		return fmt.Errorf("outbox: %s write needs an issue", w.kind())
	}
	return nil
}

// lastPerField keeps, of several writes to the same field of the same issue in one call, only the
// last: they share one generation, so the others would collide on the key and the last value
// could be lost.
func lastPerField(writes []Write) []Write {
	last := map[string]int{}
	for i, w := range writes {
		if f := w.field(); f != "" {
			last[w.orderKey()+"|"+f] = i
		}
	}
	out := make([]Write, 0, len(writes))
	for i, w := range writes {
		if f := w.field(); f == "" || last[w.orderKey()+"|"+f] == i {
			out = append(out, w)
		}
	}
	return out
}

type issueKey struct {
	repo  string
	issue int
}

// Enqueue records writes in the caller's transaction, so that they commit with the state change
// that causes them, or not at all.
//
// It first locks each issue's issue_state row, in a fixed order (no deadlock between two callers
// writing for several issues), and only then takes outbox ids: two transactions writing for one
// issue commit one after the other, so ids follow commit order per issue (DESIGN §3). Field
// writes are keyed by a generation raised once per call for their issue: a later state change
// gets new rows, and the worker sends only the newest row of each field. Of several writes to one
// field in one call, the last is kept.
func Enqueue(ctx context.Context, tx pgx.Tx, writes ...Write) error {
	writes = lastPerField(writes)
	var issues []issueKey
	withFields := map[issueKey]bool{}
	for _, w := range writes {
		if err := w.check(); err != nil {
			return err
		}
		if w.Issue != 0 {
			k := issueKey{w.Repo, w.Issue}
			issues = append(issues, k)
			if w.field() != "" {
				withFields[k] = true
			}
		}
	}
	slices.SortFunc(issues, func(a, b issueKey) int {
		if c := strings.Compare(a.repo, b.repo); c != 0 {
			return c
		}
		return a.issue - b.issue
	})
	issues = slices.Compact(issues)
	generation := map[issueKey]int64{}
	for _, k := range issues {
		if _, err := tx.Exec(ctx, `insert into issue_state (repo, issue) values ($1, $2) on conflict do nothing`, k.repo, k.issue); err != nil {
			return err
		}
		var g int64
		q := `select generation from issue_state where repo = $1 and issue = $2 for update`
		if withFields[k] {
			q = `update issue_state set generation = generation + 1 where repo = $1 and issue = $2 returning generation`
		}
		if err := tx.QueryRow(ctx, q, k.repo, k.issue).Scan(&g); err != nil {
			return err
		}
		generation[k] = g
	}
	for _, w := range writes {
		args, err := json.Marshal(w.Payload)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(envelope{Repo: w.Repo, Issue: w.Issue, Args: args})
		if err != nil {
			return err
		}
		key, field := w.Key, w.field()
		var fieldArg any
		if field != "" {
			key = fmt.Sprintf("field:%s:%s:%d", w.orderKey(), field, generation[issueKey{w.Repo, w.Issue}])
			fieldArg = field
		}
		_, err = tx.Exec(ctx, `insert into outbox (order_key, idem_key, kind, field, payload)
			values ($1, $2, $3, $4, $5) on conflict (idem_key) do nothing`,
			w.orderKey(), key, w.kind(), fieldArg, string(payload))
		if err != nil {
			return err
		}
	}
	return nil
}
