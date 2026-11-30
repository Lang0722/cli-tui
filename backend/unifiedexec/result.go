package unifiedexec

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Result is what one exec_command or write_stdin call collected. Text is
// the tool output the model gets.
type Result struct {
	// CallID is the exec_command call that started the process (for
	// write_stdin too): UI events about the process carry it.
	CallID string
	// ChunkID is six random hex digits naming this piece of output.
	ChunkID  string
	WallTime time.Duration
	// ProcessID is the session ID to pass to write_stdin; 0 once the
	// process has exited (ExitCode is then set).
	ProcessID int
	ExitCode  *int
	// Output is what the process wrote during the call (at most 1 MiB:
	// head and tail with "... N bytes omitted ..." between them).
	Output string
	// OriginalTokenCount estimates the tokens of everything written
	// during the call, before any truncation.
	OriginalTokenCount int
	// MaxOutputTokens is the budget Text truncates Output to.
	MaxOutputTokens int

	omitted int
}

// Running reports whether the process was still running when the call
// returned.
func (r Result) Running() bool { return r.ProcessID != 0 }

// Truncated is Output cut to MaxOutputTokens, with Codex's warning header
// when anything was cut.
func (r Result) Truncated() string {
	return renderOutput(r.Output, r.omitted, r.MaxOutputTokens, r.OriginalTokenCount)
}

// Text is the tool output in Codex's format:
//
//	Chunk ID: 3f9a0c
//	Wall time: 0.2543 seconds
//	Process exited with code 0          (when it exited)
//	Process running with session ID 4821 (while it runs)
//	Original token count: 12
//	Output:
//	...
func (r Result) Text() string {
	var b strings.Builder
	if r.ChunkID != "" {
		fmt.Fprintf(&b, "Chunk ID: %s\n", r.ChunkID)
	}
	fmt.Fprintf(&b, "Wall time: %.4f seconds\n", r.WallTime.Seconds())
	if r.ExitCode != nil {
		fmt.Fprintf(&b, "Process exited with code %d\n", *r.ExitCode)
	}
	if r.ProcessID != 0 {
		fmt.Fprintf(&b, "Process running with session ID %d\n", r.ProcessID)
	}
	fmt.Fprintf(&b, "Original token count: %d\n", r.OriginalTokenCount)
	b.WriteString("Output:\n")
	b.WriteString(r.Truncated())
	return b.String()
}

// Errors. Their texts are Codex's, which models are trained on.
var (
	// ErrTTYDisabled: exec_command asked for a PTY and Config.DisableTTY
	// is set.
	ErrTTYDisabled = errors.New("TTY execution is disabled by config; omit `tty` or set it to false.")
	// ErrStdinClosed: input for a process started without a PTY (its
	// stdin is /dev/null). Only "\x03" is accepted: it sends SIGINT.
	ErrStdinClosed = errors.New("stdin is closed for this session; rerun exec_command with tty=true to keep stdin open")
	// ErrWriteToStdin: writing to the PTY failed.
	ErrWriteToStdin = errors.New("failed to write to stdin")
	// ErrAborted: the call's context ended (the user interrupted the
	// turn) before it finished waiting. The process keeps running.
	ErrAborted = errors.New("aborted by user")
	// ErrClosed: the manager was closed.
	ErrClosed = errors.New("unified exec is shut down")
)

// UnknownProcessError: no process with that session ID (it never
// existed, was collected after it exited, or was terminated).
type UnknownProcessError struct{ ProcessID int }

func (e *UnknownProcessError) Error() string {
	// The model knows it as session_id; Codex's text says process id.
	return fmt.Sprintf("Unknown process id %d", e.ProcessID)
}

// CreateProcessError: the command could not be started.
type CreateProcessError struct{ Err error }

func (e *CreateProcessError) Error() string {
	return "Failed to create unified exec process: " + e.Err.Error()
}
func (e *CreateProcessError) Unwrap() error { return e.Err }

// ToolError is the tool output for a failed call, as Codex words it:
// tool is "exec_command" or "write_stdin", wall the time the call took
// (used when it was aborted). Codex prints exec_command's error with
// Rust's Debug format; this uses the message.
func ToolError(tool string, err error, wall time.Duration) string {
	switch {
	case errors.Is(err, ErrAborted) && tool == ToolExecCommand:
		return fmt.Sprintf("Wall time: %.1f seconds\naborted by user", wall.Seconds())
	case errors.Is(err, ErrAborted):
		return fmt.Sprintf("aborted by user after %.1fs", wall.Seconds())
	case errors.Is(err, ErrTTYDisabled):
		return err.Error()
	}
	return tool + " failed: " + err.Error()
}
