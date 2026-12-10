package runner

// The build agent's clean-up of job folders: those unused too long, and those that make room.

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// removeJob removes a job's folders and its lock file. The caller holds the job's lock.
func (a BuildAgent) removeJob(name string) error {
	j := a.job(name)
	if err := errors.Join(removeTree(j.own), removeTree(j.copied)); err != nil {
		return err
	}
	if err := os.Remove(a.lockFile(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// removeTree removes a path a job wrote, folders it made read-only included. No link is followed.
func removeTree(path string) error {
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			if info, err := d.Info(); err == nil && info.Mode().Perm()&0o700 != 0o700 {
				_ = os.Chmod(p, info.Mode().Perm()|0o700) // RemoveAll reports what is left
			}
		}
		return nil
	})
	return os.RemoveAll(path)
}

type jobUse struct {
	name string
	used time.Time
}

// jobs lists the jobs with folders or a lock file, the one unused longest first. A job's last
// use is its lock file's time; without one, its folder's.
func (a BuildAgent) jobs() ([]jobUse, error) {
	used := map[string]time.Time{}
	for _, dir := range []string{"jobs", "copy/jobs", "locks"} {
		entries, err := os.ReadDir(filepath.Join(a.Root, dir))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if dir == "locks" {
				trimmed, isJob := strings.CutPrefix(name, "job-")
				if !isJob {
					continue
				}
				name = strings.TrimSuffix(trimmed, ".lock")
			}
			info, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // removed meanwhile
			} else if err != nil {
				return nil, err
			}
			// The lock files are read last, so theirs is the time that stays.
			if dir == "locks" || info.ModTime().After(used[name]) {
				used[name] = info.ModTime()
			}
		}
	}
	var jobs []jobUse
	for name, t := range used {
		jobs = append(jobs, jobUse{name, t})
	}
	slices.SortFunc(jobs, func(x, y jobUse) int { return cmp.Or(x.used.Compare(y.used), cmp.Compare(x.name, y.name)) })
	return jobs, nil
}

// removeIdle removes a job's folders if no process holds the job.
func (a BuildAgent) removeIdle(name string) (bool, error) {
	unlock, ok, err := TryLock(a.lockFile(name))
	if err != nil || !ok {
		return false, err
	}
	defer unlock()
	return true, a.removeJob(name)
}

// expire removes the folders of jobs unused for Keep. own is the job the caller holds.
func (a BuildAgent) expire(own string) error {
	jobs, err := a.jobs()
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if a.Keep <= 0 || time.Since(j.used) < a.Keep {
			continue
		}
		if j.name == own {
			// Its lock file stays: it is the lock held.
			d := a.job(own)
			err = errors.Join(removeTree(d.own), removeTree(d.copied))
		} else {
			_, err = a.removeIdle(j.name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// makeRoom removes idle jobs' folders, the one unused longest first, until the root is within
// MaxBytes, and says whether it is. own, the job about to start, goes last: nothing runs in it
// yet, and keeping its cache would refuse it for as long as that cache alone is too large.
func (a BuildAgent) makeRoom(own string) (bool, error) {
	total, err := diskUse(a.Root)
	if err != nil || total <= a.MaxBytes {
		return err == nil, err
	}
	jobs, err := a.jobs()
	if err != nil {
		return false, err
	}
	slices.SortStableFunc(jobs, func(x, y jobUse) int {
		return cmp.Compare(btoi(x.name == own), btoi(y.name == own))
	})
	for _, j := range jobs {
		d := a.job(j.name)
		size, err := diskUse(d.own, d.copied)
		if err != nil {
			return false, err
		}
		if j.name == own {
			err = errors.Join(removeTree(d.own), removeTree(d.copied))
		} else {
			var removed bool
			if removed, err = a.removeIdle(j.name); !removed {
				size = 0
			}
		}
		if err != nil {
			return false, err
		}
		if total -= size; total <= a.MaxBytes {
			return true, nil
		}
	}
	return false, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// diskUse is the disk the paths take (allocated blocks, a hard-linked file once). What is not
// there, or goes while it is measured, takes nothing.
func diskUse(paths ...string) (int64, error) {
	type file struct{ dev, ino uint64 }
	seen := map[file]bool{}
	var total int64
	for _, root := range paths {
		err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			// A folder a running job removed or closed is not counted.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				return nil
			} else if err != nil {
				return err
			}
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
			if s, ok := info.Sys().(*syscall.Stat_t); ok {
				if k := (file{uint64(s.Dev), s.Ino}); !seen[k] {
					seen[k] = true
					total += s.Blocks * 512
				}
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}
