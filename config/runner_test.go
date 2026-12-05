package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

// The example runner file loads, with ~/ made absolute, and both tools set up.
func TestExampleRunner(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	r, err := LoadRunner("testdata/runner.json")
	if err != nil {
		t.Fatal(err)
	}
	if r.URL != "http://127.0.0.1:8536" || r.Claude == nil || r.Codex == nil ||
		r.Codex.Socket != "/home/x/.codex/app-server-control/app-server-control.sock" ||
		r.Codex.MCPTokenFile != "/home/x/.config/coordinator/mcp-codex-worker-token" ||
		r.GitHubTokenFile != "/home/x/.config/coordinator/worker-github-token" || r.Claude.TmuxSocket != "agents" ||
		r.Proposer != nil { // no drafter until its own Unix user exists (the owner's step)
		t.Fatalf("%+v %+v", r, r.Codex)
	}
}

// A Codex section with a relative path, or a URL off this machine, is refused.
func TestRunnerRefuses(t *testing.T) {
	b, err := os.ReadFile("testdata/runner.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ from, to string }{
		{`"~/.codex/app-server-control/app-server-control.sock"`, `"codex.sock"`},
		{`"http://127.0.0.1:8536"`, `"http://example.com:8536"`},
		// A drafter only as a Unix user of its own, never the owner.
		{"\n}\n", ",\n  \"proposer\": {\"command\": \"claude\"}\n}\n"},
		{"\n}\n", ",\n  \"proposer\": {\"command\": \"claude\", \"user\": \"root\"}\n}\n"},
		{"\n}\n", ",\n  \"proposer\": {\"command\": \"claude\", \"user\": \"#0\"}\n}\n"},
		{"\n}\n", ",\n  \"proposer\": {\"command\": \"claude\", \"user\": \"" + me(t) + "\"}\n}\n"}, // the owner
		{"\n}\n", ",\n  \"proposer\": {\"command\": \"claude\", \"user\": \"no-such-user-x\"}\n}\n"},
	} {
		p := filepath.Join(t.TempDir(), "runner.json")
		if err := os.WriteFile(p, []byte(strings.Replace(string(b), c.from, c.to, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadRunner(p); err == nil {
			t.Errorf("%s accepted", c.to)
		}
	}
}

func me(t *testing.T) string {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return u.Username
}
