package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// fakeRun records the commands, and answers has-session and agents as told.
type fakeRun struct {
	calls  [][]string
	alive  bool
	agents string
	broken bool   // tmux cannot be asked at all
	ls     string // list-sessions' answer
	pane   string // capture-pane's answer
	blind  bool   // capture-pane fails
	nokill bool   // kill-session fails
}

func (f *fakeRun) run(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if len(args) > 2 && args[0] == "-L" { // the workers' server: the command follows
		args = args[2:]
	}
	if len(env) > 0 {
		return nil, errors.New("no environment is passed on a command line")
	}
	switch {
	case f.broken:
		return nil, errors.New("exec: \"tmux\": executable file not found in $PATH")
	case len(args) > 0 && args[0] == "list-sessions":
		return []byte(f.ls), nil
	case len(args) > 0 && args[0] == "has-session" && !f.alive:
		return nil, errors.New("can't find session: " + args[len(args)-1])
	case len(args) > 0 && args[0] == "kill-session" && f.nokill:
		return nil, errors.New("server exited unexpectedly")
	case len(args) > 0 && args[0] == "capture-pane" && f.blind:
		return nil, errors.New("capture-pane failed")
	case len(args) > 0 && args[0] == "capture-pane":
		return []byte(f.pane), nil
	case len(args) > 0 && args[0] == "agents":
		return []byte(f.agents), nil
	}
	return nil, nil
}

func claude(t *testing.T, f *fakeRun) *Claude {
	return &Claude{Command: "claude", Tmux: "tmux", Self: "/usr/local/bin/coordinator it's", StateDir: t.TempDir(),
		MCPURL: "http://127.0.0.1:8536/mcp", MCPToken: func() (string, error) { return "mcp-secret", nil },
		GitHubToken: func() (string, error) { return "gh-secret", nil }, Run: f.run, Home: "/home/x", EndGrace: time.Minute}
}

// workerSpec is a worker's start in an existing worktree (the start makes folders there).
func workerSpec(t *testing.T) Spec {
	return Spec{SessionID: "22222222-2222-4222-8222-222222222222", Worktree: testWorktree(t, "coordinator-84"),
		Payload: dispatch.Payload{Remote: "coordinator#84", Worktree: "coordinator-84", Model: "sonnet", Effort: "high",
			Prompt: "do it; rm -rf ~ $(id) `x` 'q'"}}
}

func testWorktree(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	// With the private folder the runner makes before a worker starts.
	if err := os.MkdirAll(filepath.Join(dir, workerDir), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The start is one tmux command given as arguments: the session id, remote control by the issue,
// the model and effort, the settings (the hook, and GH_TOKEN with git over HTTPS) and the MCP
// configuration in the session's own 0600 files, the prompt in one too. Neither the prompt nor a
// token is on tmux's command line.
func TestClaudeStart(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{}
	c := claude(t, f)
	h, err := c.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(c.StateDir, "sessions", spec.SessionID)
	want := []string{"tmux", "new-session", "-d", "-s", "coord-coordinator-84-22222222-2222-4222-8222-222222222222", "-c", spec.Worktree, "--",
		"/bin/sh", "-c", promptScript, "sh", filepath.Join(dir, "prompt.txt"), "claude", "--session-id", spec.SessionID, "--remote-control", "coordinator#84", "--model", "sonnet", "--effort", "high",
		"--dangerously-skip-permissions", "--settings", filepath.Join(dir, "settings.json"), "--strict-mcp-config",
		"--mcp-config", filepath.Join(dir, "mcp.json"), "--"}
	if len(f.calls) != 2 || strings.Join(f.calls[0], " ") != "tmux has-session -t ="+want[4] ||
		strings.Join(f.calls[1], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("command:\n%q\nwant\n%q", f.calls, want)
	}
	for _, a := range f.calls[1] {
		if strings.Contains(a, "secret") {
			t.Fatalf("a token on the command line: %q", a)
		}
	}
	if h["tmux"] != "coord-coordinator-84-22222222-2222-4222-8222-222222222222" ||
		!strings.HasPrefix(h["transcript"], "/home/x/.claude/projects/-") ||
		!strings.HasSuffix(h["transcript"], "-coordinator-84/"+spec.SessionID+".jsonl") {
		t.Fatalf("handle %v", h)
	}
	var settings struct {
		Env   map[string]string `json:"env"`
		Hooks map[string][]struct {
			Hooks []struct{ Command string } `json:"hooks"`
		} `json:"hooks"`
	}
	b, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err := json.Unmarshal(b, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Env["GH_TOKEN"] != "gh-secret" || settings.Env["GIT_SSH_COMMAND"] != "false" ||
		settings.Env["GIT_CONFIG_VALUE_0"] != "git@github.com:" ||
		settings.Hooks["SessionEnd"][0].Hooks[0].Command != `'/usr/local/bin/coordinator it'\''s' runner-hook session-end '`+c.StateDir+`'` {
		t.Fatalf("settings %s", b)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "mcp.json"))
	if !strings.Contains(string(b), `"Authorization": "Bearer mcp-secret"`) || !strings.Contains(string(b), `"url": "http://127.0.0.1:8536/mcp"`) {
		t.Fatalf("mcp %s", b)
	}
	if b, _ = os.ReadFile(filepath.Join(dir, "prompt.txt")); string(b) != spec.Payload.Prompt {
		t.Fatalf("prompt %q", b)
	}
	for _, name := range []string{"settings.json", "mcp.json", "prompt.txt"} {
		if st, _ := os.Stat(filepath.Join(dir, name)); st.Mode().Perm() != 0o600 {
			t.Fatalf("%s is %v", name, st.Mode())
		}
	}
	none := spec
	none.Payload.Model, none.Payload.Effort = "", ""
	f.calls = nil
	if _, err := c.Start(context.Background(), none); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.calls[1], " "), "--model") || strings.Contains(strings.Join(f.calls[1], " "), "--effort") {
		t.Fatalf("flags for the tool's default: %q", f.calls[1])
	}
	// Started before (a crash before the runner saved it, or a lost report): adopted, not started twice.
	f.alive, f.calls = true, nil
	if h2, err := c.Start(context.Background(), spec); err != nil || h2["tmux"] != h["tmux"] || len(f.calls) != 1 {
		t.Fatalf("a live session started again: %v %v %q", h2, err, f.calls)
	}
}

// tmux that cannot be asked is no sign that a session is gone; the coord- sessions are found by
// their full session id.
func TestClaudeTmuxErrorsAndDiscover(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{broken: true}
	c := claude(t, f)
	if _, err := c.Status(context.Background(), spec.SessionID, Handle{"tmux": "coord-x-" + spec.SessionID}); err == nil {
		t.Fatal("a tmux failure read as a gone session")
	}
	f.broken = false
	f.ls = "coord-coordinator-84-" + spec.SessionID + "\nmine\ncoord-short-22222222\n"
	found, err := c.Discover(context.Background())
	if err != nil || len(found) != 1 || found[spec.SessionID]["tmux"] != "coord-coordinator-84-"+spec.SessionID {
		t.Fatalf("%v %v", found, err)
	}
}

// Alive with tmux, busy or idle by `claude agents`; gone with the hook's reason; asked to end,
// it is killed after the grace.
func TestClaudeStatusAndStop(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{alive: true, agents: `[{"sessionId":"x","status":"busy"},{"sessionId":"22222222-2222-4222-8222-222222222222","status":"idle"}]`}
	c := claude(t, f)
	h := Handle{"tmux": "coord-coordinator-84-22222222-2222-4222-8222-222222222222"}
	if st, err := c.Status(context.Background(), spec.SessionID, h); err != nil || !st.Alive || st.Activity != "idle" {
		t.Fatalf("%+v %v", st, err)
	}
	h2, err := c.Stop(context.Background(), spec.SessionID, h)
	if err != nil || h2["stop_at"] == "" {
		t.Fatalf("%v %v", h2, err)
	}
	last := f.calls[len(f.calls)-1]
	if strings.Join(last, " ") != "tmux send-keys -t =coord-coordinator-84-22222222-2222-4222-8222-222222222222: /exit Enter" {
		t.Fatalf("stop %q", last)
	}
	h2["stop_at"] = time.Now().Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	if _, err := c.Status(context.Background(), spec.SessionID, h2); err != nil {
		t.Fatal(err)
	}
	if last := f.calls[len(f.calls)-1]; strings.Join(last, " ") != "tmux kill-session -t =coord-coordinator-84-22222222-2222-4222-8222-222222222222" {
		t.Fatalf("not killed after the grace: %q", last)
	}
	if err := Hook(c.StateDir, []byte(`{"session_id":"22222222-2222-4222-8222-222222222222","reason":"prompt_input_exit"}`)); err != nil {
		t.Fatal(err)
	}
	f.alive = false
	if st, _ := c.Status(context.Background(), spec.SessionID, h); st.Alive || st.Reason != "session ended: prompt_input_exit" {
		t.Fatalf("%+v", st)
	}
	if err := Hook(c.StateDir, []byte(`{"session_id":"../../etc/passwd"}`)); err == nil {
		t.Fatal("a session id that is no uuid was accepted")
	}
}

// A worker's turn that ends with background work left is reported waiting, though `claude agents`
// says busy, until the session takes a turn up again.
func TestClaudeWaitingOnBackgroundWork(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{agents: `[]`}
	c := claude(t, f)
	h, err := c.Start(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	b, err := os.ReadFile(filepath.Join(c.StateDir, "sessions", spec.SessionID, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &settings); err != nil {
		t.Fatal(err)
	}
	command := func(event string) string {
		if len(settings.Hooks[event]) != 1 {
			t.Fatalf("no %s hook: %s", event, b)
		}
		return settings.Hooks[event][0].Hooks[0].Command
	}
	if !strings.HasSuffix(command("Stop"), ` runner-hook stop '`+c.StateDir+`'`) {
		t.Fatalf("stop hook %q", command("Stop"))
	}

	f.alive = true
	activity := func(agents, want string) {
		t.Helper()
		f.agents = `[{"sessionId":"` + spec.SessionID + `","status":"` + agents + `"}]`
		if st, err := c.Status(context.Background(), spec.SessionID, h); err != nil || st.Activity != want {
			t.Fatalf("agents %s: %+v %v, want %s", agents, st, err, want)
		}
	}
	stop := func(tasks string) {
		t.Helper()
		if err := StopHook(c.StateDir, []byte(`{"session_id":"`+spec.SessionID+`","background_tasks":`+tasks+`}`)); err != nil {
			t.Fatal(err)
		}
	}
	activity("busy", "busy")
	stop(`[{"type":"shell"}]`)
	activity("busy", "waiting")
	activity("idle", "idle")
	for _, event := range []string{"UserPromptSubmit", "PreToolUse"} {
		stop(`[{"type":"shell"}]`)
		if out, err := exec.Command("/bin/sh", "-c", command(event)).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", event, err, out)
		}
		activity("busy", "busy")
	}
	stop(`[{"type":"shell"}]`)
	stop(`[]`)
	activity("busy", "busy")
	if err := StopHook(c.StateDir, []byte(`{"session_id":"../../etc/passwd","background_tasks":[1]}`)); err == nil {
		t.Fatal("a session id that is no uuid was accepted")
	}
}

// With a socket, every tmux call goes to the workers' own server, never the owner's.
func TestClaudeTmuxSocket(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{agents: `[]`}
	c := claude(t, f)
	c.Socket = "coordinator"
	if _, err := c.Start(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	f.alive = true
	h := Handle{"tmux": "coord-coordinator-84-" + spec.SessionID}
	_, _ = c.Status(context.Background(), spec.SessionID, h)
	_, _ = c.Stop(context.Background(), spec.SessionID, h)
	_, _ = c.Discover(context.Background())
	n := 0
	for _, call := range f.calls {
		if call[0] != "tmux" {
			continue
		}
		n++
		if len(call) < 3 || call[1] != "-L" || call[2] != "coordinator" {
			t.Fatalf("a tmux call on the default server: %q", call)
		}
	}
	if n < 5 {
		t.Fatalf("only %d tmux calls: %q", n, f.calls)
	}
}

// In a public repository a worker commits as the public identity, and Claude Code adds no
// attribution of its own; elsewhere neither.
func TestClaudeStartInAPublicRepository(t *testing.T) {
	spec := workerSpec(t)
	settings := func(public *dispatch.Identity) map[string]any {
		f := &fakeRun{}
		c := claude(t, f)
		p := spec
		p.Payload.Public = public
		if _, err := c.Start(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(c.StateDir, "sessions", p.SessionID, "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		var s map[string]any
		if err := json.Unmarshal(b, &s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := settings(&dispatch.Identity{Name: "acme", Email: "1+acme@users.noreply.github.com"})
	env := s["env"].(map[string]any)
	if env["GIT_AUTHOR_NAME"] != "acme" || env["GIT_COMMITTER_EMAIL"] != "1+acme@users.noreply.github.com" ||
		mustJSON(s["attribution"]) != `{"commit":"","pr":"","sessionUrl":false}` || env["GH_TOKEN"] != "gh-secret" {
		t.Fatalf("public settings %v", s)
	}
	s = settings(nil)
	if env := s["env"].(map[string]any); env["GIT_AUTHOR_NAME"] != nil || s["attribution"] != nil {
		t.Fatalf("private settings %v", s)
	}
}

// A prompt far over tmux's command limit starts, through a real tmux, and reaches the tool
// whole, as its last argument, with nothing in it read by the shell. Over the budget, which is
// near what Linux takes in one argument, the tool is told to read the prompt's file instead.
func TestClaudeStartLongPrompt(t *testing.T) {
	t.Run("within the budget", func(t *testing.T) { startLongPrompt(t, dispatch.MaxPrompt/32) })
	t.Run("over one argument", func(t *testing.T) { startLongPrompt(t, dispatch.MaxPrompt/8) })
}

func startLongPrompt(t *testing.T, lines int) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("no tmux")
	}
	dir := t.TempDir()
	got, tool := filepath.Join(dir, "got"), filepath.Join(dir, "tool")
	script := "#!/bin/sh\nfor last; do :; done\nprintf %s \"$last\" > '" + got + ".tmp' && mv '" + got + ".tmp' '" + got + "'\n"
	if err := os.WriteFile(tool, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	c := claude(t, &fakeRun{})
	c.Command, c.Tmux, c.Run, c.Socket = tool, tmux, Exec, fmt.Sprintf("coord-test-%d", os.Getpid())
	t.Cleanup(func() { _, _ = c.tmux(context.Background(), "kill-server") })
	long := workerSpec(t)
	long.Worktree = dir
	if err := os.Mkdir(filepath.Join(dir, workerDir), 0o700); err != nil {
		t.Fatal(err)
	}
	long.buildHint = "\n\nUse the build command."
	long.Payload.Prompt = strings.Repeat("- `x` $(id) 'q' \"d\" é\n", lines) + "end" + long.buildHint
	if len(long.Payload.Prompt) < 48<<10 {
		t.Fatalf("only %d bytes", len(long.Payload.Prompt))
	}
	if _, err := c.Start(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, err := os.ReadFile(got)
		if err == nil {
			if len(long.Payload.Prompt) > dispatch.MaxPrompt {
				file := filepath.Join(c.StateDir, "sessions", long.SessionID, "prompt.txt")
				whole, err := os.ReadFile(file)
				if err != nil || string(whole) != long.Payload.Prompt || len(b) > 1000 || !strings.Contains(string(b), file) || !strings.Contains(string(b), long.buildHint) {
					t.Fatalf("the tool got %d bytes, the file holds %d (%v)", len(b), len(whole), err)
				}
				return
			}
			if string(b) != long.Payload.Prompt {
				t.Fatalf("the tool got %d bytes of %d", len(b), len(long.Payload.Prompt))
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the tool never ran")
		}
	}
}
