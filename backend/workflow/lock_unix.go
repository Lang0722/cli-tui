//go:build unix

package workflow

import (
	"os"
	"syscall"
)

// lockRun takes the lock that says "an engine is executing this run". It
// does not wait: errLocked means another engine, most likely in another
// process, holds it. The lock goes away with the process, so a run whose
// engine died is free again.
func lockRun(dir string) (*os.File, error) {
	f, err := os.OpenFile(lockPath(dir), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, errLocked
		}
		return nil, err
	}
	return f, nil
}
