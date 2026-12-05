package github

import (
	"context"
	"fmt"
	"net/http"
)

// MergeState is GitHub's view of whether a pull request can merge into its base.
type MergeState string

const (
	// MergeConflict: GitHub reports the pull request conflicts with its base (mergeable_state
	// "dirty").
	MergeConflict MergeState = "conflict"
	// MergeClean: it merges without conflicts (whatever else, such as a ruleset, blocks it).
	MergeClean MergeState = "clean"
	// MergeClosed: the pull request is closed or merged.
	MergeClosed MergeState = "closed"
	// MergeUnknown: GitHub has not computed it yet (it does so lazily, after being asked); ask
	// again later.
	MergeUnknown MergeState = "unknown"
)

// PullMergeState asks GitHub whether a pull request conflicts with its base. Asking also makes
// GitHub start computing it when it has not.
func (c *Client) PullMergeState(ctx context.Context, repo Repo, pr int) (MergeState, error) {
	var out struct {
		State          string `json:"state"`
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
	}
	if _, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repo.path(), pr), nil, &out); err != nil {
		return MergeUnknown, err
	}
	switch {
	case out.State != "open":
		return MergeClosed, nil
	case out.Mergeable == nil || out.MergeableState == "unknown":
		return MergeUnknown, nil
	case out.MergeableState == "dirty" || !*out.Mergeable:
		return MergeConflict, nil
	default:
		return MergeClean, nil
	}
}
