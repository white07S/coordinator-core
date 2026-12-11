package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/white07S/coordinator-core/internal/dispatch"
)

// workerDir is the private folder of a worker's worktree. Its name is fixed, so that a later
// session of the claim (a fix round) finds the build cache of the one before. The runner records
// in its state folder, out of a session's worktree, which claim it made the folder for: only that
// claim's sessions use it.
const workerDir = ".coordinator-worker"

// errNotOurs: something is at the private folder's path that the runner did not make for the claim.
var errNotOurs = errors.New("the runner did not make it for this claim")

func (r *Runner) workerDirRecord(p dispatch.Payload) string {
	return filepath.Join(r.StateDir, "worker-folders", p.Worktree)
}

// madeWorkerDir is the claim the runner made the private folder of p's worktree for, nil when it
// made none.
func (r *Runner) madeWorkerDir(p dispatch.Payload) ([]byte, error) {
	claim, err := os.ReadFile(r.workerDirRecord(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return claim, err
}

func (r *Runner) forgetWorkerDir(p dispatch.Payload) error {
	err := os.Remove(r.workerDirRecord(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// makeWorkerDir makes the private folder of the worktree wt, or finds the one an earlier session
// of the claim made. Anything else there is left alone and refused (errNotOurs).
func (r *Runner) makeWorkerDir(wt string, p dispatch.Payload) error {
	made, err := r.madeWorkerDir(p)
	if err != nil {
		return err
	}
	ours := made != nil && string(made) == p.ClaimID
	if !ours {
		// A record of an earlier claim of the path says nothing about what is there now.
		if err := r.forgetWorkerDir(p); err != nil {
			return err
		}
	}
	path := filepath.Join(wt, workerDir)
	switch _, err := os.Lstat(path); {
	case err == nil && ours:
		return nil
	case err == nil:
		return fmt.Errorf("%s is there already: %w", path, errNotOurs)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// Recorded first: a stop between the two leaves no folder the claim's next session refuses.
	if err := os.MkdirAll(filepath.Dir(r.workerDirRecord(p)), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(r.workerDirRecord(p), []byte(p.ClaimID), 0o600); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		return errors.Join(err, r.forgetWorkerDir(p))
	}
	return nil
}
