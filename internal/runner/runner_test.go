package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/white07S/coordinator-core/internal/dispatch"
	"github.com/white07S/coordinator-core/internal/splits"
)

// coordinator is a fake of the runner's API: it hands out queued actions once, and records what
// the runner reports.
type coordinator struct {
	mu        sync.Mutex
	queue     []dispatch.Action
	orphans   []string
	proposals []splits.Job
	got       []dispatch.SyncRequest
	down      bool
	repros    []dispatch.Reproduction
}

func (c *coordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer runner-token" || r.URL.Path != "/runner/v1/sync" {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	if c.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	var req dispatch.SyncRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	c.got = append(c.got, req)
	_ = json.NewEncoder(w).Encode(dispatch.SyncResponse{Actions: c.queue, Orphans: c.orphans, Reproductions: c.repros, Proposals: c.proposals})
	c.queue, c.orphans, c.repros, c.proposals = nil, nil, nil, nil
}

func (c *coordinator) reports() (sessions []dispatch.SessionReport, done []dispatch.DoneReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.got {
		sessions = append(sessions, r.Sessions...)
		done = append(done, r.Done...)
	}
	c.got = nil
	return
}

// tool is a fake Tool.
type tool struct {
	started, stopped []string
	prompt           string
	alive            map[string]bool
	failStart        error
	failStop         bool
}

func (t *tool) Start(_ context.Context, s Spec) (Handle, error) {
	if t.failStart != nil {
		return nil, t.failStart
	}
	t.started = append(t.started, s.SessionID+"@"+s.Worktree)
	t.prompt = s.Payload.Prompt
	t.alive[s.SessionID] = true
	return Handle{"tmux": "coord-" + s.Payload.Worktree}, nil
}

func (t *tool) Status(_ context.Context, id string, _ Handle) (State, error) {
	if t.alive[id] {
		return State{Alive: true, Activity: "busy"}, nil
	}
	return State{Alive: false, Reason: "session ended: exit"}, nil
}

func (t *tool) Stop(_ context.Context, id string, h Handle) (Handle, error) {
	if t.failStop {
		return h, errors.New("tmux: can't find pane")
	}
	t.stopped = append(t.stopped, id)
	return h, nil
}

// git is a fake of git: it records commands, and fails `fetch` while noBranch is set.
type git struct {
	calls    []string
	noBranch bool
	worktree string // the folder `worktree add` makes
	head     string // the worktree's branch
}

func (g *git) run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	g.calls = append(g.calls, line)
	switch {
	case strings.Contains(line, " fetch ") && g.noBranch:
		return nil, errors.New("couldn't find remote ref")
	case strings.Contains(line, "rev-parse --abbrev-ref HEAD"), strings.HasSuffix(line, "rev-parse HEAD"):
		return []byte(g.head + "\n"), nil
	case strings.Contains(line, "rev-parse --verify"):
		return nil, errors.New("no local branch")
	case strings.Contains(line, "worktree add"):
		return nil, os.MkdirAll(g.worktree, 0o755)
	case strings.Contains(line, "worktree remove"):
		return nil, os.RemoveAll(g.worktree)
	}
	return nil, nil
}

type fixture struct {
	co     *coordinator
	tool   *tool
	git    *git
	r      *Runner
	srv    *httptest.Server
	trees  string
	action dispatch.Action
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{co: &coordinator{}, tool: &tool{alive: map[string]bool{}}, trees: t.TempDir()}
	f.srv = httptest.NewServer(f.co)
	t.Cleanup(f.srv.Close)
	f.git = &git{worktree: filepath.Join(f.trees, "coordinator-84"), head: "84-x-f1-abc"}
	f.r = &Runner{URL: f.srv.URL, Token: func() (string, error) { return "runner-token", nil },
		Tools: map[string]Tool{"claude": f.tool}, Worktrees: f.trees, Checkouts: map[string]string{"acme/coordinator": "/co"},
		StateDir: t.TempDir(), Git: f.git.run}
	f.action = dispatch.Action{ID: 7, Kind: "start", SessionID: "11111111-1111-4111-8111-111111111111", Payload: dispatch.Payload{
		Provider: "claude", Repo: "acme/coordinator", Issue: 84, Branch: "84-x-f1-abc", Worktree: "coordinator-84", Prompt: "go"}}
	return f
}

func (f *fixture) round(t *testing.T) {
	t.Helper()
	if err := f.r.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A start: the worktree on the claim's branch (fetched, a tracking branch made), the session
// started in it, the outcome reported in the same round with the tool's handle, and the session
// kept across a restart of the runner.
func TestRunnerStarts(t *testing.T) {
	f := newFixture(t)
	f.co.queue = []dispatch.Action{f.action}
	f.round(t)
	_, done := f.co.reports()
	if len(done) != 1 || !done[0].OK || done[0].Result["tmux"] != "coord-coordinator-84" {
		t.Fatalf("done %+v", done)
	}
	want := []string{"git -C /co worktree prune", "git -C /co fetch -q origin 84-x-f1-abc", "git -C /co rev-parse --verify -q refs/heads/84-x-f1-abc",
		"git -C /co worktree add --track -b 84-x-f1-abc " + f.git.worktree + " origin/84-x-f1-abc",
		"git -C " + f.git.worktree + " ls-files -z -- .coordinator-worker"}
	if strings.Join(f.git.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("git:\n%s", strings.Join(f.git.calls, "\n"))
	}
	if len(f.tool.started) != 1 || f.tool.started[0] != f.action.SessionID+"@"+f.git.worktree {
		t.Fatalf("started %v", f.tool.started)
	}
	if f.tool.prompt != f.action.Payload.Prompt {
		t.Fatalf("changed prompt without a build host: %q", f.tool.prompt)
	}
	again := &Runner{URL: f.srv.URL, Token: f.r.Token, Tools: f.r.Tools, Worktrees: f.trees, Checkouts: f.r.Checkouts, StateDir: f.r.StateDir, Git: f.git.run}
	f.co.queue = []dispatch.Action{f.action} // handed out again (the report was lost)
	if err := again.Round(context.Background()); err != nil {
		t.Fatal(err)
	}
	sessions, done := f.co.reports()
	if len(f.tool.started) != 1 || len(done) != 1 || !done[0].OK || len(sessions) == 0 || !sessions[0].Alive {
		t.Fatalf("after a restart: started %v, done %+v, sessions %+v", f.tool.started, done, sessions)
	}
}

// A branch not on GitHub yet: the start is retried; no checkout: it fails for good.
func TestRunnerStartRetries(t *testing.T) {
	f := newFixture(t)
	f.git.noBranch = true
	f.co.queue = []dispatch.Action{f.action}
	f.round(t)
	if _, done := f.co.reports(); len(done) != 1 || done[0].OK || !done[0].Retry || len(f.tool.started) != 0 {
		t.Fatalf("done %+v", done)
	}
	a := f.action
	a.Payload.Repo = "acme/elsewhere"
	f.co.queue = []dispatch.Action{a}
	f.round(t)
	if _, done := f.co.reports(); len(done) != 1 || done[0].OK || done[0].Retry || !strings.Contains(done[0].Error, "no checkout") {
		t.Fatalf("done %+v", done)
	}
	a = f.action
	a.Payload.Worktree = "../escape"
	f.co.queue = []dispatch.Action{a}
	f.round(t)
	if _, done := f.co.reports(); len(done) != 1 || done[0].OK || !strings.Contains(done[0].Error, "bad worktree") {
		t.Fatalf("done %+v", done)
	}
}

// A session that is gone is reported once and forgotten; end and orphans stop sessions; cleanup
// removes the worktree. Reports are kept while the coordinator cannot be reached.
func TestRunnerReportsAndStops(t *testing.T) {
	f := newFixture(t)
	f.co.queue = []dispatch.Action{f.action}
	f.round(t)
	f.co.reports()
	f.tool.failStop = true // an end that fails is retried, not reported done
	f.co.queue = []dispatch.Action{{ID: 8, Kind: "end", SessionID: f.action.SessionID, Payload: dispatch.Payload{Provider: "claude"}}}
	f.round(t)
	if _, done := f.co.reports(); len(done) != 1 || done[0].OK || !done[0].Retry {
		t.Fatalf("a failed end: %+v", done)
	}
	f.tool.failStop = false
	f.co.queue = []dispatch.Action{{ID: 8, Kind: "end", SessionID: f.action.SessionID, Payload: dispatch.Payload{Provider: "claude"}}}
	f.round(t)
	if len(f.tool.stopped) != 1 {
		t.Fatalf("stopped %v", f.tool.stopped)
	}
	f.co.orphans = []string{f.action.SessionID}
	f.round(t)
	if len(f.tool.stopped) != 2 {
		t.Fatalf("orphan not stopped: %v", f.tool.stopped)
	}
	f.tool.alive[f.action.SessionID] = false
	f.co.down = true
	if err := f.r.Round(context.Background()); err == nil {
		t.Fatal("a refused sync must be an error")
	}
	f.co.down = false
	f.co.reports()
	f.round(t)
	sessions, _ := f.co.reports()
	if len(sessions) != 1 || sessions[0].Alive || sessions[0].Reason != "session ended: exit" {
		t.Fatalf("sessions %+v", sessions)
	}
	f.round(t)
	if sessions, _ := f.co.reports(); len(sessions) != 0 {
		t.Fatalf("reported after it was forgotten: %+v", sessions)
	}
	// A worktree on another branch (a later claim of the issue, or the owner's) is left alone.
	f.git.head = "84-y-f2-def"
	f.co.queue = []dispatch.Action{{ID: 9, Kind: "cleanup", SessionID: f.action.SessionID, Payload: f.action.Payload}}
	f.round(t)
	if _, err := os.Stat(f.git.worktree); err != nil {
		t.Fatal("another claim's worktree removed")
	}
	f.co.reports()
	f.git.head = "84-x-f1-abc"
	f.co.queue = []dispatch.Action{{ID: 9, Kind: "cleanup", SessionID: f.action.SessionID, Payload: f.action.Payload}}
	f.round(t)
	if _, err := os.Stat(f.git.worktree); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("worktree kept")
	}
	if _, done := f.co.reports(); len(done) != 1 || !done[0].OK {
		t.Fatalf("done %+v", done)
	}
}

// discovering is a tool that can list its sessions.
type discovering struct {
	*tool
	found map[string]Handle
}

func (d discovering) Discover(context.Context) (map[string]Handle, error) { return d.found, nil }

// A session the runner lost track of (a crash before it saved its state) is adopted and reported,
// so the coordinator keeps it or calls it an orphan; a start handed out again is not repeated.
func TestRunnerAdopts(t *testing.T) {
	f := newFixture(t)
	f.tool.alive[f.action.SessionID] = true
	f.r.Tools["claude"] = discovering{f.tool, map[string]Handle{f.action.SessionID: {"tmux": "coord-coordinator-84-" + f.action.SessionID}}}
	f.co.queue = []dispatch.Action{f.action}
	f.round(t)
	sessions, done := f.co.reports()
	if len(f.tool.started) != 0 || len(done) != 1 || !done[0].OK || len(sessions) == 0 || sessions[0].SessionID != f.action.SessionID {
		t.Fatalf("started %v, done %+v, sessions %+v", f.tool.started, done, sessions)
	}
}
