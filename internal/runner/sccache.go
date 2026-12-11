package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Sccache keeps the machine's shared sccache server running as one of the runner's own. A server
// keeps the TMPDIR of whoever started it, and stops when idle to be started again by the next
// compile: started from a session, it would keep the session's folder, and every build through it
// would fail once that folder is removed. The runner's has a TMPDIR outside every worktree and
// never stops on its own, so no session needs to start one.
type Sccache struct {
	Command string // sccache
	TmpDir  string // the server's TMPDIR: absolute, outside every worktree
	Run     Run
}

// FindSccache is the sccache a session of this user would run, from PATH or else from where
// ToolPath looks (a service's PATH often has none of the user's folders); "" when there is none.
func FindSccache(home string) string {
	if p, err := exec.LookPath("sccache"); err == nil {
		return p
	}
	for _, dir := range filepath.SplitList(ToolPath(home)) {
		if p, err := exec.LookPath(filepath.Join(dir, "sccache")); err == nil {
			return p
		}
	}
	return ""
}

// Ensure leaves the runner's own server running: any other server at the same address (one a
// session, a shell or a build started) is stopped and replaced. A stop lets the compiles under
// way finish.
func (s *Sccache) Ensure(ctx context.Context) error {
	if err := os.MkdirAll(s.TmpDir, 0o700); err != nil {
		return err
	}
	ours, others, err := s.servers()
	if err != nil || ours {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var stopErr error
	if others {
		_, stopErr = s.Run(ctx, nil, s.Command, "--stop-server")
	}
	// The start decides: a server that was already on its way out cannot be stopped.
	env := []string{"TMPDIR=" + s.TmpDir, "SCCACHE_IDLE_TIMEOUT=0"}
	if _, err := s.Run(ctx, env, s.Command, "--start-server"); err != nil {
		if stopErr != nil {
			return fmt.Errorf("%w (and the server before it did not stop: %v)", err, stopErr)
		}
		return err
	}
	return nil
}

// servers looks through this user's processes for sccache servers at the address the runner's
// environment names: whether one of them is the runner's own, and whether there is any other.
// sccache does not tell a server's folder, so it is read from the process's environment.
func (s *Sccache) servers() (ours, others bool, err error) {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return false, false, err
	}
	for _, p := range procs {
		if _, err := strconv.Atoi(p.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", p.Name(), "environ"))
		if err != nil {
			continue // another user's, or gone
		}
		env := map[string]string{}
		for _, kv := range bytes.Split(b, []byte{0}) {
			k, v, _ := strings.Cut(string(kv), "=")
			env[k] = v
		}
		if env["SCCACHE_START_SERVER"] != "1" || env["SCCACHE_SERVER_UDS"] != os.Getenv("SCCACHE_SERVER_UDS") ||
			env["SCCACHE_SERVER_PORT"] != os.Getenv("SCCACHE_SERVER_PORT") {
			continue
		}
		if env["TMPDIR"] == s.TmpDir && env["SCCACHE_IDLE_TIMEOUT"] == "0" {
			ours = true
		} else {
			others = true
		}
	}
	return ours, others, nil
}
