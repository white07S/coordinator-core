package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

var reviewHead = strings.Repeat("a", 40)

func reviewPayload() dispatch.Payload {
	return dispatch.Payload{Provider: "claude", Repo: "acme/coordinator", Issue: 84, Worktree: "review-coordinator-90-aaaaaaa-11111111",
		Remote: "coordinator#90 review", Model: "opus", Prompt: "review it",
		Review: &dispatch.ReviewSpec{ID: "r1", Pull: 90, Head: reviewHead, Base: "main", URL: "http://127.0.0.1:8536/review", Token: "review-secret"}}
}

// A review's worktree is new and detached at the reviewed head, never the worker's: the pull
// request's head and the base are fetched, the commit checked, and the folder made. Its cleanup
// removes it only while it is at that head. A head that is not a commit id is refused.
func TestRunnerReviewWorktree(t *testing.T) {
	f := newFixture(t)
	f.git.worktree = filepath.Join(f.trees, "review-coordinator-90-aaaaaaa-11111111")
	a := f.action
	a.Payload = reviewPayload()
	f.co.queue = []dispatch.Action{a}
	f.round(t)
	_, done := f.co.reports()
	if len(done) != 1 || !done[0].OK {
		t.Fatalf("done %+v", done)
	}
	want := []string{"git -C /co worktree prune",
		"git -C /co fetch -q origin refs/pull/90/head +refs/heads/main:refs/remotes/origin/main",
		"git -C /co cat-file -e " + reviewHead + "^{commit}",
		"git -C /co worktree add --detach " + f.git.worktree + " " + reviewHead}
	if strings.Join(f.git.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("git:\n%s", strings.Join(f.git.calls, "\n"))
	}
	if len(f.tool.started) != 1 || f.tool.started[0] != a.SessionID+"@"+f.git.worktree {
		t.Fatalf("started %v", f.tool.started)
	}
	f.git.calls, f.git.head = nil, reviewHead
	if err := f.r.removeReviewWorktree(context.Background(), a.Payload); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.git.worktree); !os.IsNotExist(err) {
		t.Fatalf("not removed: %v %q", err, f.git.calls)
	}

	bad := reviewPayload()
	bad.Review.Head = "main; rm -rf /"
	if _, _, err := f.r.reviewWorktree(context.Background(), bad); err == nil {
		t.Fatal("a head that is not a commit id")
	}
	bad = reviewPayload()
	bad.Worktree = "coordinator-84" // the worker's
	if _, _, err := f.r.reviewWorktree(context.Background(), bad); err == nil {
		t.Fatal("a review in a worker's worktree")
	}
}

// checkReviewerEnv checks what every reviewer's environment has: ReviewEnv, and temporary files
// and build output in the review's private folder priv, in its worktree.
func checkReviewerEnv(t *testing.T, worktree, priv string, env map[string]string) {
	t.Helper()
	if filepath.Dir(priv) != worktree || !strings.HasPrefix(filepath.Base(priv), ".coordinator-review-") || !isDir(priv) {
		t.Fatalf("its folder %q", priv)
	}
	for key, dir := range map[string]string{"TMPDIR": "tmp", "GOCACHE": "go-build", "CARGO_TARGET_DIR": "cargo-target"} {
		if env[key] != filepath.Join(priv, dir) || !isDir(env[key]) {
			t.Errorf("%s %q", key, env[key])
		}
	}
	for key, want := range ReviewEnv() {
		if got, ok := env[key]; !ok || got != want {
			t.Errorf("%s %q, want %q", key, got, want)
		}
	}
	if env["GOFLAGS"] != "-mod=readonly" || env["CARGO_NET_OFFLINE"] != "true" || !strings.Contains(env["PATH"], "/.cargo/bin:") {
		t.Errorf("env %v", env)
	}
}

func isDir(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir()
}

// A Claude reviewer: restricted, read-only tools, dontAsk (nothing else runs, nobody asked), no
// bypass and no remote control, auto-memory off, no GitHub token, and the review endpoint with
// its own token as its only MCP server. No token on the command line.
func TestClaudeReviewStart(t *testing.T) {
	f := &fakeRun{}
	c := claude(t, f)
	c.ReviewDirs = []string{"/home/x/rules"}
	s := Spec{SessionID: "44444444-4444-4444-8444-444444444444", Worktree: t.TempDir(),
		Payload: reviewPayload()}
	if _, err := c.Start(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	args := f.calls[len(f.calls)-1]
	joined := strings.Join(args, " ")
	if i := slices.Index(args, "--setting-sources"); i < 0 || i+1 >= len(args) || args[i+1] != "" {
		t.Errorf("the owner's and the pull request's settings are loaded: %q", args)
	}
	for _, want := range []string{"--tools Read,Grep,Glob,Bash", "--dangerously-skip-permissions",
		"--add-dir /home/x/rules", "--strict-mcp-config", "--model opus"} {
		if !strings.Contains(joined, want) {
			t.Errorf("lacks %q in %q", want, joined)
		}
	}
	for _, never := range []string{"--restricted", "--permission-mode", "--allowedTools", "--remote-control", "secret"} {
		if strings.Contains(joined, never) {
			t.Errorf("has %q", never)
		}
	}
	dir := filepath.Join(c.StateDir, "sessions", s.SessionID)
	var settings struct {
		Env        map[string]string `json:"env"`
		AutoMemory *bool             `json:"autoMemoryEnabled"`
	}
	b, _ := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err := json.Unmarshal(b, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.AutoMemory == nil || *settings.AutoMemory || settings.Env["GH_TOKEN"] != "" || settings.Env["GIT_SSH_COMMAND"] != "false" ||
		!strings.HasPrefix(settings.Env["PATH"], "/home/x/.cargo/bin:") || settings.Env["RUSTC_WRAPPER"] != "" ||
		settings.Env["GH_CONFIG_DIR"] == "" || strings.Contains(settings.Env["GH_CONFIG_DIR"], ".config/gh") ||
		settings.Env["GIT_CONFIG_GLOBAL"] != "/dev/null" || settings.Env["SSH_AUTH_SOCK"] != "" ||
		strings.Contains(string(b), "gh-secret") {
		t.Fatalf("settings %s", b)
	}
	priv := filepath.Dir(settings.Env["TMPDIR"])
	checkReviewerEnv(t, s.Worktree, priv, settings.Env)
	if dir := settings.Env["CLAUDE_CODE_TMPDIR"]; dir != filepath.Join(priv, "claude") || !isDir(dir) {
		t.Fatalf("CLAUDE_CODE_TMPDIR %q", dir)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "mcp.json"))
	var mcp struct {
		Servers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &mcp); err != nil {
		t.Fatal(err)
	}
	if len(mcp.Servers) != 1 || mcp.Servers["review"].URL != "http://127.0.0.1:8536/review" ||
		mcp.Servers["review"].Headers["Authorization"] != "Bearer review-secret" {
		t.Fatalf("mcp %s", b)
	}
}

// A Codex reviewer: a sandbox where only its worktree and /tmp are writable, with no network (so it
// can run the tests), an ephemeral thread, no approvals, and the review endpoint as its only MCP
// server: the owner's servers are turned off for it; no GitHub token.
func TestCodexReviewStart(t *testing.T) {
	d := &daemon{params: map[string]map[string]any{}}
	c := codexTool(t, d)
	c.Servers = func(context.Context) ([]string, error) {
		return []string{"coordinator", "lpp_products", "quoted name"}, nil
	}
	p := reviewPayload()
	p.Provider = "codex"
	ws := t.TempDir()
	// The pull request's own .review, a symlink out of the worktree: never followed.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(ws, ".review")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(context.Background(), Spec{SessionID: "55555555-5555-4555-8555-555555555555", Worktree: ws, Payload: p}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.calls, ","); got != "initialize,initialized,thread/list,thread/start,thread/name/set,turn/start" {
		t.Fatalf("calls %s", got)
	}
	st := d.params["thread/start"]
	cfg, _ := st["config"].(map[string]any)
	review, _ := cfg["mcp_servers.review"].(map[string]any)
	if review["default_tools_approval_mode"] != "approve" {
		t.Fatalf("the review tool is not approved ahead: %v", review)
	}
	env, _ := cfg["shell_environment_policy.set"].(map[string]any)
	tmpdir, _ := env["TMPDIR"].(string)
	priv := filepath.Dir(tmpdir)
	got := map[string]string{}
	for k, v := range env {
		got[k], _ = v.(string)
	}
	checkReviewerEnv(t, ws, priv, got)
	if _, ok := env["CLAUDE_CODE_TMPDIR"]; ok || env["GH_TOKEN"] != "" ||
		st["sandbox"] != "danger-full-access" || cfg["shell_environment_policy.inherit"] != "core" ||
		st["approvalPolicy"] != "never" || st["model"] != "opus" ||
		review["url"] != "http://127.0.0.1:8536/review" || !strings.Contains(mustJSON(review["http_headers"]), "Bearer review-secret") ||
		cfg["mcp_servers.coordinator.enabled"] != false || cfg["mcp_servers.lpp_products.enabled"] != false ||
		cfg["mcp_servers.quoted name.enabled"] != false ||
		strings.Contains(mustJSON(st), "gh-secret") {
		t.Fatalf("thread/start %s", mustJSON(st))
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("made something through the pull request's symlink")
	}
	// A stored thread: a new one, memories off; ended like a worker's (interrupted, archived).
	if cfg["features.memories"] != false || cfg["memories.generate_memories"] != false || st["ephemeral"] != nil {
		t.Fatalf("thread/start %s", mustJSON(st))
	}
	// An ephemeral thread of before (its handle kept by the runner) still ends: interrupted, held
	// until no longer active.
	d.status = "active"
	old := Handle{"thread_id": "thread-1", "ephemeral": "1", "turn_id": "turn-9"}
	old, err := c.Stop(context.Background(), "", old)
	if err != nil || old["stop_requested"] == "" || d.params["turn/interrupt"]["turnId"] != "turn-9" {
		t.Fatalf("stop: %v %v", old, err)
	}
	if st, _ := c.Status(context.Background(), "", old); !st.Alive {
		t.Fatal("gone while still active")
	}
	d.status = "idle"
	if st, _ := c.Status(context.Background(), "", old); st.Alive {
		t.Fatal("alive after it stopped")
	}
	// Without the owner's server list, no reviewer starts (a server could stay on).
	c.Servers = func(context.Context) ([]string, error) { return nil, errors.New("codex mcp list --json failed") }
	if _, err := c.Start(context.Background(), Spec{SessionID: "66666666-6666-4666-8666-666666666666", Worktree: "/w/review2", Payload: p}); err == nil {
		t.Fatal("started without turning the owner's servers off")
	}
}

// CodexServers keeps the names only, and never a token in its error.
func TestCodexServers(t *testing.T) {
	run := func(context.Context, []string, string, ...string) ([]byte, error) {
		return []byte(`[{"name":"coordinator","transport":{"http_headers":{"Authorization":"Bearer SECRET"}}},{"name":"x y"}]`), nil
	}
	names, err := CodexServers(run, "codex")(context.Background())
	if err != nil || strings.Join(names, ",") != "coordinator,x y" {
		t.Fatalf("%q %v", names, err)
	}
	fail := func(context.Context, []string, string, ...string) ([]byte, error) {
		return []byte("Bearer SECRET"), errors.New("exit 1: Bearer SECRET")
	}
	if _, err := CodexServers(fail, "codex")(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("error %v", err)
	}
}

// A reproducer runs beside the rounds, in a fresh worktree of the head (removed after), with a
// reviewer's environment and no shell; its exit code goes with the next sync.
func TestRunnerReproduces(t *testing.T) {
	f := newFixture(t)
	f.git.head = reviewHead
	f.git.worktree = filepath.Join(f.trees, "repro-coordinator-90-12345678")
	ran := make(chan []string, 1)
	f.r.Reproduce = func(_ context.Context, dir string, env, args []string) (int, string, error) {
		if dir != f.git.worktree || !slices.Contains(env, "GH_TOKEN=") {
			t.Errorf("dir %s env %v", dir, env)
		}
		ran <- args
		return 101, "test failed", nil
	}
	f.co.repros = []dispatch.Reproduction{{ID: "12345678-aaaa", Repo: "acme/coordinator", Pull: 90, Head: reviewHead,
		Args: []string{"go", "test", "./x"}}}
	f.round(t)
	if got := <-ran; strings.Join(got, " ") != "go test ./x" {
		t.Fatalf("args %q", got)
	}
	for i := 0; i < 100; i++ { // the goroutine records the outcome after the run
		f.r.rmu.Lock()
		n := len(f.r.reproduced)
		f.r.rmu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.round(t)
	f.co.mu.Lock()
	last := f.co.got[len(f.co.got)-1]
	f.co.mu.Unlock()
	if len(last.Reproduced) != 1 || last.Reproduced[0].Exit != 101 || last.Reproduced[0].ID != "12345678-aaaa" {
		t.Fatalf("reported %+v", last.Reproduced)
	}
	if _, err := os.Stat(f.git.worktree); !os.IsNotExist(err) {
		t.Fatal("the reproduction's worktree is left")
	}
}

// The sandbox for a pull request's code: no network, an empty home but the toolchains (read-only),
// the worktree the only writable place; none without bubblewrap.
func TestSandboxed(t *testing.T) {
	w, ok := Sandboxed("/home/x", "/home/x/.cache/worktrees/repro-a-1-x", "", "", []string{"go", "test", "./..."})
	if _, err := exec.LookPath("bwrap"); err != nil {
		if ok {
			t.Fatal("a sandbox without bubblewrap")
		}
		return
	}
	got := strings.Join(w, " ")
	for _, want := range []string{"--unshare-all", "--clearenv", "--tmpfs /run", "--ro-bind / /", "--tmpfs /home/x", "--ro-bind-try /home/x/go /home/x/go",
		"--bind /home/x/.cache/worktrees/repro-a-1-x /home/x/.cache/worktrees/repro-a-1-x", "--setenv GOCACHE /tmp/go-build", "--setenv CARGO_TARGET_DIR /tmp/target", "-- go test ./..."} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "--bind /tmp") {
		t.Errorf("a reproducer binds a folder of the host for its caches: %s", got)
	}
}

// Given cache folders are the only writable places besides the worktree, and the build tools are
// pointed at them.
func TestSandboxedCacheFolders(t *testing.T) {
	w, ok := Sandboxed("/home/x", "/wt", "/c/go", "/c/target", []string{"go", "build"})
	if _, err := exec.LookPath("bwrap"); err != nil {
		if ok {
			t.Fatal("a sandbox without bubblewrap")
		}
		return
	}
	var binds []string
	for i, a := range w {
		if a == "--bind" {
			binds = append(binds, w[i+1])
		}
	}
	if got := strings.Join(binds, " "); got != "/wt /c/go /c/target" {
		t.Errorf("writable folders %q", got)
	}
	got := strings.Join(w, " ")
	for _, want := range []string{"--setenv GOCACHE /c/go", "--setenv CARGO_TARGET_DIR /c/target"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q: %s", want, got)
		}
	}
}

// Run for real: a build in the sandbox writes its worktree and the given cache folders, and
// nothing else of the host (its home, its /tmp) keeps a write.
func TestSandboxedWritesOnlyTheGivenFolders(t *testing.T) {
	home, wt, goCache, target := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	probe, ok := Sandboxed(home, wt, "", "", []string{"true"})
	if !ok {
		t.Skip("no bubblewrap")
	}
	if err := exec.Command(probe[0], probe[1:]...).Run(); err != nil {
		t.Skipf("bubblewrap cannot run here: %v", err)
	}
	script := `touch "$1/a" "$2/b" "$3/c" "$4/d" /tmp/escape && ! touch /usr/escape`
	args := []string{"sh", "-c", script, "sh", wt, goCache, target, home}
	w, _ := Sandboxed(home, wt, goCache, target, args)
	if out, err := exec.Command(w[0], w[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("sandbox run: %v: %s", err, out)
	}
	for _, f := range []string{filepath.Join(wt, "a"), filepath.Join(goCache, "b"), filepath.Join(target, "c")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("a given folder is not writable: %v", err)
		}
	}
	if _, err := os.Stat("/tmp/escape"); err == nil {
		os.Remove("/tmp/escape")
		t.Error("a write to /tmp reached the host")
	}
	// The home is an empty tmpfs: its write succeeded inside and left nothing outside.
	if _, err := os.Stat(filepath.Join(home, "d")); err == nil {
		t.Error("a write to the home reached the host")
	}
}

// A review session's temporary files and build output are in its worktree, and go with it, also
// where a test left a folder closed.
func TestReviewOutputGoesWithTheWorktree(t *testing.T) {
	f := newFixture(t)
	p := reviewPayload()
	f.git.worktree = filepath.Join(f.trees, p.Worktree)
	wt, _, err := f.r.reviewWorktree(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	env, priv, err := reviewerEnv(wt, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	checkReviewerEnv(t, wt, priv, env)
	closed := filepath.Join(env["TMPDIR"], "closed")
	if err := os.MkdirAll(filepath.Join(closed, "kept"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0o500); err != nil {
		t.Fatal(err)
	}
	f.git.head = reviewHead
	if err := f.r.removeReviewWorktree(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"TMPDIR", "GOCACHE", "CARGO_TARGET_DIR"} {
		if _, err := os.Lstat(env[key]); !os.IsNotExist(err) {
			t.Errorf("%s left: %v", key, err)
		}
	}
}
