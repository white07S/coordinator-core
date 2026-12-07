package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
)

// Marker is what the coordinator appends to every comment and issue it writes: it makes a write
// recognisable after an unknown outcome, and tells the coordinator's comments from the owner's
// (everyone writes as the same GitHub user).
func Marker(idemKey string) string { return "<!-- coordinator:" + idemKey + " -->" }

// deliver sends one row to GitHub.
func (w *Worker) deliver(ctx context.Context, r *row) (result, error) {
	repo := github.Repo(r.env.Repo)
	n := r.env.Issue
	switch r.kind {
	case KindLabelGroup:
		var a LabelGroup
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		var labels []string
		var at time.Time
		var err error
		if a.Value != "" {
			if labels, at, err = w.GitHub.AddLabels(ctx, repo, n, []string{a.Value}); err != nil {
				return result{}, err
			}
		} else {
			// Nothing to add: read which labels of the group are there. If none, the field is
			// confirmed by this read, as of GitHub's clock at the reply; a read that lagged is
			// repaired by reconcile like any other lag (DESIGN §1).
			var is github.Issue
			if is, at, err = w.GitHub.GetIssue(ctx, repo, n); err != nil {
				return result{}, err
			}
			labels = is.Labels
		}
		for _, l := range labels {
			if strings.HasPrefix(l, a.Prefix) && l != a.Value {
				if at, err = w.GitHub.RemoveLabel(ctx, repo, n, l); err != nil {
					return result{}, err
				}
			}
		}
		return result{value: a.Value, at: at}, nil
	case KindLabel:
		var a Label
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		var at time.Time
		var err error
		if a.Present {
			_, at, err = w.GitHub.AddLabels(ctx, repo, n, []string{a.Name})
		} else {
			at, err = w.GitHub.RemoveLabel(ctx, repo, n, a.Name)
		}
		value := ""
		if a.Present {
			value = a.Name
		}
		return result{value: value, at: at}, err
	case KindBoardField:
		var a BoardField
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		item, _, err := w.GitHub.AddToBoard(ctx, a.Project, a.ContentID) // the existing item, or a new one
		if err != nil {
			return result{}, err
		}
		at, err := w.GitHub.SetSingleSelect(ctx, a.Project, item, a.FieldID, a.OptionID)
		return result{data: map[string]string{"item": item}, value: a.OptionName, at: at}, err
	case KindComment:
		var a Comment
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		// Always look for the marker first: an earlier attempt may have posted it even when the
		// row does not say so (a crash before the marking, a lossy failover).
		marker := Marker(r.idemKey)
		since := r.created
		if a.Since != nil && a.Since.Before(since) {
			since = *a.Since
		}
		if id, found, err := w.findComment(ctx, repo, n, marker, since); err != nil || found {
			return result{data: map[string]int64{"comment": id}}, err
		}
		id, _, err := w.GitHub.CreateComment(ctx, repo, n, a.Body+"\n\n"+marker)
		return result{data: map[string]int64{"comment": id}}, err
	case KindPullReview:
		var a PullReview
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		marker := Marker(r.idemKey) // looked for first, as for a comment
		feedback, err := w.GitHub.PullFeedback(ctx, repo, n)
		if err != nil {
			return result{}, err
		}
		if slices.ContainsFunc(feedback, func(f github.Feedback) bool { return f.State != "" && strings.Contains(f.Body, marker) }) {
			return result{}, nil
		}
		id, _, err := w.GitHub.CreateReview(ctx, repo, n, a.Commit, a.Body+"\n\n"+marker)
		return result{data: map[string]int64{"review": id}}, err
	case KindLand:
		var a Land
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		if w.Land == nil {
			break
		}
		data, err := w.Land(ctx, repo, n, a, r.idemKey, r.unknown)
		return result{data: data}, err
	case KindCreateIssue:
		var a CreateIssue
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		marker := Marker(r.idemKey) // looked for first, as for a comment
		if is, found, err := w.findIssue(ctx, repo, marker, r.created); err != nil || found {
			return result{data: issueResult(is)}, err
		}
		is, _, err := w.GitHub.CreateIssue(ctx, repo, a.Title, a.Body+"\n\n"+marker, a.Labels)
		return result{data: issueResult(is)}, err
	case KindIssueState:
		var a IssueState
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		at, err := w.GitHub.SetIssueState(ctx, repo, n, a.State, a.Reason)
		return result{at: at}, err
	case KindBlockedBy:
		var a BlockedBy
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		_, err := w.GitHub.AddBlockedBy(ctx, repo, n, a.BlockerID)
		return result{}, err
	case KindSubIssue:
		var a SubIssue
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		_, err := w.GitHub.AddSubIssue(ctx, repo, n, a.SubID)
		return result{}, err
	case KindBoardAdd:
		var a BoardAdd
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		item, _, err := w.GitHub.AddToBoard(ctx, a.Project, a.ContentID)
		return result{data: map[string]string{"item": item}}, err
	case KindLinkedBranch:
		var a LinkedBranch
		if err := json.Unmarshal(r.env.Args, &a); err != nil {
			return result{}, err
		}
		repoID, oid, err := w.GitHub.RepoInfo(ctx, repo)
		if err != nil {
			return result{}, err
		}
		_, err = w.GitHub.CreateLinkedBranch(ctx, repo, n, a.IssueNodeID, repoID, oid, a.Name)
		return result{data: map[string]string{"branch": a.Name}}, err
	}
	return result{}, &github.Error{Outcome: github.Refused, Message: fmt.Sprintf("outbox: unknown kind %q", r.kind)}
}

func issueResult(is github.Issue) map[string]any {
	return map[string]any{"number": is.Number, "id": is.ID, "node_id": is.NodeID}
}

// findComment looks for a comment carrying marker, posted since the row was written.
func (w *Worker) findComment(ctx context.Context, repo github.Repo, n int, marker string, since time.Time) (int64, bool, error) {
	cs, err := w.GitHub.ListIssueComments(ctx, repo, n, since.Add(-time.Minute))
	if err != nil {
		return 0, false, err
	}
	i := slices.IndexFunc(cs, func(c github.Comment) bool { return strings.Contains(c.Body, marker) })
	if i < 0 {
		return 0, false, nil
	}
	return cs[i].ID, true, nil
}

// findIssue looks for an issue carrying marker, created since the row was written.
func (w *Worker) findIssue(ctx context.Context, repo github.Repo, marker string, since time.Time) (github.Issue, bool, error) {
	is, err := w.GitHub.ListIssuesCreatedSince(ctx, repo, since.Add(-time.Minute))
	if err != nil {
		return github.Issue{}, false, err
	}
	i := slices.IndexFunc(is, func(x github.Issue) bool { return strings.Contains(x.Body, marker) })
	if i < 0 {
		return github.Issue{}, false, nil
	}
	return is[i], true, nil
}
