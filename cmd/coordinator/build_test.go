package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.json")
	if err := os.WriteFile(path, []byte(`{"url":"http://127.0.0.1:8000","worktrees":"/work","state_dir":"/state","token_file":"/token","github_token_file":"/github","checkouts":{"acme/shop":"/shop"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_FILE", "unused")
	t.Setenv("BUILD_MESSAGE", "inherited")
	for _, tc := range []struct {
		flags  []string
		reason string
	}{
		{nil, "off"}, {[]string{"--local", "--out", "one", "--out", "two"}, "asked"},
	} {
		args := append([]string{"-config", path}, tc.flags...)
		args = append(args, "--", "python3", "-c", `import os,sys; print(os.environ["BUILD_MESSAGE"],sys.argv[1]); sys.exit(7)`, "--one argument")
		var out, log bytes.Buffer
		code, err := buildCommand(t.Context(), args, &out, &log)
		if err != nil || code != 7 || out.String() != "inherited --one argument\n" || !strings.Contains(log.String(), "build: locally ("+tc.reason+")") {
			t.Fatalf("got %d %v %q %q", code, err, out.String(), log.String())
		}
	}
}
