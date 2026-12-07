package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Signature is a commit's author or committer, as git records it.
type Signature struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Commit is a commit's id, ordered parents, and who made it.
type Commit struct {
	SHA               string
	Parents           []string
	Author, Committer Signature
}

// Comparison is head against base: Status is "ahead", "behind", "identical" or "diverged", and
// Commits are those of head that base has not, all of them (Total says how many there are).
type Comparison struct {
	Status  string
	Total   int
	Commits []Commit
}

// escapeRef escapes a branch name or commit id for a path, keeping its slashes.
func escapeRef(ref string) string {
	parts := strings.Split(ref, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// Compare compares two refs (base...head), with every page of commits.
func (c *Client) Compare(ctx context.Context, repo Repo, base, head string) (Comparison, error) {
	var out Comparison
	path := fmt.Sprintf("%s/compare/%s...%s?per_page=100", repo.path(), escapeRef(base), escapeRef(head))
	err := c.pages(ctx, path, func(b []byte) (bool, error) {
		var page struct {
			Status  string `json:"status"`
			Total   int    `json:"total_commits"`
			Commits []struct {
				SHA     string `json:"sha"`
				Parents []struct {
					SHA string `json:"sha"`
				} `json:"parents"`
				Commit struct {
					Author    Signature `json:"author"`
					Committer Signature `json:"committer"`
				} `json:"commit"`
			} `json:"commits"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return false, err
		}
		out.Status, out.Total = page.Status, page.Total
		for _, x := range page.Commits {
			commit := Commit{SHA: x.SHA, Author: x.Commit.Author, Committer: x.Commit.Committer}
			for _, p := range x.Parents {
				commit.Parents = append(commit.Parents, p.SHA)
			}
			out.Commits = append(out.Commits, commit)
		}
		return true, nil
	})
	return out, err
}

// MergePull merges a pull request with a merge commit, only while its head is sha (GitHub
// refuses otherwise), and returns the merge commit.
func (c *Client) MergePull(ctx context.Context, repo Repo, number int, sha string) (string, error) {
	var out struct {
		SHA string `json:"sha"`
	}
	_, err := c.rest(ctx, http.MethodPut, fmt.Sprintf("%s/pulls/%d/merge", repo.path(), number),
		map[string]any{"sha": sha, "merge_method": "merge"}, &out)
	return out.SHA, err
}

const fastForwardMutation = `mutation FastForward($repo: ID!, $updates: [RefUpdate!]!) {
  updateRefs(input: {repositoryId: $repo, refUpdates: $updates}) { clientMutationId }
}`

// FastForward moves the branch base to sha, never by force, only while the branch head still
// points at sha. Both are one atomic update: GitHub refuses it whole if head has moved, or if
// sha does not contain base.
func (c *Client) FastForward(ctx context.Context, repoNodeID, base, head, sha string) error {
	_, err := c.graphql(ctx, "FastForward", fastForwardMutation, map[string]any{"repo": repoNodeID, "updates": []map[string]any{
		{"name": "refs/heads/" + head, "beforeOid": sha, "afterOid": sha},
		{"name": "refs/heads/" + base, "afterOid": sha, "force": false},
	}}, true, nil)
	return err
}
