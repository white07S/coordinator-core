package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// checkWorkerDirs checks that a worker's temporary files and build output are in the private
// folder of its worktree.
func checkWorkerDirs(t *testing.T, worktree string, env map[string]string) {
	t.Helper()
	for key, dir := range map[string]string{"TMPDIR": "tmp", "GOCACHE": "go-build", "CARGO_TARGET_DIR": "cargo-target"} {
		if env[key] != filepath.Join(worktree, workerDir, dir) || !isDir(env[key]) {
			t.Errorf("%s %q", key, env[key])
		}
	}
}

// Both providers' workers get the folders, and Claude Code its scratchpad there too. A later
// session of the claim uses the same ones.
func TestWorkerPrivateFolder(t *testing.T) {
	s := workerSpec(t)
	c := claude(t, &fakeRun{})
	for range 2 {
		if _, err := c.Start(context.Background(), s); err != nil {
			t.Fatal(err)
		}
		var settings struct {
			Env map[string]string `json:"env"`
		}
		b, err := os.ReadFile(filepath.Join(c.StateDir, "sessions", s.SessionID, "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &settings); err != nil {
			t.Fatal(err)
		}
		checkWorkerDirs(t, s.Worktree, settings.Env)
		if dir := settings.Env["CLAUDE_CODE_TMPDIR"]; dir != filepath.Join(s.Worktree, workerDir, "claude") || !isDir(dir) {
			t.Errorf("CLAUDE_CODE_TMPDIR %q", dir)
		}
	}

	d := &daemon{params: map[string]map[string]any{}}
	cs := codexWorkerSpec(t)
	if _, err := codexTool(t, d).Start(context.Background(), cs); err != nil {
		t.Fatal(err)
	}
	cfg, _ := d.params["thread/start"]["config"].(map[string]any)
	set, _ := cfg["shell_environment_policy.set"].(map[string]any)
	env := map[string]string{}
	for k, v := range set {
		env[k], _ = v.(string)
	}
	checkWorkerDirs(t, cs.Worktree, env)
}

// A link where the folder goes (a branch may carry one) is not followed.
func TestWorkerPrivateFolderLink(t *testing.T) {
	s := workerSpec(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(s.Worktree, workerDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := claude(t, &fakeRun{}).Start(context.Background(), s); err == nil {
		t.Fatal("started with a link for its private folder")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatal("made something through the link")
	}
}

// With real git: nothing in the private folder shows as a change, and the folder goes with the
// worktree at the claim's close, read-only folders in it included.
func TestWorkerPrivateFolderRemoved(t *testing.T) {
	checkout, trees := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", checkout, "-c", "user.name=a", "-c", "user.email=user@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "start")
	wt := filepath.Join(trees, "coordinator-84")
	git("worktree", "add", "-q", "-b", "84-x", wt)
	env, _, err := sessionEnv("token", Spec{Worktree: wt})
	if err != nil {
		t.Fatal(err)
	}
	closed := filepath.Join(env["TMPDIR"], "closed")
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(closed, "f"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(closed, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if out := git("-C", wt, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Fatalf("the private folder shows as changes:\n%s", out)
	}
	r := &Runner{Worktrees: trees, Checkouts: map[string]string{"acme/coordinator": checkout}, Git: Exec}
	p := dispatch.Payload{Repo: "acme/coordinator", Worktree: "coordinator-84", Branch: "84-x"}
	if err := r.removeWorktree(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(wt); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the worktree is kept: %v", err)
	}
}
