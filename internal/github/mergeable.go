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

// PullMergeState returns the conflict state and the pull request from the same
// snapshot, so callers can compare the head and base that GitHub checked.
func (c *Client) PullMergeState(ctx context.Context, repo Repo, pr int) (MergeState, Pull, error) {
	var out struct {
		Pull
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
	}
	if _, err := c.rest(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", repo.path(), pr), nil, &out); err != nil {
		return MergeUnknown, Pull{}, err
	}
	switch {
	case out.State != "open":
		return MergeClosed, out.Pull, nil
	case out.Mergeable == nil || out.MergeableState == "unknown":
		return MergeUnknown, out.Pull, nil
	case out.MergeableState == "dirty" || !*out.Mergeable:
		return MergeConflict, out.Pull, nil
	default:
		return MergeClean, out.Pull, nil
	}
}
