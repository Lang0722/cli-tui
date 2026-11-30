//go:build unix

package unifiedexec

import (
	"os"
	"os/exec"
	"syscall"
)

// newGroup starts the command in a session of its own, so that its whole
// process group can be signalled; with a PTY, the PTY is its controlling
// terminal (Ctrl+C written to it interrupts the foreground job).
func newGroup(cmd *exec.Cmd, tty bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: tty, Ctty: 0}
}

func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil && err != syscall.ESRCH {
		return cmd.Process.Signal(sig)
	}
	return nil
}

func killGroup(cmd *exec.Cmd) error      { return signalGroup(cmd, syscall.SIGKILL) }
func interruptGroup(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGINT) }

// exitStatus is the exit code, or 128+N for a process killed by signal N
// (Codex's exit_code_from_status).
func exitStatus(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}
