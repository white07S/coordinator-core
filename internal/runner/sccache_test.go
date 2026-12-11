package runner

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// fakeSccache stands in for sccache where it is not installed: a server, one for each address, is
// a process that keeps the TMPDIR of whoever started it, and a compile, which starts one when none
// runs, needs that folder.
const fakeSccache = `#!/bin/sh
addr="$FAKE_SCCACHE/$(printf %s "$SCCACHE_SERVER_UDS" | cksum | cut -d' ' -f1)"
running() { [ -f "$addr.pid" ] && kill -0 "$(cat "$addr.pid")" 2>/dev/null; }
start() {
	sleep 120 >/dev/null 2>&1 &
	echo $! >"$addr.pid"
	printf %s "$TMPDIR" >"$addr.tmpdir"
}
case "$1" in
--stop-server) running && kill "$(cat "$addr.pid")" && rm "$addr.pid" ;;
*)
	running || start
	rmdir "$(mktemp -d -p "$(cat "$addr.tmpdir")")"
	;;
esac
`

// specTool starts no session; it keeps what the runner would have started one with.
type specTool struct {
	Tool
	started *Spec
}

func (s specTool) Start(_ context.Context, spec Spec) (Handle, error) {
	*s.started = spec
	return Handle{}, nil
}

// A session starts a server, its claim is closed, and the others still compile.
func TestSccacheOutlivesTheClaim(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		fake := filepath.Join(t.TempDir(), "sccache")
		if err := os.WriteFile(fake, []byte(fakeSccache), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("FAKE_SCCACHE", t.TempDir())
		testSccacheOutlivesTheClaim(t, fake)
	})
	t.Run("sccache", func(t *testing.T) {
		command := FindSccache(os.Getenv("HOME"))
		if command == "" {
			t.Skip("sccache is not installed")
		}
		testSccacheOutlivesTheClaim(t, command)
	})
}

func testSccacheOutlivesTheClaim(t *testing.T, command string) {
	gcc, err := exec.LookPath("gcc")
	if err != nil {
		t.Skip("no C compiler")
	}
	// The test's own shared server, apart from the machine's.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCCACHE_SERVER_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	l.Close()
	t.Setenv("SCCACHE_SERVER_UDS", "")
	os.Unsetenv("SCCACHE_SERVER_UDS")
	t.Setenv("SCCACHE_DIR", t.TempDir())
	// stop stops the server at addr ("": the shared one); an error: none ran there.
	stop := func(addr string) error {
		cmd := exec.Command(command, "--stop-server")
		if addr != "" {
			cmd.Env = append(os.Environ(), "SCCACHE_SERVER_UDS="+addr)
		}
		return cmd.Run()
	}

	ctx := context.Background()
	// sccache starts a server over a socket in its TMPDIR, whose path must be short.
	trees, err := os.MkdirTemp("/tmp", "sc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(trees) })
	checkout, state := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := Exec(ctx, nil, "git", append([]string{"-C", checkout}, args...)...); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	var started Spec
	r := &Runner{StateDir: state, Worktrees: trees, Checkouts: map[string]string{"acme/shop": checkout},
		Git: Exec, Sccache: command, Tools: map[string]Tool{"claude": specTool{started: &started}}}
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	var addrs []string
	t.Cleanup(func() {
		for _, addr := range append(addrs, "") {
			_ = stop(addr)
		}
	})
	// compile compiles in dir, with env on top of the machine's.
	compile := func(dir string, env map[string]string) {
		t.Helper()
		src := filepath.Join(dir, "a.c")
		if err := os.WriteFile(src, []byte("int f(void) { return 1; }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(command, gcc, "-c", src, "-o", src+".o")
		cmd.Dir, cmd.Env = dir, os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile in %s: %v: %s", dir, err, out)
		}
	}
	// claim starts a claim's session and gives the environment of its commands.
	claim := func(name string) (dispatch.Payload, Spec, map[string]string) {
		t.Helper()
		p := dispatch.Payload{Provider: "claude", Repo: "acme/shop", Worktree: name, Branch: name, ClaimID: name}
		git("worktree", "add", "-q", "-b", name, filepath.Join(trees, name))
		if rep := r.do(ctx, dispatch.Action{Kind: "start", SessionID: name, Payload: p}); !rep.OK {
			t.Fatal(rep.Error)
		}
		env, _, err := sessionEnv("token", started)
		if err != nil {
			t.Fatal(err)
		}
		addrs = append(addrs, env["SCCACHE_SERVER_UDS"])
		return p, started, env
	}

	first, one, envOne := claim("one")
	_, two, envTwo := claim("two")
	compile(one.Worktree, envOne)
	if rep := r.do(ctx, dispatch.Action{Kind: "cleanup", Payload: first}); !rep.OK {
		t.Fatal(rep.Error)
	}
	if _, err := os.Stat(one.Worktree); !os.IsNotExist(err) {
		t.Fatalf("the worktree is still there: %v", err)
	}
	if stop(envOne["SCCACHE_SERVER_UDS"]) == nil {
		t.Fatal("the closed claim's server still ran")
	}
	compile(two.Worktree, envTwo)
	// A build outside every session, through the shared server, which it starts: with a short
	// TMPDIR too, whatever the test's own is.
	compile(t.TempDir(), map[string]string{"TMPDIR": trees})
}

// A reviewer's commands get a server of their worktree's own too.
func TestSccacheOfAReview(t *testing.T) {
	wt := t.TempDir()
	env, _, err := reviewerEnv(wt, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if env["SCCACHE_SERVER_UDS"] != sccacheAddr(wt) || sccacheAddr(wt) == sccacheAddr(t.TempDir()) {
		t.Fatalf("address %q", env["SCCACHE_SERVER_UDS"])
	}
}
