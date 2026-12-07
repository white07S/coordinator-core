package fake

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Commit is a commit of the fake's history: its parents, and who made it ("Name <email>").
type Commit struct {
	Parents           []string
	Author, Committer string
}

// AddCommit records a commit.
func (g *GitHub) AddCommit(repo, sha string, c Commit) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.state.Repos[repo]
	if r.Commits == nil {
		r.Commits = map[string]Commit{}
	}
	r.Commits[sha] = c
	g.record()
}

// BranchSHA is the commit a branch points at.
func (g *GitHub) BranchSHA(repo, branch string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.Repos[repo].BranchSHAs[branch]
}

// history is sha and every commit before it.
func history(r *Repo, sha string) map[string]bool {
	seen := map[string]bool{}
	for next := []string{sha}; len(next) > 0; {
		s := next[0]
		next = next[1:]
		if !seen[s] {
			seen[s] = true
			next = append(next, r.Commits[s].Parents...)
		}
	}
	return seen
}

// compare answers compare/base...head, for a branch or a commit as base.
func compare(r *Repo, spec string) (int, any) {
	base, head, ok := strings.Cut(spec, "...")
	if !ok {
		return notFound()
	}
	if sha, branch := r.BranchSHAs[base]; branch {
		base = sha
	}
	old, new := history(r, base), history(r, head)
	status := "diverged"
	switch {
	case base == head:
		status = "identical"
	case new[base]:
		status = "ahead"
	case old[head]:
		status = "behind"
	}
	var shas []string
	for s := range new {
		if !old[s] {
			shas = append(shas, s)
		}
	}
	slices.Sort(shas)
	who := func(s string) map[string]string {
		name, email, _ := strings.Cut(strings.TrimSuffix(s, ">"), " <")
		return map[string]string{"name": name, "email": email}
	}
	commits := []map[string]any{}
	for _, s := range shas {
		commits = append(commits, map[string]any{"sha": s, "commit": map[string]any{
			"author": who(r.Commits[s].Author), "committer": who(r.Commits[s].Committer)}})
	}
	return http.StatusOK, map[string]any{"status": status, "total_commits": len(commits), "commits": commits}
}

// land serves PUT pulls/n/merge and PATCH git/refs/heads/branch; as GitHub, a pull request whose
// head its base then has is merged.
func (g *GitHub) land(r *http.Request, repo *Repo, path []string, body []byte) (int, any) {
	var in struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	_ = json.Unmarshal(body, &in)
	now := time.Now().UTC()
	merged := func(is *Issue, commit string) {
		is.State, is.MergedAt, is.UpdatedAt, is.MergeCommit = "closed", &now, now, commit
	}
	if r.Method == http.MethodPut && len(path) == 3 && path[0] == "pulls" && path[2] == "merge" {
		n, _ := strconv.Atoi(path[1])
		is := repo.Issues[n]
		if is == nil || !is.IsPR || is.State != "open" {
			return http.StatusMethodNotAllowed, map[string]string{"message": "Pull Request is not mergeable"}
		}
		if in.SHA != is.HeadSHA {
			return http.StatusConflict, map[string]string{"message": "Head branch was modified."}
		}
		commit := fmt.Sprintf("merge-%d", g.id())
		repo.Commits[commit] = Commit{Parents: []string{repo.BranchSHAs[is.BaseRef], in.SHA}}
		repo.BranchSHAs[is.BaseRef] = commit
		merged(is, commit)
		g.effect("merge", repo.Name, n, in.SHA)
		return http.StatusOK, map[string]any{"sha": commit, "merged": true}
	}
	if r.Method == http.MethodPatch && len(path) >= 4 && path[0] == "git" && path[1] == "refs" && path[2] == "heads" {
		branch := strings.Join(path[3:], "/")
		if !in.Force && !history(repo, in.SHA)[repo.BranchSHAs[branch]] {
			return http.StatusUnprocessableEntity, map[string]string{"message": "Update is not a fast forward"}
		}
		repo.BranchSHAs[branch] = in.SHA
		for _, is := range sortedIssues(repo) {
			if is.IsPR && is.State == "open" && is.BaseRef == branch && history(repo, in.SHA)[is.HeadSHA] {
				merged(is, in.SHA)
			}
		}
		g.effect("ref", repo.Name, 0, branch+" "+in.SHA)
		return http.StatusOK, map[string]any{}
	}
	return notFound()
}
