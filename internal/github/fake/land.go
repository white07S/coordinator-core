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
	if sha, branch := r.BranchSHAs[head]; branch {
		head = sha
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
		parents := []map[string]string{}
		for _, p := range r.Commits[s].Parents {
			parents = append(parents, map[string]string{"sha": p})
		}
		commits = append(commits, map[string]any{"sha": s, "parents": parents, "commit": map[string]any{
			"author": who(r.Commits[s].Author), "committer": who(r.Commits[s].Committer)}})
	}
	return http.StatusOK, map[string]any{"status": status, "total_commits": len(commits), "commits": commits}
}

// land serves PUT pulls/n/merge.
func (g *GitHub) land(r *http.Request, repo *Repo, path []string, body []byte) (int, any) {
	var in struct {
		SHA string `json:"sha"`
	}
	_ = json.Unmarshal(body, &in)
	now := time.Now().UTC()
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
		is.merged(now, commit)
		g.effect("merge", repo.Name, n, in.SHA)
		return http.StatusOK, map[string]any{"sha": commit, "merged": true}
	}
	return notFound()
}

func (is *Issue) merged(now time.Time, commit string) {
	is.State, is.MergedAt, is.UpdatedAt, is.MergeCommit = "closed", &now, now, commit
}

// BeforeRefUpdate calls f once, before the next updateRefs is applied.
func (g *GitHub) BeforeRefUpdate(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.beforeRefs = f
}

// updateRefs applies every update or none, as GitHub does; g.mu is held. The tip of an open pull
// request's branch is its head. A pull request whose head its base then has is merged.
func (g *GitHub) updateRefs(variables map[string]any) (int, any) {
	var in struct {
		Repo    string
		Updates []struct {
			Name, BeforeOid, AfterOid string
			Force                     bool
		}
	}
	b, _ := json.Marshal(variables)
	_ = json.Unmarshal(b, &in)
	var repo *Repo
	for _, r := range g.state.Repos {
		if r.NodeID == in.Repo {
			repo = r
		}
	}
	if repo == nil {
		return gqlError("NOT_FOUND", "Could not resolve to a Repository")
	}
	tip := func(branch string) string {
		for _, is := range sortedIssues(repo) {
			if is.IsPR && is.State == "open" && is.HeadRef == branch {
				return is.HeadSHA
			}
		}
		return repo.BranchSHAs[branch]
	}
	for _, u := range in.Updates {
		old := tip(strings.TrimPrefix(u.Name, "refs/heads/"))
		if u.BeforeOid != "" && u.BeforeOid != old {
			return gqlError("UNPROCESSABLE", "Reference does not match the expected value")
		}
		if !u.Force && !history(repo, u.AfterOid)[old] {
			return gqlError("UNPROCESSABLE", "Update is not a fast forward")
		}
	}
	now := time.Now().UTC()
	for _, u := range in.Updates {
		branch := strings.TrimPrefix(u.Name, "refs/heads/")
		if tip(branch) == u.AfterOid {
			continue
		}
		repo.BranchSHAs[branch] = u.AfterOid
		for _, is := range sortedIssues(repo) {
			if is.IsPR && is.State == "open" && is.BaseRef == branch && history(repo, u.AfterOid)[is.HeadSHA] {
				is.merged(now, u.AfterOid)
			}
		}
		g.effect("ref", repo.Name, 0, branch+" "+u.AfterOid)
	}
	return gqlData(map[string]any{"updateRefs": map[string]any{}})
}
