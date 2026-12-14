//go:build !unix && !windows

package workflow

import "os"

// lockRun: this system has no file lock the engine knows. Two engines on
// one Dir are then not kept apart.
func lockRun(dir string) (*os.File, error) {
	return os.OpenFile(lockPath(dir), os.O_CREATE|os.O_RDWR, 0o644)
}
