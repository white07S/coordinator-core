package fake

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Review is a submitted PR review. The API has no updated_at or since filter.
type Review struct {
	ID          int64
	State       string
	SubmittedAt time.Time
	UpdatedAt   time.Time
	Author      string
	Body        string
	Commit      string
}

// EditIssue changes an owner's fixture, then records it for lagging reads. edit must not retain
// its argument or call the fake. Timestamps are explicit so tests can model older readings.
func (g *GitHub) EditIssue(repo string, n int, edit func(*Issue)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	edit(g.state.Repos[repo].Issues[n])
	g.record()
}

// EditProject changes a board fixture; as with EditIssue its timestamps are explicit.
func (g *GitHub) EditProject(id string, edit func(*Project)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	edit(g.state.Projects[id])
	g.record()
}

// AutomateStatus moves an issue's board Status as a board workflow does, as the account
// github-project-automation (a bot).
func (g *GitHub) AutomateStatus(project, repo string, n int, status string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, is, now := g.state.Projects[project], g.state.Repos[repo].Issues[n], time.Now()
	for _, it := range p.Items {
		if it.ContentID != is.NodeID {
			continue
		}
		it.UpdatedAt, p.UpdatedAt = now, now
		it.Values[FieldID("Status")] = Value{OptionID: OptionID("Status", status), UpdatedAt: githubTime(now)}
		is.StatusEvents = append(is.StatusEvents, StatusEvent{Project: project, Status: status,
			Actor: "Bot", Automated: true, At: githubTime(now)})
	}
	g.record()
}

// ForgetStatusEvents drops an issue's Status events, as a timeline that does not show them yet.
func (g *GitHub) ForgetStatusEvents(repo string, n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state.Repos[repo].Issues[n].StatusEvents = nil
	g.record()
}

// EventDelivery injects duplicated/reordered list entries (a poller must deduplicate IDs).
func (g *GitHub) EventDelivery(duplicate, reverse bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.duplicateEvents, g.reverseEvents = duplicate, reverse
}

// BeforeRead runs outside the fake's lock before any HTTP read, for transaction-boundary tests.
func (g *GitHub) BeforeRead(hook func(*http.Request)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readHook = hook
}

// FailReadOnce fails exactly this path including query, so a later page can fail independently.
func (g *GitHub) FailReadOnce(path string, status int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.readFaultPath, g.readFaultStatus = path, status
}

// OmitLinkOn304 models GitHub's permission to omit representation headers on a 304.
func (g *GitHub) OmitLinkOn304() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.omit304Link = true
}

func (g *GitHub) events(entries []map[string]any) []map[string]any {
	if g.duplicateEvents {
		entries = append(entries, slices.Clone(entries)...)
	}
	if g.reverseEvents {
		slices.Reverse(entries)
	}
	return entries
}

func (g *GitHub) pulls(r *http.Request, repo *Repo, path []string, body []byte) (int, any) {
	if r.Method == http.MethodPost {
		n, err := strconv.Atoi(path[min(1, len(path)-1)])
		is := repo.Issues[n]
		if err != nil || is == nil || !is.IsPR || len(path) != 3 || path[2] != "reviews" {
			return notFound()
		}
		var raw map[string]string
		_ = json.Unmarshal(body, &raw)
		now := time.Now().UTC()
		rv := Review{ID: g.id(), State: "COMMENTED", SubmittedAt: now, UpdatedAt: now, Body: raw["body"], Commit: raw["commit_id"]}
		is.Reviews = append(is.Reviews, rv)
		g.effect("review", repo.Name, n, raw["body"])
		return http.StatusOK, map[string]any{"id": rv.ID, "state": rv.State, "body": rv.Body, "commit_id": rv.Commit}
	}
	if len(path) == 1 {
		var list []*Issue
		state, head := r.URL.Query().Get("state"), r.URL.Query().Get("head")
		for _, is := range sortedIssues(repo) {
			if !is.IsPR || (state == "open" && is.State != "open") {
				continue
			}
			// head=owner:branch: the branch in the owner's repository (GitHub's filter).
			if owner, branch, ok := strings.Cut(head, ":"); ok &&
				(is.HeadRef != branch || !strings.EqualFold(strings.SplitN(headRepo(is, repo), "/", 2)[0], owner)) {
				continue
			}
			list = append(list, is)
		}
		sort.SliceStable(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
		out := []map[string]any{}
		for _, is := range list {
			out = append(out, pullJSON(is))
		}
		return paginate(r, out)
	}
	n, err := strconv.Atoi(path[1])
	is := repo.Issues[n]
	if err != nil || is == nil || !is.IsPR {
		return notFound()
	}
	if len(path) == 2 {
		return http.StatusOK, pullJSON(is)
	}
	if len(path) == 3 && path[2] == "reviews" {
		out := []map[string]any{}
		for _, review := range is.Reviews {
			out = append(out, map[string]any{"id": review.ID, "state": review.State, "submitted_at": review.SubmittedAt,
				"body": review.Body, "commit_id": review.Commit, "user": map[string]string{"login": review.Author}})
		}
		return paginate(r, g.events(out))
	}
	if len(path) == 3 && path[2] == "comments" { // comments on the diff: none in the fake
		return paginate(r, []map[string]any{})
	}
	if len(path) == 3 && path[2] == "files" {
		out := []map[string]any{}
		for _, f := range is.Files {
			out = append(out, map[string]any{"filename": f})
		}
		return paginate(r, out)
	}
	return notFound()
}

func pullJSON(is *Issue) map[string]any {
	return map[string]any{"number": is.Number, "state": is.State, "body": is.Body,
		"merged_at": is.MergedAt, "merge_commit_sha": is.MergeCommit, "updated_at": is.UpdatedAt, "user": map[string]string{"login": is.Author},
		"base": map[string]string{"ref": is.BaseRef},
		"head": map[string]any{"ref": is.HeadRef, "sha": is.HeadSHA, "repo": map[string]string{"full_name": is.HeadRepo}}}
}

// DeleteIssue removes a fixture without changing other objects or timestamps.
func (g *GitHub) DeleteIssue(repo string, n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.state.Repos[repo].Issues, n)
	g.record()
}

// RedirectRead models the old address of a transferred issue, including its Location header.
func (g *GitHub) RedirectRead(path, location string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.readRedirects == nil {
		g.readRedirects = map[string]string{}
	}
	g.readRedirects[path] = location
}

// headRepo is the PR's head repository: its own unless the test set another.
func headRepo(is *Issue, repo *Repo) string {
	if is.HeadRepo != "" {
		return is.HeadRepo
	}
	return repo.Name
}
