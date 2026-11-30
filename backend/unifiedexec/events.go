package unifiedexec

import "time"

// Events receives what a UI shows of the processes (Codex's
// ExecCommandBegin/OutputDelta/End with source unified_exec_startup, and
// TerminalInteraction). The events of one process come in order: Begin,
// Output..., End. They are sent from the manager's goroutines, End
// possibly long after the call that started the process returned: the
// receiver routes them by CallID (and should not block for long).
type Events interface {
	Begin(Begin)
	Output(Output)
	End(End)
	Interaction(Interaction)
}

// Begin: a command started.
type Begin struct {
	CallID    string
	ProcessID int
	Command   []string // argv: shell, -lc, cmd
	Cmd       string   // the command line the model gave
	Cwd       string
	TTY       bool
}

// Output is a piece of live output (at most 8 KiB, whole characters).
// A UI may miss some under load; End has all of it.
type Output struct {
	CallID    string
	ProcessID int
	Chunk     []byte
}

// End: a command exited (or was killed: 128+signal).
type End struct {
	CallID    string
	ProcessID int
	Command   []string
	Cmd       string
	Cwd       string
	ExitCode  int
	Output    string // all of it, up to 1 MiB (head and tail)
	Duration  time.Duration
	// Uncollected (Config.OnExit only) reports that no call has collected
	// the exit yet: the model still sees the process as running until it
	// polls (a poll that is waiting for the lock collects it next).
	Uncollected bool
}

// Interaction: a write_stdin call wrote to the process (Stdin) or polled
// it while it ran (Stdin ""). Codex's TUI shows it in the transcript
// only: "↳ Interacted with background terminal" or "• Waited for
// background terminal".
type Interaction struct {
	CallID    string // the exec_command call that started the process
	ProcessID int
	Stdin     string
}

type nopEvents struct{}

func (nopEvents) Begin(Begin)             {}
func (nopEvents) Output(Output)           {}
func (nopEvents) End(End)                 {}
func (nopEvents) Interaction(Interaction) {}
