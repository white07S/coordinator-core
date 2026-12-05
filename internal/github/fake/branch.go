package fake

import "time"

// SetBranchCommit gives each distinct timestamp a deterministic tip SHA.
func (g *GitHub) SetBranchCommit(repo, branch string, at time.Time) {
	g.SetBranchTip(repo, branch, at.Format(time.RFC3339Nano), at)
}

// SetBranchTip models a push independently of the committer's clock.
func (g *GitHub) SetBranchTip(repo, branch, sha string, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.state.Repos[repo]
	if r.BranchDates == nil {
		r.BranchDates = make(map[string]time.Time)
		r.BranchSHAs = make(map[string]string)
	}
	r.BranchDates[branch] = at
	r.BranchSHAs[branch] = sha
	g.record()
}

// DeleteBranch removes a branch, as the owner or a worker would.
func (g *GitHub) DeleteBranch(repo, branch string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.state.Repos[repo]
	delete(r.BranchDates, branch)
	delete(r.BranchSHAs, branch)
	g.record()
}
