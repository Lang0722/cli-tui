//go:build !linux

package unifiedexec

import (
	"fmt"
	"os"
	"runtime"
)

func openPTY() (master, slave *os.File, err error) {
	return nil, nil, fmt.Errorf("PTYs are not supported on %s; omit `tty` or set it to false", runtime.GOOS)
}
