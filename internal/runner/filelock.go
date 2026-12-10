package runner

import (
	"errors"
	"os"
	"syscall"
)

// TryLock takes an exclusive lock on the file at path, made if it is not there, without waiting.
// ok is false when another holds it. The lock ends with unlock, or with the process. The holder
// may remove the file: a lock is never granted on a file that is no longer at path.
func TryLock(path string) (unlock func(), ok bool, err error) {
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, false, err
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, false, nil
			}
			return nil, false, err
		}
		held, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, false, err
		}
		if there, err := os.Stat(path); err == nil && os.SameFile(held, there) {
			return func() { f.Close() }, true, nil
		}
		f.Close() // removed (and perhaps made anew) between the open and the lock
	}
}
