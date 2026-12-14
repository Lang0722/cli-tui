package workflow

import (
	"errors"
	"path/filepath"
)

const lockFile = "lock"

var errLocked = errors.New("locked")

func lockPath(dir string) string { return filepath.Join(dir, lockFile) }
