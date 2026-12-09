// Package fake is an in-process GitHub for tests: the REST and GraphQL calls of package github,
// with the faults the coordinator must survive (docs/DESIGN.md §7): reads that lag writes,
// writes applied whose reply is lost, 5xx, secondary and primary rate limits. Every applied
// write is logged, so tests can check what reached "GitHub" and in which order.
package fake

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GitHub is the fake. Create it with New; its URL goes into github.Options.BaseURL.
type GitHub struct {
	mu              sync.Mutex
	srv             *httptest.Server
	state           *state
	history         []snapshot // state after each write, for lagging reads
	lag             time.Duration
	faults          []fault
	effects         []Effect
	limit           *primaryLimit
	nextID          int64
	readHook        func(*http.Request)
	beforeRefs      func()
	readFaultPath   string
	readFaultStatus int
	readRedirects   map[string]string
	reverseEvents   bool
	duplicateEvents bool
	omit304Link     bool
	// NotModified counts the reads answered 304 (they cost no rate limit on GitHub).
	notModified int
	writes      int    // write requests received, applied or not
	actor       string // the token of the request being served (g.mu held)
}

// WriteRequests is how many write requests reached the fake, whatever became of them.
func (g *GitHub) WriteRequests() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.writes
}

// NotModified is how many reads were answered 304.
func (g *GitHub) NotModified() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.notModified
}

// Effect is one applied write.
type Effect struct {
	Kind   string // label.add, label.remove, comment, issue, blocked_by, sub_issue, board.add, field, branch
	Repo   string
	Number int
	Detail string
	At     time.Time
	// Actor is the token the write came with: tests tell the coordinator's writes from the
	// owner's by it.
	Actor string
}

type fault struct {
	kind       string // "status", "drop", "secondary", "gqlerror"
	status     int
	retryAfter int
	gqlType    string
}

type primaryLimit struct{ reset time.Time }

type snapshot struct {
	at    time.Time
	state *state
}

type state struct {
	Repos    map[string]*Repo
	Projects map[string]*Project // by node id
}

// Repo is a repository of the fake.
type Repo struct {
	Name        string
	NodeID      string
	HeadOID     string
	Issues      map[int]*Issue
	Next        int
	BranchDates map[string]time.Time
	BranchSHAs  map[string]string
	// CheckRuns by commit: each run's status and conclusion ("completed"/"success", "in_progress"/"").
	CheckRuns map[string][][2]string
	Commits   map[string]Commit
}

// Issue is an issue or pull request of the fake.
type Issue struct {
	ID             int64
	NodeID         string
	Number         int
	Title, Body    string
	State          string
	Labels         []string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ClosedAt       *time.Time
	IsPR           bool
	HeadRef        string
	HeadRepo       string
	HeadSHA        string // a pull request's head commit
	BaseRef        string // a pull request's base branch
	Author         string // a pull request's author (login)
	Files          []string
	MergedAt       *time.Time
	MergeCommit    string
	Reviews        []Review
	Comments       []Comment
	BlockedBy      []int64
	SubIssues      []int64
	LinkedBranches []string
	LabelEvents    []LabelEvent
	StatusEvents   []StatusEvent
}

// Comment is an issue comment of the fake.
type Comment struct {
	ID        int64
	Author    string // the login; empty for the coordinator's own
	Body      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// LabelEvent is a label added or removed.
type LabelEvent struct {
	Label string
	Added bool
	At    time.Time
	// Actor is the kind of account that made it; empty means "User".
	Actor string
	// Login is the account that made it: the token of the request, as tests name their accounts.
	Login string
}

// StatusEvent is a board Status change on an issue's timeline.
type StatusEvent struct {
	Project, Status, Actor string
	Automated              bool
	At                     time.Time
}

// Project is a board.
type Project struct {
	NodeID    string
	UpdatedAt time.Time
	Login     string
	Number    int
	Fields    map[string]Field // by field id
	Items     []*Item
}

// Field is a single-select field with its options (id → name).
type Field struct {
	Name    string
	Options map[string]string
}

// Item is a board item.
type Item struct {
	ID        string
	UpdatedAt time.Time
	ContentID string // the issue's node id
	Values    map[string]Value
}

// Value is a single-select value of an item.
type Value struct {
	OptionID  string
	UpdatedAt time.Time
}

// New starts a fake GitHub; Close it when done.
func New() *GitHub {
	g := &GitHub{state: &state{Repos: map[string]*Repo{}, Projects: map[string]*Project{}}, nextID: idBlock.Add(1_000_000)}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	return g
}

// URL is the fake's base URL.
func (g *GitHub) URL() string { return g.srv.URL }

// Close stops the fake.
func (g *GitHub) Close() { g.srv.Close() }

// AddRepo creates a repository.
func (g *GitHub) AddRepo(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state.Repos[name] = &Repo{Name: name, NodeID: "R_" + name, HeadOID: "0000000000000000000000000000000000000001",
		Issues: map[int]*Issue{}, Next: 1}
	g.record()
}

// SetCheckRuns sets a commit's check runs: each a status and a conclusion, e.g.
// {"completed", "failure"}; they are named "check 1", "check 2", … in order.
func (g *GitHub) SetCheckRuns(repo, sha string, runs ...[2]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.state.Repos[repo]
	if r.CheckRuns == nil {
		r.CheckRuns = map[string][][2]string{}
	}
	r.CheckRuns[sha] = runs
	g.record()
}

// AddIssue creates an issue directly (as the owner would) and returns its number.
func (g *GitHub) AddIssue(repo, title string, labels ...string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	is := g.newIssue(g.state.Repos[repo], title, "", labels)
	g.record()
	return is.Number
}

// AddProject creates a board with one single-select field per entry of fields (name → option
// names); field and option ids are "F_<name>" and "O_<name>_<option>".
func (g *GitHub) AddProject(nodeID, login string, number int, fields map[string][]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := &Project{NodeID: nodeID, Login: login, Number: number, UpdatedAt: time.Now(), Fields: map[string]Field{}}
	for name, opts := range fields {
		f := Field{Name: name, Options: map[string]string{}}
		for _, o := range opts {
			f.Options[OptionID(name, o)] = o
		}
		p.Fields[FieldID(name)] = f
	}
	g.state.Projects[nodeID] = p
	g.record()
}

// FieldID and OptionID are the ids the fake gives a field and an option.
func FieldID(name string) string        { return "F_" + name }
func OptionID(field, opt string) string { return "O_" + field + "_" + opt }

// SetLag makes reads show the state as it was d ago.
func (g *GitHub) SetLag(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lag = d
}

// FailNextWrites makes the next n writes fail with status, without applying them.
func (g *GitHub) FailNextWrites(n, status int) { g.addFaults(n, fault{kind: "status", status: status}) }

// DropNextReplies applies the next n writes and then drops the connection: the client cannot
// know whether they were applied.
func (g *GitHub) DropNextReplies(n int) { g.addFaults(n, fault{kind: "drop"}) }

// SecondaryLimitNextWrites refuses the next n writes with a secondary rate limit.
func (g *GitHub) SecondaryLimitNextWrites(n, retryAfterSeconds int) {
	g.addFaults(n, fault{kind: "secondary", retryAfter: retryAfterSeconds})
}

// GraphQLErrorNextWrites answers the next n writes with HTTP 200 and a GraphQL error of type typ
// ("" for an untyped one, as GitHub sends for internal errors), without applying them.
func (g *GitHub) GraphQLErrorNextWrites(n int, typ string) {
	g.addFaults(n, fault{kind: "gqlerror", gqlType: typ})
}

// SpendPrimaryLimit makes every reply say the primary limit is spent until reset, and refuses
// calls until then.
func (g *GitHub) SpendPrimaryLimit(reset time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limit = &primaryLimit{reset: reset}
}

func (g *GitHub) addFaults(n int, f fault) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for range n {
		g.faults = append(g.faults, f)
	}
}

// Effects returns the applied writes, in order.
func (g *GitHub) Effects() []Effect {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.effects)
}

// Issue returns a copy of an issue as it is now (no lag).
// AddComment puts a comment on an issue as if author had written it at a time.
func (g *GitHub) AddComment(repo string, number int, author, body string, at time.Time) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	is := g.state.Repos[repo].Issues[number]
	c := Comment{ID: g.id(), Author: author, Body: body, CreatedAt: at, UpdatedAt: at}
	is.Comments = append(is.Comments, c)
	return c.ID
}

func (g *GitHub) Issue(repo string, number int) Issue {
	g.mu.Lock()
	defer g.mu.Unlock()
	is := *g.state.Repos[repo].Issues[number]
	is.Labels = slices.Clone(is.Labels)
	is.Comments = slices.Clone(is.Comments)
	return is
}

// RemoveBlockedBy takes a "Blocked by" link off an issue, as the owner does in the browser.
func (g *GitHub) RemoveBlockedBy(repo string, number int, blockerID int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	is := g.state.Repos[repo].Issues[number]
	if i := slices.Index(is.BlockedBy, blockerID); i >= 0 {
		is.BlockedBy = slices.Delete(is.BlockedBy, i, i+1)
		is.UpdatedAt = time.Now()
	}
	g.record()
}

// ItemValue is the option name of a board item's field, now.
func (g *GitHub) ItemValue(projectNodeID, issueNodeID, field string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.state.Projects[projectNodeID]
	for _, it := range p.Items {
		if it.ContentID == issueNodeID {
			return p.Fields[FieldID(field)].Options[it.Values[FieldID(field)].OptionID]
		}
	}
	return ""
}

// ---- serving ----

func (g *GitHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	write := r.Method != http.MethodGet && !(r.URL.Path == "/graphql" && isGraphQLRead(body))

	g.mu.Lock()
	hook := g.readHook
	var before func()
	if bytes.Contains(body, []byte(`"operationName":"FastForward"`)) {
		before, g.beforeRefs = g.beforeRefs, nil
	}
	g.mu.Unlock()
	if before != nil {
		before()
	}
	if !write && hook != nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		hook(r)
	}
	g.mu.Lock()
	if !write && r.URL.RequestURI() == g.readFaultPath {
		status := g.readFaultStatus
		g.readFaultPath = ""
		g.mu.Unlock()
		writeJSON(w, status, map[string]string{"message": "injected read failure"})
		return
	}
	if location := g.readRedirects[r.URL.Path]; !write && location != "" {
		g.mu.Unlock()
		w.Header().Set("Location", location)
		writeJSON(w, http.StatusMovedPermanently, map[string]string{"message": "Moved Permanently"})
		return
	}
	if write {
		g.writes++
	}
	now := time.Now()
	w.Header().Set("Date", now.UTC().Format(http.TimeFormat))
	if g.limit != nil {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(g.limit.reset.Unix(), 10))
		if now.Before(g.limit.reset) {
			g.mu.Unlock()
			writeJSON(w, http.StatusForbidden, map[string]string{"message": "API rate limit exceeded"})
			return
		}
		g.limit = nil
	}
	var f *fault
	if write && len(g.faults) > 0 {
		f = &g.faults[0]
		g.faults = g.faults[1:]
	}
	if f != nil && f.kind == "status" {
		g.mu.Unlock()
		writeJSON(w, f.status, map[string]string{"message": "injected failure"})
		return
	}
	if f != nil && f.kind == "gqlerror" {
		g.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"data": nil,
			"errors": []map[string]string{{"type": f.gqlType, "message": "injected GraphQL error"}}})
		return
	}
	if f != nil && f.kind == "secondary" {
		g.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(f.retryAfter))
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "You have exceeded a secondary rate limit."})
		return
	}
	g.actor = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	status, out := g.route(r, body, write)
	g.mu.Unlock()

	if f != nil && f.kind == "drop" {
		// Applied; now lose the reply.
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}
	if p, ok := out.(pageOf); ok && p.next != "" {
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, g.srv.URL, p.next))
	}
	b, _ := json.Marshal(out)
	if r.Method == http.MethodGet && status == http.StatusOK {
		// GitHub hashes the body, not Link: an unchanged full page may gain a successor.
		sum := sha256.Sum256(b)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			g.mu.Lock()
			g.notModified++
			if g.omit304Link {
				w.Header().Del("Link")
			}
			g.mu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// view is the state reads see: the state as it was `lag` ago.
func (g *GitHub) view() *state {
	if g.lag == 0 {
		return g.state
	}
	cut := time.Now().Add(-g.lag)
	for i := len(g.history) - 1; i >= 0; i-- {
		if !g.history[i].at.After(cut) {
			return g.history[i].state
		}
	}
	if len(g.history) > 0 {
		return g.history[0].state
	}
	return g.state
}

// record keeps a copy of the state after a write, for lagging reads.
func (g *GitHub) record() {
	b, _ := json.Marshal(g.state)
	var cp state
	_ = json.Unmarshal(b, &cp)
	g.history = append(g.history, snapshot{at: time.Now(), state: &cp})
}

func (g *GitHub) effect(kind, repo string, number int, detail string) {
	defer func() { g.effects[len(g.effects)-1].Actor = g.actor }()
	g.effects = append(g.effects, Effect{Kind: kind, Repo: repo, Number: number, Detail: detail, At: time.Now()})
	g.record()
}

func (g *GitHub) id() int64 { g.nextID++; return g.nextID }

// idBlock gives each fake its own range of ids. GitHub's ids are unique across repositories, and
// the code relies on it (a link names its other issue by id); tests share one database, so fakes
// starting at 1 would collide there.
var idBlock atomic.Int64

func init() {
	var b [4]byte
	_, _ = rand.Read(b[:])
	idBlock.Store(int64(binary.BigEndian.Uint32(b[:])%1000) * 1_000_000_000) // apart from other test binaries too
}

func (g *GitHub) newIssue(repo *Repo, title, body string, labels []string) *Issue {
	now := time.Now()
	id := g.id()
	is := &Issue{ID: id, NodeID: fmt.Sprintf("I_%d", id), Number: repo.Next, Title: title, Body: body,
		State: "open", CreatedAt: now, UpdatedAt: now}
	repo.Next++
	for _, l := range labels {
		is.addLabel(l, now, "")
	}
	repo.Issues[is.Number] = is
	return is
}

func (is *Issue) addLabel(l string, now time.Time, by string) {
	if slices.Contains(is.Labels, l) {
		return
	}
	is.Labels = append(is.Labels, l)
	sort.Strings(is.Labels)
	is.LabelEvents = append(is.LabelEvents, LabelEvent{Label: l, Added: true, At: githubTime(now), Login: by})
	is.UpdatedAt = now
}

func (is *Issue) removeLabel(l string, now time.Time, by string) bool {
	i := slices.Index(is.Labels, l)
	if i < 0 {
		return false
	}
	is.Labels = slices.Delete(is.Labels, i, i+1)
	is.LabelEvents = append(is.LabelEvents, LabelEvent{Label: l, Added: false, At: githubTime(now), Login: by})
	is.UpdatedAt = now
	return true
}

func notFound() (int, any) { return http.StatusNotFound, map[string]string{"message": "Not Found"} }

// route dispatches a request; g.mu is held.
func (g *GitHub) route(r *http.Request, body []byte, write bool) (int, any) {
	if r.URL.Path == "/graphql" {
		return g.graphql(body)
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "repos" {
		return notFound()
	}
	repoName := parts[1] + "/" + parts[2]
	st := g.state
	if !write {
		st = g.view()
	}
	repo := st.Repos[repoName]
	if repo == nil {
		return notFound()
	}
	rest := parts[3:]
	now := time.Now()
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && len(rest) >= 2 && rest[0] == "compare":
		return compare(repo, strings.Join(rest[1:], "/"))
	case (r.Method == http.MethodPut && rest[0] == "pulls") || (r.Method == http.MethodPatch && rest[0] == "git"):
		return g.land(r, repo, rest, body)
	case r.Method == http.MethodGet && len(rest) >= 2 && rest[0] == "branches":
		at, ok := repo.BranchDates[strings.Join(rest[1:], "/")]
		if !ok {
			return notFound()
		}
		return http.StatusOK, map[string]any{"commit": map[string]any{"sha": repo.BranchSHAs[strings.Join(rest[1:], "/")], "commit": map[string]any{
			"committer": map[string]any{"date": at}}}}
	case r.Method == http.MethodGet && len(rest) == 1 && rest[0] == "issues":
		return g.listIssues(r, repo)
	case r.Method == http.MethodPost && len(rest) == 1 && rest[0] == "issues":
		var in struct {
			Title, Body string
			Labels      []string
		}
		_ = json.Unmarshal(body, &in)
		var raw map[string]json.RawMessage
		_ = json.Unmarshal(body, &raw)
		if l, ok := raw["labels"]; ok && string(l) == "null" { // as GitHub: 422
			return http.StatusUnprocessableEntity, map[string]string{"message": "Invalid request.\n\nFor 'properties/labels', nil is not an array."}
		}
		is := g.newIssue(repo, in.Title, in.Body, in.Labels)
		g.effect("issue", repoName, is.Number, in.Title)
		return http.StatusCreated, issueJSON(repoName, is)
	case r.Method == http.MethodGet && len(rest) == 2 && rest[0] == "issues" && rest[1] == "comments":
		var all []map[string]any
		since := parseTime(q.Get("since"))
		for _, is := range sortedIssues(repo) {
			for _, c := range is.Comments {
				if !c.UpdatedAt.Before(since) {
					all = append(all, commentJSON(repoName, is.Number, c))
				}
			}
		}
		sort.SliceStable(all, func(i, j int) bool {
			return all[i]["updated_at"].(time.Time).Before(all[j]["updated_at"].(time.Time))
		})
		return paginate(r, g.events(all))
	case rest[0] == "pulls" && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		return g.pulls(r, repo, rest, body)
	case r.Method == http.MethodGet && len(rest) == 3 && rest[0] == "commits" && rest[2] == "check-runs":
		runs := []map[string]any{}
		for i, c := range repo.CheckRuns[rest[1]] {
			runs = append(runs, map[string]any{"name": fmt.Sprintf("check %d", i+1), "status": c[0], "conclusion": c[1],
				"html_url": fmt.Sprintf("https://github.example/runs/%d", i+1),
				"output":   map[string]any{"title": c[1], "summary": ""}})
		}
		return http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": runs}
	}
	if len(rest) < 2 || rest[0] != "issues" {
		return notFound()
	}
	n, err := strconv.Atoi(rest[1])
	is := repo.Issues[n]
	if err != nil || is == nil {
		return notFound()
	}
	tail := strings.Join(rest[2:], "/")
	switch {
	case r.Method == http.MethodGet && tail == "":
		return http.StatusOK, issueJSON(repoName, is)
	case r.Method == http.MethodPatch && tail == "":
		var in struct {
			State       string `json:"state"`
			StateReason string `json:"state_reason"`
		}
		_ = json.Unmarshal(body, &in)
		if in.State != "" && in.State != is.State {
			is.State, is.UpdatedAt = in.State, now
			if in.State == "closed" {
				at := now
				is.ClosedAt = &at
			} else {
				is.ClosedAt = nil
			}
			g.effect("issue.state", repoName, n, in.State+":"+in.StateReason)
		}
		return http.StatusOK, issueJSON(repoName, is)
	case r.Method == http.MethodGet && tail == "parent":
		for rn, rp := range st.Repos {
			for _, parent := range rp.Issues {
				if slices.Contains(parent.SubIssues, is.ID) {
					return http.StatusOK, refJSON(rn, parent)
				}
			}
		}
		return notFound()
	case r.Method == http.MethodPost && tail == "labels":
		var in struct{ Labels []string }
		_ = json.Unmarshal(body, &in)
		for _, l := range in.Labels {
			if !slices.Contains(is.Labels, l) {
				is.addLabel(l, now, g.actor)
				g.effect("label.add", repoName, n, l)
			}
		}
		out := []map[string]string{}
		for _, l := range is.Labels {
			out = append(out, map[string]string{"name": l})
		}
		return http.StatusOK, out
	case r.Method == http.MethodDelete && strings.HasPrefix(tail, "labels/"):
		if !is.removeLabel(strings.TrimPrefix(tail, "labels/"), now, g.actor) {
			return notFound()
		}
		g.effect("label.remove", repoName, n, strings.TrimPrefix(tail, "labels/"))
		return http.StatusOK, []any{}
	case r.Method == http.MethodGet && tail == "comments":
		since := parseTime(q.Get("since"))
		var out []map[string]any
		for _, c := range is.Comments {
			if !c.UpdatedAt.Before(since) {
				out = append(out, commentJSON(repoName, n, c))
			}
		}
		return paginate(r, out)
	case r.Method == http.MethodPost && tail == "comments":
		var in struct{ Body string }
		_ = json.Unmarshal(body, &in)
		c := Comment{ID: g.id(), Body: in.Body, CreatedAt: now, UpdatedAt: now}
		is.Comments = append(is.Comments, c)
		is.UpdatedAt = now
		g.effect("comment", repoName, n, in.Body)
		return http.StatusCreated, commentJSON(repoName, n, c)
	case tail == "dependencies/blocked_by" || tail == "sub_issues":
		list := &is.BlockedBy
		kind, key := "blocked_by", "issue_id"
		if tail == "sub_issues" {
			list, kind, key = &is.SubIssues, "sub_issue", "sub_issue_id"
		}
		if r.Method == http.MethodGet {
			var out []map[string]any
			for _, id := range *list {
				if rn, other := findByID(st, id); other != nil {
					out = append(out, refJSON(rn, other))
				}
			}
			return paginate(r, out)
		}
		var in map[string]int64
		_ = json.Unmarshal(body, &in)
		if slices.Contains(*list, in[key]) {
			return http.StatusUnprocessableEntity, map[string]any{"message": "Validation Failed",
				"errors": []map[string]string{{"message": "Content already exists in this project"}}}
		}
		*list = append(*list, in[key])
		g.effect(kind, repoName, n, strconv.FormatInt(in[key], 10))
		return http.StatusCreated, map[string]any{}
	case r.Method == http.MethodGet && tail == "dependencies/blocking":
		var out []map[string]any
		for rn, rp := range st.Repos {
			for _, other := range rp.Issues {
				if slices.Contains(other.BlockedBy, is.ID) {
					out = append(out, refJSON(rn, other))
				}
			}
		}
		return paginate(r, out)
	}
	return notFound()
}

func (g *GitHub) listIssues(r *http.Request, repo *Repo) (int, any) {
	q := r.URL.Query()
	since := parseTime(q.Get("since"))
	var list []*Issue
	for _, is := range sortedIssues(repo) {
		if !is.UpdatedAt.Before(since) {
			list = append(list, is)
		}
	}
	key := func(is *Issue) time.Time { return is.CreatedAt }
	if q.Get("sort") == "updated" {
		key = func(is *Issue) time.Time { return is.UpdatedAt }
	}
	sort.SliceStable(list, func(i, j int) bool {
		if q.Get("direction") == "asc" {
			return key(list[i]).Before(key(list[j]))
		}
		return key(list[i]).After(key(list[j]))
	})
	out := make([]map[string]any, 0, len(list))
	for _, is := range list {
		out = append(out, issueJSON(repo.Name, is))
	}
	return paginate(r, out)
}

func sortedIssues(repo *Repo) []*Issue {
	out := make([]*Issue, 0, len(repo.Issues))
	for _, is := range repo.Issues {
		out = append(out, is)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out
}

func findByID(st *state, id int64) (string, *Issue) {
	for rn, rp := range st.Repos {
		for _, is := range rp.Issues {
			if is.ID == id {
				return rn, is
			}
		}
	}
	return "", nil
}

func issueJSON(repo string, is *Issue) map[string]any {
	labels := []map[string]string{}
	for _, l := range is.Labels {
		labels = append(labels, map[string]string{"name": l})
	}
	m := map[string]any{"id": is.ID, "node_id": is.NodeID, "number": is.Number, "title": is.Title,
		"body": is.Body, "state": is.State, "labels": labels, "created_at": is.CreatedAt, "updated_at": is.UpdatedAt, "closed_at": is.ClosedAt,
		"html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repo, is.Number)}
	if is.IsPR {
		m["pull_request"] = map[string]any{}
	}
	return m
}

func commentJSON(repo string, number int, c Comment) map[string]any {
	return map[string]any{"id": c.ID, "user": map[string]string{"login": c.Author}, "body": c.Body, "created_at": c.CreatedAt, "updated_at": c.UpdatedAt,
		"issue_url": fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", repo, number)}
}

func refJSON(repo string, is *Issue) map[string]any {
	return map[string]any{"id": is.ID, "number": is.Number, "state": is.State, "updated_at": is.UpdatedAt, "closed_at": is.ClosedAt,
		"html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repo, is.Number)}
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// paginate serves one page (per_page, page) with a Link header to the next.
func paginate(r *http.Request, all []map[string]any) (int, any) {
	q := r.URL.Query()
	per, _ := strconv.Atoi(q.Get("per_page"))
	if per <= 0 {
		per = 30
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page <= 0 {
		page = 1
	}
	start, end := min((page-1)*per, len(all)), min(page*per, len(all))
	next := ""
	if end < len(all) {
		u := *r.URL
		nq := u.Query()
		nq.Set("page", strconv.Itoa(page+1))
		u.RawQuery = nq.Encode()
		next = u.RequestURI()
	}
	out := all[start:end]
	if out == nil {
		out = []map[string]any{}
	}
	return http.StatusOK, pageOf{items: out, next: next}
}

// pageOf carries a page and its next link out of route; serve writes the Link header.
type pageOf struct {
	items []map[string]any
	next  string
}

func (p pageOf) MarshalJSON() ([]byte, error) { return json.Marshal(p.items) }

// githubTime is a time as GitHub's API gives it: to the second. Timestamps the coordinator compares
// with the Date header of a reply (also to the second) must be no finer, or the coordinator's own
// write would look later than its confirmation (DESIGN §1).
func githubTime(t time.Time) time.Time { return t.Truncate(time.Second) }
