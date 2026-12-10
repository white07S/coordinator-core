package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

func pane(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "panes", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Panes as Claude Code draws them: the folder trust dialog, the autocompact announcement, an idle
// prompt, a busy session whose tool output quotes a dialog's footer higher up, and a session
// waiting on a long shell command (shell-command.txt, the bottom of a pane captured from a real session and scrubbed;
// the first line of each file says whether it was captured or written by hand): only the first
// two are dialogs.
func TestDialog(t *testing.T) {
	for _, c := range []struct{ pane, want string }{
		{"trust.txt", "Accessing workspace:"},
		{"autocompact.txt", "Autocompact now defaults to 400k tokens"},
		{"idle.txt", ""},
		{"busy.txt", ""},
		{"shell-command.txt", ""},
	} {
		if got := Dialog(pane(t, c.pane)); got != c.want {
			t.Errorf("%s: %q, want %q", c.pane, got, c.want)
		}
	}
	rule := strings.Repeat("─", 40) + "\n"
	running := "● Bash(just test-all)\n  ⎿  Running… (3m 12s)\n     ctrl+b ctrl+b (twice) to run in background\n\n" +
		"✻ Waiting… (192s · esc to interrupt)\n\n" + rule + "❯ \n" + rule + "  Sonnet 5.5 · acme-shop-12 · Esc to interrupt\n"
	if got := Dialog(running); got != "" {
		t.Errorf("a running command: %q", got)
	}
	permission := "● Bash(just test-all)\n\n" + rule + " Bash command\n\n   just test-all\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel · Tab to amend\n"
	if got := Dialog(permission); got != "Bash command" {
		t.Errorf("a permission dialog: %q", got)
	}
	// A multi-line input box: the status line below it is no title.
	if got := Dialog(rule + "❯ first line\ncontinuation\n" + rule + "Enter to confirm · acme-shop-12\n"); got != "" {
		t.Errorf("status line under a multi-line input box: %q", got)
	}
	if got := Dialog("❯ 1. Yes\n  2. No\n\nEnter to select · Esc to go back\n"); got != "Enter to select · Esc to go back" {
		t.Errorf("a dialog with no rule above: %q", got)
	}
	// Footers as Claude Code builds them: an arrow hint first, a sentence first, other actions.
	for _, footer := range []string{"↑↓ to navigate · Enter to confirm", "↑↓ to choose · Esc to close",
		"Your setup is saved either way · Enter to confirm · Esc to skip for now", "Enter to retry · Esc to dismiss"} {
		if got := Dialog("─────────────────────\n Run this machine's hooks?\n\n ❯ 1. Yes\n   2. No\n\n " + footer + "\n"); got != "Run this machine's hooks?" {
			t.Errorf("%q: %q", footer, got)
		}
	}
	// Prose and the busy hint are no footer.
	for _, l := range []string{"Press Enter to queue messages while Claude works", "✻ Working… (esc to interrupt)", "Enter the value to use",
		"Continuing shortly · Esc to cancel", "Continuing automatically at 14:00 · Esc to cancel"} {
		if got := Dialog("────────────────\n❯ \n────────────────\n" + l + "\n"); got != "" {
			t.Errorf("%q taken for a dialog: %q", l, got)
		}
	}
	// A rule far above the footer is the session's output: the title is not taken from there.
	far := "──────────────\nGH_TOKEN=secret-from-output\n" + strings.Repeat("output line\n", 20) + "❯ 1. Yes\nEnter to confirm\n"
	if got := Dialog(far); got != "Enter to confirm" {
		t.Errorf("title from far above: %q", got)
	}
	// The status line below the input box is never a title, with or without a hint in it.
	for _, st := range []string{"Sonnet 5.5 · acme-shop-12 · 63% weekly left", "Enter to confirm · acme-shop-12"} {
		if got := Dialog("──────────────\n❯ \n──────────────\n  " + st + "\n"); got != "" {
			t.Errorf("status line %q: %q", st, got)
		}
	}
	if got := Dialog(""); got != "" {
		t.Errorf("an empty pane: %q", got)
	}
}

// A start whose pane shows a dialog fails, naming it after the prefix the coordinator reads, and
// the session is ended; nothing is typed into it.
func TestClaudeStartMeetsDialog(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{pane: pane(t, "trust.txt")}
	c := claude(t, f)
	c.StartWatch = 50 * time.Millisecond
	_, err := c.Start(context.Background(), spec)
	if err == nil || err.Error() != dispatch.DialogPrefix+"Accessing workspace:" {
		t.Fatalf("start: %v", err)
	}
	var killed bool
	for _, call := range f.calls {
		switch {
		case call[1] == "send-keys":
			t.Fatalf("typed into a dialog: %q", call)
		case call[1] == "kill-session" && call[3] == "=coord-coordinator-84-"+spec.SessionID:
			killed = true
		}
	}
	if !killed {
		t.Fatalf("session not ended: %q", f.calls)
	}
}

// A session at a dialog that could not be ended is not failed (the coordinator would take it for
// gone): the start stands, and its status reports the dialog. A pane that cannot be read leaves
// the dialog unknown, never "none".
func TestClaudeStartDialogNotEnded(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{pane: pane(t, "trust.txt"), nokill: true}
	c := claude(t, f)
	c.StartWatch = 50 * time.Millisecond
	h, err := c.Start(context.Background(), spec)
	if err != nil || h["tmux"] == "" {
		t.Fatalf("start %v %v", h, err)
	}
	f.alive = true
	if st, err := c.Status(context.Background(), spec.SessionID, h); err != nil || st.Dialog != "Accessing workspace:" || st.DialogUnknown {
		t.Fatalf("status %+v %v", st, err)
	}
	f.blind = true
	if st, err := c.Status(context.Background(), spec.SessionID, h); err != nil || st.Dialog != "" || !st.DialogUnknown {
		t.Fatalf("unreadable pane: %+v %v", st, err)
	}
}

// A start with no dialog stops watching once the transcript is there (or at the deadline).
func TestClaudeStartWatchesUntilTheTranscript(t *testing.T) {
	spec := workerSpec(t)
	f := &fakeRun{pane: pane(t, "idle.txt")}
	c := claude(t, f)
	c.Home = t.TempDir()
	c.StartWatch = time.Hour
	tr := c.transcript(spec.Worktree, spec.SessionID)
	if err := os.MkdirAll(filepath.Dir(tr), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tr, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := c.Start(context.Background(), spec); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still watching with the transcript written")
	}
	f2 := &fakeRun{pane: pane(t, "busy.txt")}
	c2 := claude(t, f2)
	c2.StartWatch = 30 * time.Millisecond
	if _, err := c2.Start(context.Background(), spec); err != nil {
		t.Fatalf("deadline: %v", err)
	}
}

// Stop never types into a pane at a dialog, or one it cannot read: it ends the session outright.
// Status reports the dialog.
func TestClaudeStopAtDialog(t *testing.T) {
	spec := workerSpec(t)
	// A session being ended (stop_at) reports no dialog: it is killed after the grace anyway.
	f0 := &fakeRun{alive: true, agents: `[]`, pane: pane(t, "autocompact.txt")}
	stopping := Handle{"tmux": "coord-coordinator-84-" + spec.SessionID, "stop_at": time.Now().UTC().Format(time.RFC3339)}
	if st, err := claude(t, f0).Status(context.Background(), spec.SessionID, stopping); err != nil || st.Dialog != "" || st.DialogUnknown {
		t.Fatalf("stopping: %+v %v", st, err)
	}
	for _, f := range []*fakeRun{{alive: true, agents: `[]`, pane: pane(t, "autocompact.txt")}, {alive: true, agents: `[]`, blind: true}} {
		c := claude(t, f)
		h := Handle{"tmux": "coord-coordinator-84-" + spec.SessionID}
		if !f.blind {
			st, err := c.Status(context.Background(), spec.SessionID, h)
			if err != nil || st.Dialog != "Autocompact now defaults to 400k tokens" {
				t.Fatalf("status %+v %v", st, err)
			}
		}
		if _, err := c.Stop(context.Background(), spec.SessionID, h); err != nil {
			t.Fatal(err)
		}
		last := f.calls[len(f.calls)-1]
		for _, call := range f.calls {
			if call[1] == "send-keys" {
				t.Fatalf("typed into the pane: %q", call)
			}
		}
		if strings.Join(last, " ") != "tmux kill-session -t =coord-coordinator-84-"+spec.SessionID {
			t.Fatalf("not ended: %q", last)
		}
	}
}

// With COORDINATOR_LIVE_DIALOG=1, a real Claude Code in a folder it does not trust, on a tmux
// server of its own: the start meets the real trust dialog, fails naming it, and the session is
// gone. Uses no model turn (the dialog comes first).
func TestClaudeStartMeetsRealDialog(t *testing.T) {
	if os.Getenv("COORDINATOR_LIVE_DIALOG") != "1" {
		t.Skip("set COORDINATOR_LIVE_DIALOG=1 to start a real Claude Code")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	home, _ := os.UserHomeDir()
	socket := "coord-dialog-test"
	defer func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() }()
	c := &Claude{Command: "claude", Tmux: "tmux", Socket: socket, Self: "/bin/true", StateDir: t.TempDir(),
		MCPURL: "http://127.0.0.1:1/mcp", MCPToken: func() (string, error) { return "unused", nil },
		GitHubToken: func() (string, error) { return "unused", nil }, Run: Exec, Home: home, StartWatch: 30 * time.Second}
	s := Spec{SessionID: "33333333-3333-4333-8333-333333333333", Worktree: dir,
		Payload: dispatch.Payload{Remote: "dialog-test", Worktree: "dialog-test", Prompt: "say hi"}}
	_, err := c.Start(context.Background(), s)
	t.Logf("start: %v", err)
	if err == nil || !strings.HasPrefix(err.Error(), dispatch.DialogPrefix) {
		t.Fatalf("the trust dialog was not met: %v", err)
	}
	if out, err := exec.Command("tmux", "-L", socket, "has-session", "-t", "="+c.name(s.SessionID, "dialog-test")).CombinedOutput(); err == nil {
		t.Fatalf("the session still runs: %s", out)
	}
}
