package protocol

// Background terminals (Codex unified exec, see backend/unifiedexec).
//
// The agent runs commands with an exec_command tool. One that is still
// running after its first wait (10 s by default) does not end the tool
// call with it: the model gets a session ID and goes on, and the command
// keeps running, through the end of the turn and through interrupts,
// until it exits or the user stops it. The model checks on it (and types
// into it) with write_stdin. The UI shows such commands as background
// terminals.
//
// Events
//
//   - ExecCommandBegin with Source "unified_exec_startup" and ProcessID
//     starts every exec_command command. The UI counts it as a background
//     terminal from then until the ExecCommandEnd with the same ProcessID
//     (the footer row "1 background terminal running · /ps to view ·
//     /stop to close", and /ps). A begin while no turn runs only updates
//     that count.
//   - ExecCommandOutputDelta carries its live output, by CallID, while it
//     runs, inside or outside a turn.
//   - ExecCommandEnd (Source and ProcessID again) when it exits: possibly
//     long after its turn ended. The UI then prints its result ("• Ran
//     cmd" with the output) where the conversation is. No delta follows
//     it. When the model is told of the exit within the call (the tool
//     result has the exit code), send the end before the model's answer
//     streams: else the cell is committed as "Started" and the "Ran" cell
//     comes after the answer.
//   - An interrupted turn does not end these commands: send TurnAborted,
//     and no ExecCommandEnd until they really exit. The UI keeps their
//     cells open ("Running" in the transcript).
//   - TerminalInteraction: the model polled a running process (Stdin "")
//     or wrote to it. CallID is the exec_command call that started it.
//     A poll shows "Waiting for background terminal" with the command in
//     the status row while it waits; the transcript (Ctrl+T) gets "•
//     Waited for background terminal" and "↳ Interacted with background
//     terminal" cells. Nothing is added to the chat. Sent within a turn.
//   - SessionConfigured.BackgroundTerminals lists the session's running
//     processes, for a UI attaching to a session (sessions_live.go) or
//     resuming one whose processes the backend kept.
//
// Ops
//
//   - CleanBackgroundTerminals (/stop, alias /clean: "Stopping all
//     background terminals."): kill every one of a thread (ThreadID, ""
//     for main; Codex's thread/backgroundTerminals/clean). The UI forgets
//     them at once; their ExecCommandEnd events follow.
//   - TerminateBackgroundTerminal kills one of a thread (Codex app-server's
//     thread/backgroundTerminals/terminate); its ExecCommandEnd follows.
//     An unknown ProcessID or thread is ignored.
//
// The model learns that a background command finished by polling it;
// nothing is added to the conversation when it exits (Codex). A backend
// may tell it before each request which sessions exist (Codex's
// <command_sessions> developer message in the history;
// unifiedexec.Manager.Snapshot), or push the
// exit (unifiedexec.Config.OnExit): that is between the backend and its
// model, not part of this protocol.
//
// Subagent threads (Codex: every thread is a session of its own, with its
// own unified exec process manager)
//
//   - Each thread, main and every subagent, has its own set of background
//     terminals: a subagent's exec_command commands are its own, and their
//     events carry its thread id (Event.Thread). Process IDs need only be
//     unique within a thread; the UI keys terminals by thread and process
//     ID. A thread's model sees and polls only its own processes (its
//     <command_sessions>); a subagent cannot poll its parent's, nor the
//     parent a subagent's.
//   - The footer, /ps and /stop are about the thread on screen: watching a
//     subagent, the footer counts its terminals and /stop sends
//     CleanBackgroundTerminals with its ThreadID (also in a parent-owned
//     thread, which refuses prompts but not these commands).
//   - A subagent's terminals outlive its turn and its task: they are not
//     waited for before its completion is reported (TaskComplete, wait),
//     and interrupting the subagent does not stop them.
//   - Closing a subagent (close_agent, or the parent's session ending)
//     kills its terminals. Send their ExecCommandEnd events (thread
//     tagged) before ThreadClosed if you can; the UI forgets whatever is
//     left of the thread's terminals at ThreadClosed.
//   - SessionConfigured.BackgroundTerminals lists every thread's running
//     processes, each with its ThreadID ("" for main).
//
// User shell commands ("!cmd", ShellCommand) are not background
// terminals: Codex runs them to completion (with a one hour timeout).
// While a turn runs they belong to it: the turn completes after they end,
// and interrupting the turn kills them (their ExecCommandEnd has exit code
// -1 and "command aborted by user"). Outside a turn one is a turn of its
// own (TaskStarted ... TaskComplete/TurnAborted).

// Exec command sources (ExecCommandBegin/End.Source).
const (
	SourceAgent              = ""
	SourceUserShell          = "user_shell"
	SourceUnifiedExecStartup = "unified_exec_startup"
)

// TerminalInteraction: the model polled (Stdin "") or wrote to a
// background terminal.
type TerminalInteraction struct {
	CallID    string `json:"call_id"` // the exec_command call that started it
	ProcessID string `json:"process_id"`
	Stdin     string `json:"stdin"`
}

// BackgroundTerminal is a running unified exec process.
type BackgroundTerminal struct {
	ProcessID string `json:"process_id"`
	CallID    string `json:"call_id"` // its exec_command call
	// ThreadID is the thread that runs it ("" for main).
	ThreadID string   `json:"thread_id,omitempty"`
	Command  []string `json:"command"`
	Cwd      string   `json:"cwd,omitempty"`
	OSPid    int      `json:"os_pid,omitempty"`
	// RecentOutput is the end of its output so far (a few KiB at most),
	// for /ps after attaching.
	RecentOutput string `json:"recent_output,omitempty"`
}

// CleanBackgroundTerminals kills every background terminal of a thread.
type CleanBackgroundTerminals struct {
	ThreadID  string `json:"thread_id,omitempty"` // "" = main
	SessionID string `json:"session_id,omitempty"`
}

// TerminateBackgroundTerminal kills one background terminal of a thread.
type TerminateBackgroundTerminal struct {
	ProcessID string `json:"process_id"`
	ThreadID  string `json:"thread_id,omitempty"` // "" = main
	SessionID string `json:"session_id,omitempty"`
}

func (TerminalInteraction) eventType() string      { return "terminal_interaction" }
func (CleanBackgroundTerminals) opType() string    { return "clean_background_terminals" }
func (TerminateBackgroundTerminal) opType() string { return "terminate_background_terminal" }
