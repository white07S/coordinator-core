package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		// A negative duration, the drafter's timeout too.
		{`"interval": "15s"`, `"interval": "-15s"`},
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

// The drafter's timeout may not be negative: the same proposer with a positive one loads.
func TestRunnerRefusesANegativeDrafterTimeout(t *testing.T) {
	if _, err := user.Lookup("nobody"); err != nil {
		t.Skip("no user nobody to stand in for the drafter")
	}
	b, err := os.ReadFile("testdata/runner.json")
	if err != nil {
		t.Fatal(err)
	}
	load := func(timeout string) error {
		p := filepath.Join(t.TempDir(), "runner.json")
		s := strings.Replace(string(b), "\n}\n", ",\n  \"proposer\": {\"command\": \"/usr/bin/claude\", \"user\": \"nobody\", \"timeout\": \""+timeout+"\"}\n}\n", 1)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRunner(p)
		return err
	}
	if err := load("1m"); err != nil {
		t.Fatalf("a positive timeout: %v", err)
	}
	if err := load("-1m"); err == nil || !strings.Contains(err.Error(), "durations must not be negative") {
		t.Fatalf("a negative timeout: %v", err)
	}
}

// withSection is the example runner file with extra JSON members added at its end.
func withSection(t *testing.T, members string) string {
	b, err := os.ReadFile("testdata/runner.json")
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "runner.json")
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), "\n}\n", ",\n  "+members+"\n}\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const buildHostKeys = `"agent_identity_file": "~/a", "copy_identity_file": "/c", "known_hosts_file": "~/k"`

// Without a build_host section the feature is off; a minimal one gets its defaults.
func TestBuildHostAbsentIsOffAndDefaultsApply(t *testing.T) {
	t.Setenv("HOME", "/home/x")
	r, err := LoadRunner("testdata/runner.json")
	if err != nil || r.BuildHost != nil {
		t.Fatalf("absent: %v %+v", err, r.BuildHost)
	}
	r, err = LoadRunner(withSection(t, `"build_host": {"ssh": "build@build.example.com", `+buildHostKeys+`}`))
	if err != nil {
		t.Fatal(err)
	}
	b := r.BuildHost
	if b == nil || *b.Port != 22 || b.ConnectTimeout.Duration != 5*time.Second || b.MaxDuration.Duration != 15*time.Minute ||
		b.AgentIdentityFile != "/home/x/a" || b.CopyIdentityFile != "/c" || b.KnownHostsFile != "/home/x/k" {
		t.Fatalf("%+v", b)
	}
}

// A full section loads as written, the port among the values.
func TestBuildHostFullSectionLoads(t *testing.T) {
	r, err := LoadRunner(withSection(t, `"build_host": {"ssh": "build@build.example.com", "port": 2222, `+buildHostKeys+`, "connect_timeout": "9s", "max_duration": "1h"}`))
	if err != nil {
		t.Fatal(err)
	}
	if b := r.BuildHost; *b.Port != 2222 || b.ConnectTimeout.Duration != 9*time.Second || b.MaxDuration.Duration != time.Hour {
		t.Fatalf("%+v", b)
	}
}

// An explicit null is no value: it must not read as an omitted port or an absent section.
func TestBuildHostNullIsRefused(t *testing.T) {
	for _, c := range []struct{ body, reason string }{
		{`"build_host": null`, "build_host must not be null"},
		{`"build_host": {"ssh": "build@host", "port": null, ` + buildHostKeys + `}`, "build_host.port must not be null"},
	} {
		_, err := LoadRunner(withSection(t, c.body))
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v, want %q", c.body, err, c.reason)
		}
	}
}

// Each invalid value is refused, with its reason.
func TestBuildHostRefuses(t *testing.T) {
	for _, c := range []struct{ section, reason string }{
		{`"ssh": "build.example.com", ` + buildHostKeys, "build_host.ssh"},
		{`"ssh": "build@", ` + buildHostKeys, "build_host.ssh"},
		{`"ssh": "build@build.example.com:2222", ` + buildHostKeys, "no port"},
		{`"ssh": "-oProxyCommand=x@host", ` + buildHostKeys, `"-"`},
		{`"ssh": "build@host", "port": 0, ` + buildHostKeys, "build_host.port 0"},
		{`"ssh": "build@host", "port": 65536, ` + buildHostKeys, "build_host.port 65536"},
		{`"ssh": "build@host", "port": -1, ` + buildHostKeys, "build_host.port -1"},
		{`"ssh": "build@host", "port": "22", ` + buildHostKeys, "port"},
		{`"ssh": "build@host", "copy_identity_file": "/c", "known_hosts_file": "/k"`, "build_host.agent_identity_file"},
		{`"ssh": "build@host", "agent_identity_file": "/a", "known_hosts_file": "/k"`, "build_host.copy_identity_file"},
		{`"ssh": "build@host", "agent_identity_file": "/a", "copy_identity_file": "/c", "known_hosts_file": "k"`, "build_host.known_hosts_file"},
		{`"ssh": "build@host", ` + buildHostKeys + `, "connect_timeout": "-5s"`, "build_host.connect_timeout must not be negative"},
		{`"ssh": "build@host", ` + buildHostKeys + `, "max_duration": "-1m"`, "build_host.max_duration must not be negative"},
		{`"ssh": "build@host", ` + buildHostKeys + `, "root": "/srv"`, "unknown field"},
	} {
		_, err := LoadRunner(withSection(t, `"build_host": {`+c.section+`}`))
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: %v, want %q", c.section, err, c.reason)
		}
	}
}
