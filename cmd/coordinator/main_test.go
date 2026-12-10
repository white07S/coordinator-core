package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHealthz(t *testing.T) {
	answer := httptest.NewRecorder()
	handler(nil, nil, nil).ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if answer.Code != http.StatusOK || answer.Body.String() != "ok\n" {
		t.Fatalf("GET /healthz: %d %q", answer.Code, answer.Body.String())
	}
}

// Every path answers only this machine's clients, /healthz too.
func TestWholeServerIsLocalOnly(t *testing.T) {
	h := rootHandler("127.0.0.1:8536", nil, nil, nil)
	for _, c := range []struct {
		host, origin string
		want         int
	}{
		{"127.0.0.1:8536", "", http.StatusOK},
		{"evil.example:8536", "", http.StatusForbidden},
		{"127.0.0.1:8536", "https://evil.example", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		req.Host = c.host
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Fatalf("%s %s: %d, want %d", c.host, c.origin, rec.Code, c.want)
		}
	}
}

func TestArgs(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	for _, c := range []struct {
		argv     []string
		env      map[string]string
		want     args
		wantFail bool
	}{
		{nil, nil, args{config: "config/coordinator.json"}, false},
		{nil, map[string]string{"CONFIG_FILE": "/etc/coordinator/coordinator.json"}, args{config: "/etc/coordinator/coordinator.json", explicit: true}, false},
		{[]string{"-config", "x.json"}, map[string]string{"CONFIG_FILE": "/etc/y.json"}, args{config: "x.json", explicit: true, flagConfig: true}, false},
		{[]string{"migrate"}, nil, args{command: "migrate", config: "config/coordinator.json"}, false},
		{[]string{"-config", "x.json", "migrate"}, nil, args{command: "migrate", config: "x.json", explicit: true, flagConfig: true}, false},
		{[]string{"migrate", "-config", "x.json"}, nil, args{command: "migrate", config: "x.json", explicit: true, flagConfig: true}, false},
		{[]string{"serve"}, nil, args{}, true},
		{[]string{"would-write"}, nil, args{command: "would-write", config: "config/coordinator.json"}, false},
		{[]string{"would-write", "acme/shop"}, nil, args{command: "would-write", arg1: "acme/shop", config: "config/coordinator.json"}, false},
		{[]string{"scope-add", "acme/shop"}, nil, args{}, true}, // gone: the repositories file
		{[]string{"would-write", "a/b", "c"}, nil, args{}, true},
		{nil, map[string]string{"CONFIG_FILE": ""}, args{}, true},
		{[]string{"-config", ""}, nil, args{}, true},
		{[]string{"-config", "", "migrate"}, map[string]string{"CONFIG_FILE": "/etc/y.json"}, args{}, true},
		{[]string{"migrate", "now"}, nil, args{}, true},
		{[]string{"runner"}, map[string]string{"CONFIG_FILE": "/etc/y.json"}, args{command: "runner", config: "/etc/y.json", explicit: true}, false},
		{[]string{"runner", "-config", "r.json"}, nil, args{command: "runner", config: "r.json", explicit: true, flagConfig: true}, false},
		{[]string{"runner-hook", "session-end", "/s"}, nil, args{command: "runner-hook", arg1: "session-end", arg2: "/s", config: "config/coordinator.json"}, false},
		{[]string{"runner-hook", "session-end"}, nil, args{}, true},
	} {
		got, err := parseArgs(c.argv, env(c.env))
		if (err != nil) != c.wantFail || got != c.want {
			t.Errorf("%v %v: %+v %v, want %+v (fail %v)", c.argv, c.env, got, err, c.want, c.wantFail)
		}
	}
}

// `coordinator migrate` brings a schema to this build's version as the owner, and refuses
// without DATABASE_OWNER_URL.
func TestMigrateCommand(t *testing.T) {
	owner := os.Getenv("TEST_DATABASE_URL_MIGRATIONS")
	if owner == "" {
		t.Skip("TEST_DATABASE_URL_MIGRATIONS not set")
	}
	app := storetest.Open(t) // refuses a database a live server uses
	ctx := context.Background()
	if err := migrate(ctx, "", ""); err == nil {
		t.Fatal("migrate ran without DATABASE_OWNER_URL")
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	schema := fmt.Sprintf("t_mig_%x", b)
	example, err := os.ReadFile("../../config/testdata/coordinator.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(example), `"url_env": "DATABASE_URL"`, `"url_env": "DATABASE_URL", "schema": "`+schema+`"`, 1)
	path := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s, err := store.Open(ctx, owner)
		if err != nil {
			t.Error(err)
			return
		}
		defer s.Close()
		_ = s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `drop schema if exists `+pgx.Identifier{schema}.Sanitize()+` cascade`)
			return err
		})
	})
	if err := migrate(ctx, owner, path); err != nil {
		t.Fatal(err)
	}
	// In that schema itself, not public (the search path would fall back to public's table).
	var version int
	if err := app.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select max(version) from `+pgx.Identifier{schema, "schema_migrations"}.Sanitize()).Scan(&version)
	}); err != nil {
		t.Fatalf("the schema was not migrated: %v", err)
	}
	if version != store.LatestVersion() {
		t.Fatalf("schema at version %d, want %d", version, store.LatestVersion())
	}
}

// The runner reads its own file: -config when given, else config/runner.json, never the
// service's CONFIG_FILE.
func TestRunnerConfig(t *testing.T) {
	env := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	a, _ := parseArgs([]string{"runner"}, env(map[string]string{"CONFIG_FILE": "/etc/coordinator/coordinator.json"}))
	if got := a.runnerConfig(); got != "config/runner.json" {
		t.Fatalf("%q", got)
	}
	a, _ = parseArgs([]string{"runner", "-config", "r.json"}, env(nil))
	if got := a.runnerConfig(); got != "r.json" {
		t.Fatalf("%q", got)
	}
}

// A deny-list the runner cannot read stops it at start; with a readable one, or none, it
// starts. Each case runs the runner command in a copy of the test binary.
func TestRunnerDenyListAtStart(t *testing.T) {
	if path := os.Getenv("TEST_RUNNER_CONFIG"); path != "" {
		if err := runRunner(path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir := t.TempDir()
	file := func(name string, data []byte, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	words := []byte("word:Zanzibar\n")
	for _, c := range []struct {
		name, denyList string
		refusal        string // empty: the runner starts
	}{
		{"unset", "", ""},
		{"readable", file("list", words, 0o600), ""},
		{"missing", filepath.Join(dir, "absent"), "cannot be read"},
		{"a directory", dir, "is not a regular file"},
		{"unreadable", file("closed", words, 0), "cannot be read"},
		// A regular file that opens, and fails when it is read.
		{"failing to read", "/proc/self/mem", "cannot be read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			if _, err := os.Stat(c.denyList); c.name == "failing to read" && err != nil {
				t.Skip("no /proc")
			}
			cfg := map[string]any{
				// Nothing listens there: a runner that starts only logs its failed rounds.
				"url": "http://127.0.0.1:1", "token_file": filepath.Join(dir, "token"),
				"worktrees": t.TempDir(), "state_dir": t.TempDir(),
				"github_token_file": filepath.Join(dir, "github"),
				"checkouts":         map[string]string{"acme/shop": t.TempDir()},
			}
			if c.denyList != "" {
				cfg["push_check"] = map[string]string{"deny_list_file": c.denyList}
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunnerDenyListAtStart$")
			cmd.Env = append(os.Environ(), "HOME="+t.TempDir(),
				"TEST_RUNNER_CONFIG="+file("runner.json", raw, 0o600))
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			started, out := false, strings.Builder{}
			for lines := bufio.NewScanner(stderr); lines.Scan(); {
				fmt.Fprintln(&out, lines.Text())
				if !started && strings.Contains(lines.Text(), "runner: started") {
					started = true
					if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
				}
			}
			err = cmd.Wait()
			if c.refusal == "" {
				if !started || err != nil {
					t.Fatalf("started %v, %v: %s", started, err, &out)
				}
				return
			}
			want := "push_check.deny_list_file: " + c.denyList + " " + c.refusal + "\n"
			if started || err == nil || !strings.HasSuffix(out.String(), want) || strings.Contains(out.String(), "Zanzibar") {
				t.Fatalf("started %v, %v: %s", started, err, &out)
			}
		})
	}
}

func TestResolveVersion(t *testing.T) {
	info := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return &debug.BuildInfo{Main: debug.Module{Version: v}}, true }
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, c := range []struct {
		name, linked string
		read         func() (*debug.BuildInfo, bool)
		want         string
	}{
		{"module version when nothing is linked", "dev", info("v0.1.1"), "v0.1.1"},
		{"linked version wins", "v9.9.9", info("v0.1.1"), "v9.9.9"},
		{"local build", "dev", info("(devel)"), "dev"},
		{"empty module version", "dev", info(""), "dev"},
		{"no build information", "dev", none, "dev"},
	} {
		if got := resolveVersion(c.linked, c.read); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// The version a program starts with is the one linked at build time. The test binary is built
// with and without -X, so the linker wiring and the startup resolution are exercised for real.
func TestStartupVersion(t *testing.T) {
	if want, ok := os.LookupEnv("WANT_VERSION"); ok {
		if version != want {
			t.Fatalf("version %q, want %q", version, want)
		}
		return
	}
	for _, c := range []struct{ name, flags, want string }{
		{"linked", "-X github.com/white07S/coordinator-core/cmd/coordinator.version=v9.9.9", "v9.9.9"},
		{"not linked", "", "dev"},
	} {
		bin := filepath.Join(t.TempDir(), "coordinator.test")
		if out, err := exec.Command("go", "test", "-c", "-ldflags", c.flags, "-o", bin, ".").CombinedOutput(); err != nil {
			t.Fatalf("%s: build: %v\n%s", c.name, err, out)
		}
		cmd := exec.Command(bin, "-test.run", "^TestStartupVersion$")
		cmd.Env = append(os.Environ(), "WANT_VERSION="+c.want)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", c.name, err, out)
		}
	}
}
