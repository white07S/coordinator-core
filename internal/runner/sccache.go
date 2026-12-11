package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"time"
)

// An sccache server keeps the TMPDIR of whoever started it, and a session's TMPDIR is in its
// worktree. So no session uses the machine's shared server, which it might start and so leave with
// a folder that goes with the claim: the sessions of a worktree have a server of their own, at an
// address only they are given, and the cache itself stays the machine's.

// sccacheAddr is the address of the server of the worktree's sessions: a Unix socket in the
// abstract namespace (sccache reads the leading \x00 as written here), so there is no file to
// remove and no limit from the worktree's own path.
func sccacheAddr(worktree string) string {
	sum := sha256.Sum256([]byte(worktree))
	return `\x00coordinator-sccache-` + hex.EncodeToString(sum[:16])
}

// sccacheEnv points a session's sccache at its worktree's server, which stops when idle.
func sccacheEnv(env map[string]string, worktree string) {
	env["SCCACHE_SERVER_UDS"] = sccacheAddr(worktree)
	env["SCCACHE_IDLE_TIMEOUT"] = "600"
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

// stopSccache stops the server of a worktree that is gone. A failure is not the cleanup's: most
// often no server runs, and one that is left stops when idle.
func (r *Runner) stopSccache(ctx context.Context, worktree string) {
	if r.Sccache == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	env := []string{"SCCACHE_SERVER_UDS=" + sccacheAddr(worktree)}
	if _, err := r.Git(ctx, env, r.Sccache, "--stop-server"); err != nil {
		r.log().Debug("runner: no sccache server stopped", "worktree", worktree, "err", err)
	}
}
