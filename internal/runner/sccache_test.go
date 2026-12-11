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

// fakeSccache stands in for sccache where it is not installed: a server is a process that keeps
// the TMPDIR of whoever started it, and a compile, which starts one when none runs, needs that
// folder.
const fakeSccache = `#!/bin/sh
pid="$FAKE_SCCACHE/pid"
running() { [ -f "$pid" ] && kill -0 "$(cat "$pid")" 2>/dev/null; }
start() {
	running && return 1
	SCCACHE_START_SERVER=1 sleep 120 >/dev/null 2>&1 &
	echo $! >"$pid"
	printf %s "$TMPDIR" >"$FAKE_SCCACHE/tmpdir"
}
case "$1" in
--start-server) start ;;
--stop-server) running && kill "$(cat "$pid")" && rm "$pid" ;;
*)
	running || start
	rmdir "$(mktemp -d -p "$(cat "$FAKE_SCCACHE/tmpdir")")"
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

// A session starts the server, its claim is closed, and another session still compiles.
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
	// A server of the test's own, apart from the machine's.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCCACHE_SERVER_PORT", strconv.Itoa(l.Addr().(*net.TCPAddr).Port))
	l.Close()
	t.Setenv("SCCACHE_SERVER_UDS", "")
	os.Unsetenv("SCCACHE_SERVER_UDS")
	t.Setenv("SCCACHE_DIR", t.TempDir())
	stop := func() { _ = exec.Command(command, "--stop-server").Run() }

	ctx := context.Background()
	// sccache starts a server over a socket in its TMPDIR, whose path must be short.
	short, err := os.MkdirTemp("/tmp", "sc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	trees, state := filepath.Join(short, "w"), filepath.Join(short, "s")
	t.Cleanup(stop)
	checkout := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if out, err := Exec(ctx, nil, "git", append([]string{"-C", checkout}, args...)...); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	server := &Sccache{Command: command, TmpDir: filepath.Join(state, "sccache-tmp"), Run: Exec}
	var started Spec
	r := &Runner{StateDir: state, Worktrees: trees, Checkouts: map[string]string{"acme/shop": checkout},
		Git: Exec, Sccache: server, Tools: map[string]Tool{"claude": specTool{started: &started}}}
	if err := r.Load(); err != nil {
		t.Fatal(err)
	}
	claim := func(name string) (dispatch.Payload, Spec) {
		t.Helper()
		p := dispatch.Payload{Provider: "claude", Repo: "acme/shop", Worktree: name, Branch: name, ClaimID: name}
		git("worktree", "add", "-q", "-b", name, filepath.Join(trees, name))
		if rep := r.do(ctx, dispatch.Action{Kind: "start", SessionID: name, Payload: p}); !rep.OK {
			t.Fatal(rep.Error)
		}
		return p, started
	}
	// compile compiles as a command of the session s would, with its TMPDIR.
	compile := func(s Spec) {
		t.Helper()
		env, _, err := sessionEnv("token", s)
		if err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(s.Worktree, "a.c")
		if err := os.WriteFile(src, []byte("int f(void) { return 1; }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(command, gcc, "-c", src, "-o", src+".o")
		cmd.Dir, cmd.Env = s.Worktree, append(os.Environ(), "TMPDIR="+env["TMPDIR"])
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile in %s: %v: %s", s.Payload.Worktree, err, out)
		}
	}
	runners := func(when string) {
		t.Helper()
		ours, others, err := server.servers()
		if err != nil || !ours || others {
			t.Fatalf("%s: the runner's own server %v, another %v, %v", when, ours, others, err)
		}
	}

	first, one := claim("one")
	runners("started")
	_, two := claim("two")
	stop() // by hand, or it died: the session's compile starts the next one
	compile(one)
	if ours, others, err := server.servers(); err != nil || ours || !others {
		t.Fatalf("after the session's compile: ours %v, another %v, %v", ours, others, err)
	}
	if rep := r.do(ctx, dispatch.Action{Kind: "cleanup", Payload: first}); !rep.OK {
		t.Fatal(rep.Error)
	}
	if _, err := os.Stat(one.Worktree); !os.IsNotExist(err) {
		t.Fatalf("the worktree is still there: %v", err)
	}
	runners("after the claim closed")
	compile(two)
}
