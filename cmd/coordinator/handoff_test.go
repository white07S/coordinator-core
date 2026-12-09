package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/white07S/coordinator-core/internal/runner"
)

// fakeGit answers a maintainer's push as told, and records the commands.
type fakeGit struct {
	calls [][]string
	head  string
	files string
}

func (f *fakeGit) run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if name == "gh" {
		return []byte("https://github.com/o/r/pull/40\n"), nil
	}
	switch args[2] {
	case "rev-parse":
		if f.head == "" {
			return nil, errors.New("unknown revision")
		}
		return []byte(f.head + "\n"), nil
	case "symbolic-ref":
		return []byte("origin/main\n"), nil
	case "diff":
		return []byte(f.files), nil
	case "log":
		return []byte("- #37: open-core check\n"), nil
	}
	return nil, nil
}

const handed = "0123456789abcdef0123456789abcdef01234567"

// The branch at the handed-off commit, changing a workflow: that commit is pushed to the branch,
// and the pull request opens with Closes and Agent.
func TestPushHandoff(t *testing.T) {
	f := &fakeGit{head: handed, files: "README.md\n.github/workflows/open-core.yml\n"}
	h := handoff{repo: "o/r", issue: 37, agent: "claude-worker", branch: "37-x-f1-abc", sha: handed, title: "Open core check"}
	url, err := pushHandoff(context.Background(), f.run, "/home/x/r", h)
	if err != nil || url != "https://github.com/o/r/pull/40" {
		t.Fatalf("%q %v", url, err)
	}
	var pushed, opened bool
	for _, c := range f.calls {
		line := strings.Join(c, " ")
		if line == "git -C /home/x/r push origin "+handed+":refs/heads/37-x-f1-abc" {
			pushed = true
		}
		if c[0] == "gh" {
			body := c[len(c)-1]
			opened = strings.Contains(line, "--head 37-x-f1-abc --base main") &&
				strings.HasPrefix(body, "Closes #37\n\nAgent: claude-worker\n") && strings.Contains(body, "maintainer pushed")
		}
	}
	if !pushed || !opened {
		t.Fatalf("pushed %v opened %v: %q", pushed, opened, f.calls)
	}
}

// In a public repository the pull request names no agent.
func TestPushHandoffInAPublicRepository(t *testing.T) {
	f := &fakeGit{head: handed, files: ".github/workflows/ci.yml\n"}
	var checked []runner.PushedRef
	h := handoff{repo: "o/r", issue: 37, agent: "claude-worker", branch: "37-x-f1-abc", sha: handed, title: "x", public: true,
		check: func(_ context.Context, _ string, refs []runner.PushedRef) error {
			checked = refs
			return nil
		}}
	if _, err := pushHandoff(context.Background(), f.run, "/home/x/r", h); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if c[0] == "gh" {
			if len(checked) != 1 || checked[0].LocalSHA != handed {
				t.Fatalf("checked %v", checked)
			}
			if body := c[len(c)-1]; !strings.HasPrefix(body, "Closes #37\n\n## Summary\n") || strings.Contains(body, "claude-worker") ||
				!strings.Contains(body, "## Why") || !strings.Contains(body, "## Breaking changes") || !strings.Contains(body, "## Changelog") ||
				strings.Contains(body, "worker") || strings.Contains(body, "token") {
				t.Fatalf("body %q", body)
			}
			return
		}
	}
	t.Fatalf("no pull request opened; checked %v", checked)
}

// A public repository's handed-off commit that fails the push check is not pushed.
func TestPushHandoffFailsTheCheck(t *testing.T) {
	f := &fakeGit{head: handed, files: ".github/workflows/ci.yml\n"}
	h := handoff{repo: "o/r", issue: 37, branch: "b", sha: handed, public: true,
		check: func(context.Context, string, []runner.PushedRef) error { return errors.New(`build output: "target/"`) }}
	if _, err := pushHandoff(context.Background(), f.run, "/c", h); err == nil || !strings.Contains(err.Error(), "target/") {
		t.Fatalf("%v", err)
	}
	for _, c := range f.calls {
		if c[0] == "gh" || (len(c) > 3 && c[3] == "push") {
			t.Fatalf("pushed or opened: %q", c)
		}
	}
}

// Nothing is pushed when the branch moved since the hand-off, or its change touches no workflow.
func TestPushHandoffRefused(t *testing.T) {
	h := handoff{repo: "o/r", issue: 37, agent: "a", branch: "b", sha: handed}
	for _, f := range []*fakeGit{
		{head: strings.Repeat("f", 40), files: ".github/workflows/x.yml"},
		{head: handed, files: "src/main.go\n"},
		{head: ""},
	} {
		if _, err := pushHandoff(context.Background(), f.run, "/c", h); err == nil {
			t.Errorf("pushed: %q", f.calls)
		}
		for _, c := range f.calls {
			if c[0] == "gh" || (len(c) > 3 && c[3] == "push") {
				t.Fatalf("pushed or opened: %q", c)
			}
		}
	}
}

// A fix round's commit goes to the open pull request's branch: pushed with the same checks, and
// no second pull request is opened.
func TestPushHandoffToAnOpenPullRequest(t *testing.T) {
	f := &fakeGit{head: handed, files: ".github/workflows/ci.yml\n"}
	h := handoff{repo: "o/r", issue: 37, pull: 40, agent: "a", branch: "37-x-f1-abc", sha: handed}
	url, err := pushHandoff(context.Background(), f.run, "/c", h)
	if err != nil || url != "https://github.com/o/r/pull/40" {
		t.Fatalf("%q %v", url, err)
	}
	var pushed bool
	for _, c := range f.calls {
		if c[0] == "gh" {
			t.Fatalf("opened a pull request: %q", c)
		}
		pushed = pushed || strings.Join(c, " ") == "git -C /c push origin "+handed+":refs/heads/37-x-f1-abc"
	}
	if !pushed {
		t.Fatalf("not pushed: %q", f.calls)
	}
}
