//go:build !unix

package unifiedexec

import (
	"errors"
	"os"
	"os/exec"
)

func newGroup(*exec.Cmd, bool) {}

func killGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func interruptGroup(*exec.Cmd) error {
	return errors.New("interrupting a process is not supported on this platform")
}

func exitStatus(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	return ps.ExitCode()
}
