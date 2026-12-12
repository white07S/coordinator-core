package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	priv := filepath.Join(s.Worktree, workerDir)
	for _, name := range []string{"", "tmp", "go-build", "cargo-target", claudeDir} {
		path, outside := filepath.Join(priv, name), t.TempDir()
		if err := os.RemoveAll(priv); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}
		if _, err := claude(t, &fakeRun{}).Start(context.Background(), s); err == nil {
			t.Errorf("%q: started with a link", name)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Errorf("%q: made something through the link", name)
		}
	}
}

// Claude Code's folder from an earlier session is closed again for a session of either provider.
func TestWorkerPrivateFolderClosedAgain(t *testing.T) {
	s := codexWorkerSpec(t)
	var dirs []string
	for _, name := range []string{"tmp", "go-build", "cargo-target", claudeDir} {
		dir := filepath.Join(s.Worktree, workerDir, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	if _, _, err := sessionEnv("token", s); err != nil {
		t.Fatal(err)
	}
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", dir, info, err)
		}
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
	r := &Runner{Worktrees: trees, Checkouts: map[string]string{"acme/coordinator": checkout}, Git: Exec, StateDir: t.TempDir()}
	p := dispatch.Payload{Repo: "acme/coordinator", Worktree: "coordinator-84", Branch: "84-x", ClaimID: "c1"}
	if err := r.makeWorkerDir(wt, p); err != nil {
		t.Fatal(err)
	}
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
	if _, err := r.removeWorktree(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(wt); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the worktree is kept: %v", err)
	}
	if made, err := r.madeWorkerDir(p); err != nil || made != nil {
		t.Fatalf("still recorded: %q %v", made, err)
	}
}

// The runner starts a worker only where the private folder is new, or was made for the same claim.
func TestWorkerPrivateFolderOwned(t *testing.T) {
	r := &Runner{StateDir: t.TempDir()}
	wt := t.TempDir()
	priv := filepath.Join(wt, workerDir)
	p := dispatch.Payload{Worktree: "coordinator-84", ClaimID: "c1"}
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.makeWorkerDir(wt, p); !errors.Is(err, errNotOurs) {
		t.Fatalf("a folder the runner did not make: %v", err)
	}
	if err := os.Remove(priv); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a first session, then a fix round
		if err := r.makeWorkerDir(wt, p); err != nil || !isDir(priv) {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(priv, "cache"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p.ClaimID = "c2"
	if err := r.makeWorkerDir(wt, p); !errors.Is(err, errNotOurs) {
		t.Fatalf("another claim's folder: %v", err)
	}
	if made, err := r.madeWorkerDir(p); err != nil || made != nil {
		t.Fatalf("still recorded as made: %q %v", made, err)
	}
}

// A folder found again is closed to other users, and a link at its .gitignore is not written
// through.
func TestWorkerPrivateFolderFound(t *testing.T) {
	s := workerSpec(t)
	priv := filepath.Join(s.Worktree, workerDir)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(priv, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(priv, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sessionEnv("token", s); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(priv); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("the folder: %v %v", info, err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "kept" {
		t.Errorf("written through the link: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(priv, ".gitignore")); err != nil || string(b) != "*\n" {
		t.Errorf(".gitignore: %q %v", b, err)
	}
}

// With real git: no worker starts where the repository has files in the folder, and they are not
// touched.
func TestWorkerPrivateFolderTracked(t *testing.T) {
	wt := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", wt, "-c", "user.name=a", "-c", "user.email=user@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	file := filepath.Join(wt, workerDir, "theirs")
	if err := os.Mkdir(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("init", "-q", "-b", "84-x")
	git("add", "-f", ".")
	git("commit", "-q", "-m", "start")
	fake := &tool{alive: map[string]bool{}}
	r := &Runner{StateDir: t.TempDir(), Worktrees: filepath.Dir(wt), Checkouts: map[string]string{"acme/coordinator": wt}, Git: Exec,
		Tools: map[string]Tool{"claude": fake}}
	rep := r.do(context.Background(), dispatch.Action{Kind: "start", Payload: dispatch.Payload{Provider: "claude",
		Repo: "acme/coordinator", Worktree: filepath.Base(wt), Branch: "84-x"}})
	if rep.OK || rep.Retry || !strings.Contains(rep.Error, workerDir) || len(fake.started) != 0 {
		t.Fatalf("%+v, started %v", rep, fake.started)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
}
