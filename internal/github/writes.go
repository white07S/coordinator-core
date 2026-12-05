package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Every write returns GitHub's clock at the reply (the Date header): the time the change is known
// to have been applied, comparable with GitHub's own timestamps (DESIGN §1). Where a repeat of a
// write is harmless by nature, "already done" is success (DESIGN §3).

// AddLabels adds labels to an issue and returns all its labels afterwards.
func (c *Client) AddLabels(ctx context.Context, repo Repo, number int, labels []string) ([]string, time.Time, error) {
	var out []struct{ Name string }
	r, err := c.rest(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/labels", repo.path(), number),
		map[string]any{"labels": labels}, &out)
	if err != nil {
		return nil, time.Time{}, err
	}
	names := make([]string, 0, len(out))
	for _, l := range out {
		names = append(names, l.Name)
	}
	return names, r.date, nil
}

// RemoveLabel removes a label from an issue; a label that is not there (404) is success.
func (c *Client) RemoveLabel(ctx context.Context, repo Repo, number int, label string) (time.Time, error) {
	r, err := c.rest(ctx, http.MethodDelete,
		fmt.Sprintf("%s/issues/%d/labels/%s", repo.path(), number, url.PathEscape(label)), nil, nil)
	if e, ok := err.(*Error); ok && e.Status == http.StatusNotFound {
		return r.date, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return r.date, nil
}

// CreateComment posts a comment and returns its id. Not idempotent by nature: the outbox puts a
// marker in the body and looks for it before a retry.
func (c *Client) CreateComment(ctx context.Context, repo Repo, number int, body string) (int64, time.Time, error) {
	var out Comment
	r, err := c.rest(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", repo.path(), number),
		map[string]any{"body": body}, &out)
	if err != nil {
		return 0, time.Time{}, err
	}
	return out.ID, r.date, nil
}

// CreateIssue opens an issue. Not idempotent by nature: see CreateComment.
func (c *Client) CreateIssue(ctx context.Context, repo Repo, title, body string, labels []string) (Issue, time.Time, error) {
	var out rawIssue
	in := map[string]any{"title": title, "body": body}
	if len(labels) > 0 { // GitHub refuses "labels": null (422)
		in["labels"] = labels
	}
	r, err := c.rest(ctx, http.MethodPost, repo.path()+"/issues", in, &out)
	if err != nil {
		return Issue{}, time.Time{}, err
	}
	return out.issue(), r.date, nil
}

// AddBlockedBy records "number is blocked by the issue with database id blockerID".
func (c *Client) AddBlockedBy(ctx context.Context, repo Repo, number int, blockerID int64) (time.Time, error) {
	r, err := c.rest(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/dependencies/blocked_by", repo.path(), number),
		map[string]any{"issue_id": blockerID}, nil)
	return alreadyDone(r, err)
}

// AddSubIssue makes the issue with database id subID a sub-issue of number. GitHub's own
// automations may have added it between our check and our add ("Content already exists").
func (c *Client) AddSubIssue(ctx context.Context, repo Repo, number int, subID int64) (time.Time, error) {
	r, err := c.rest(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/sub_issues", repo.path(), number),
		map[string]any{"sub_issue_id": subID}, nil)
	return alreadyDone(r, err)
}

// alreadyDone turns a 422 that says the thing exists into success.
func alreadyDone(r *response, err error) (time.Time, error) {
	if e, ok := err.(*Error); ok && e.Status == http.StatusUnprocessableEntity &&
		strings.Contains(strings.ToLower(e.Message), "already") {
		return r.date, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return r.date, nil
}

const addToBoardMutation = `mutation AddToBoard($project: ID!, $content: ID!) {
  addProjectV2ItemById(input: {projectId: $project, contentId: $content}) { item { id } }
}`

// AddToBoard adds an issue (by node id) to a board and returns its item id; an issue already on
// the board returns its existing item.
func (c *Client) AddToBoard(ctx context.Context, projectID, contentID string) (string, time.Time, error) {
	var data struct {
		AddProjectV2ItemById struct{ Item struct{ ID string } }
	}
	r, err := c.graphql(ctx, "AddToBoard", addToBoardMutation,
		map[string]any{"project": projectID, "content": contentID}, true, &data)
	if err != nil {
		return "", time.Time{}, err
	}
	return data.AddProjectV2ItemById.Item.ID, r.date, nil
}

const setFieldMutation = `mutation SetField($project: ID!, $item: ID!, $field: ID!, $option: String!) {
  updateProjectV2ItemFieldValue(input: {projectId: $project, itemId: $item, fieldId: $field,
    value: {singleSelectOptionId: $option}}) { projectV2Item { id } }
}`

// SetSingleSelect sets a single-select field (Status, Size, Project) of a board item.
func (c *Client) SetSingleSelect(ctx context.Context, projectID, itemID, fieldID, optionID string) (time.Time, error) {
	r, err := c.graphql(ctx, "SetField", setFieldMutation,
		map[string]any{"project": projectID, "item": itemID, "field": fieldID, "option": optionID}, true, nil)
	if err != nil {
		return time.Time{}, err
	}
	return r.date, nil
}

const repoInfoQuery = `query RepoInfo($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) { id defaultBranchRef { target { oid } } }
}`

// RepoInfo returns a repository's node id and the commit its default branch points at.
func (c *Client) RepoInfo(ctx context.Context, repo Repo) (nodeID, headOID string, err error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	var data struct {
		Repository struct {
			ID               string
			DefaultBranchRef struct{ Target struct{ OID string } }
		}
	}
	if _, err := c.graphql(ctx, "RepoInfo", repoInfoQuery, map[string]any{"owner": owner, "name": name}, false, &data); err != nil {
		return "", "", err
	}
	return data.Repository.ID, data.Repository.DefaultBranchRef.Target.OID, nil
}

const linkedBranchesQuery = `query LinkedBranches($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    issue(number: $number) {
      linkedBranches(first: 100, after: $after) { pageInfo { hasNextPage endCursor } nodes { ref { name } } }
    }
  }
}`

// LinkedBranches lists the branches linked to an issue (as `gh issue develop` links them).
func (c *Client) LinkedBranches(ctx context.Context, repo Repo, number int) ([]string, error) {
	owner, name, _ := strings.Cut(string(repo), "/")
	var out []string
	var after any
	for {
		var data struct {
			Repository struct {
				Issue struct {
					LinkedBranches struct {
						PageInfo struct {
							HasNextPage bool
							EndCursor   string
						}
						Nodes []struct{ Ref struct{ Name string } }
					}
				}
			}
		}
		vars := map[string]any{"owner": owner, "name": name, "number": number, "after": after}
		if _, err := c.graphql(ctx, "LinkedBranches", linkedBranchesQuery, vars, false, &data); err != nil {
			return nil, err
		}
		lb := data.Repository.Issue.LinkedBranches
		for _, n := range lb.Nodes {
			out = append(out, n.Ref.Name)
		}
		if !lb.PageInfo.HasNextPage {
			return out, nil
		}
		after = lb.PageInfo.EndCursor
	}
}

const createLinkedBranchMutation = `mutation CreateLinkedBranch($issue: ID!, $repo: ID!, $oid: GitObjectID!, $name: String!) {
  createLinkedBranch(input: {issueId: $issue, repositoryId: $repo, oid: $oid, name: $name}) {
    linkedBranch { id }
  }
}`

// CreateLinkedBranch creates branch `name` at oid and links it to the issue. After any
// error it looks: a branch already linked to the issue is success (a retry of a create whose reply
// was lost); if the look itself fails, its error is returned, so that a transient failure there
// is retried rather than taken for a refusal.
func (c *Client) CreateLinkedBranch(ctx context.Context, repo Repo, number int, issueNodeID, repoNodeID, oid, name string) (time.Time, error) {
	r, err := c.graphql(ctx, "CreateLinkedBranch", createLinkedBranchMutation,
		map[string]any{"issue": issueNodeID, "repo": repoNodeID, "oid": oid, "name": name}, true, nil)
	if err == nil {
		return r.date, nil
	}
	var nse *NotSentError
	if errors.As(err, &nse) {
		return time.Time{}, err
	}
	linked, lerr := c.LinkedBranches(ctx, repo, number)
	if lerr != nil {
		return time.Time{}, lerr
	}
	for _, b := range linked {
		if b == name {
			return r.date, nil
		}
	}
	return time.Time{}, err
}

// CreateReview posts a pull request review of commit with the event COMMENT (it neither
// approves nor requests changes on GitHub: the coordinator's labels carry that).
func (c *Client) CreateReview(ctx context.Context, repo Repo, pr int, commit, body string) (int64, time.Time, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	res, err := c.rest(ctx, http.MethodPost, fmt.Sprintf("%s/pulls/%d/reviews", repo.path(), pr),
		map[string]string{"commit_id": commit, "body": body, "event": "COMMENT"}, &out)
	if err != nil {
		return 0, time.Time{}, err
	}
	return out.ID, res.date, nil
}

// SetIssueState opens or closes an issue; a closed one with its reason (completed, not_planned,
// duplicate). Closing a closed issue changes nothing.
func (c *Client) SetIssueState(ctx context.Context, repo Repo, number int, state, reason string) (time.Time, error) {
	body := map[string]any{"state": state}
	if reason != "" {
		body["state_reason"] = reason
	}
	res, err := c.rest(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/%d", repo.path(), number), body, nil)
	if err != nil {
		return time.Time{}, err
	}
	return res.date, nil
}
