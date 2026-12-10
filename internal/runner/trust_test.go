package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A worktree's trust is its main checkout's; a checkout's is its own.
func TestTrustRoot(t *testing.T) {
	base := t.TempDir()
	checkout, wt := filepath.Join(base, "repo"), filepath.Join(base, "wt", "repo-12")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", checkout},
		{"-C", checkout, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
		{"-C", checkout, "worktree", "add", "-q", wt, "-b", "w"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	for _, dir := range []string{checkout, wt} {
		root, err := TrustRoot(dir)
		if err != nil || root != checkout {
			t.Fatalf("%s: %q %v", dir, root, err)
		}
	}
	sub := filepath.Join(checkout, "vendor", "x") // a submodule: its own root, as Claude Code takes it
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: ../../.git/modules/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if root, err := TrustRoot(sub); err != nil || root != sub {
		t.Fatalf("submodule: %q %v", root, err)
	}
	cfg := filepath.Join(base, ".claude.json")
	write := func(s string) {
		if err := os.WriteFile(cfg, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"projects": {"` + checkout + `": {"hasTrustDialogAccepted": false}, "` + base + `": {"hasTrustDialogAccepted": true}}}`)
	if err := ClaudeTrusts(cfg, wt); err == nil || !strings.Contains(err.Error(), "run `claude` once in "+checkout) {
		t.Fatalf("untrusted: %v", err)
	}
	write(`{"projects": {"` + checkout + `": {"hasTrustDialogAccepted": true}}}`)
	if err := ClaudeTrusts(cfg, wt); err != nil {
		t.Fatal(err)
	}
}

// Start refuses a worktree whose repository Claude Code does not trust, before any tmux call.
func TestClaudeStartRefusesUntrusted(t *testing.T) {
	f := &fakeRun{agents: `[]`}
	c := claude(t, f)
	c.TrustFile = filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(c.TrustFile, []byte(`{"projects": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(context.Background(), workerSpec(t)); err == nil || !strings.Contains(err.Error(), "run `claude` once in") {
		t.Fatalf("%v", err)
	}
	for _, call := range f.calls {
		if len(call) > 1 && call[0] == "tmux" && strings.Contains(strings.Join(call, " "), "new-session") {
			t.Fatalf("started anyway: %q", call)
		}
	}
}
