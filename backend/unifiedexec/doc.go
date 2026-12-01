// Package unifiedexec runs an agent's shell commands the way Codex's
// unified exec does (codex-rs/core/src/unified_exec): commands that
// finish quickly return their output; the others keep running as
// background terminals that the model polls or types into by session ID.
//
// # The two tools
//
// exec_command {cmd, workdir?, tty?, yield_time_ms?, max_output_tokens?,
// shell?, login?} starts cmd (as $SHELL -lc cmd) and waits up to
// yield_time_ms (default 10 s, 250 ms..30 s) for it to exit. Its result
// (Result.Text) has either "Process exited with code N" or "Process
// running with session ID N", and the output so far.
//
// write_stdin {session_id, chars?, yield_time_ms?, max_output_tokens?}
// writes chars to a process started with tty=true (without a PTY, stdin
// is /dev/null and only "\x03", which sends SIGINT, is accepted), then
// collects what it wrote. With chars empty it polls: it waits 5 s..300 s,
// returning early when the process exits. One call per process at a time.
//
// Register them with ExecCommandSchema and WriteStdinSchema, decode their
// arguments with ParseExecArgs and ParseWriteArgs, call Manager.Exec and
// Manager.WriteStdin, and give the model Result.Text, or ToolError when
// they fail.
//
// # Turns and interrupts
//
// A Manager belongs to a conversation, not a turn. Exec and WriteStdin
// take the turn's context: when the user interrupts, the call returns
// ErrAborted at once ("aborted by user") and the process keeps running.
// Processes survive the end of the turn too; a later turn can poll them.
// Only Terminate (one), CleanAll (Codex's /stop), Close (shutdown) and
// pruning stop them: at most 64 are kept, and starting another prunes the
// least recently used, preferring one that has exited, never one of the 8
// most recently used. A write to a PTY that fails, or that blocks because
// the program does not read its input, leaves the process running (an
// interrupt ends the blocked write).
//
// # How the model learns that a background command finished
//
// Codex pulls: nothing is injected into the conversation when a process
// exits. A process that exits keeps its output until a write_stdin call
// collects it; the model learns of the exit by polling. To help it, Codex
// can (feature command_sessions_world_state) append a developer-role
// message to the conversation history (not the system prompt) before each
// model request, when it changed: Manager.Snapshot().Fragment(). At a
// turn's start it goes before the user's message; inside a turn after the
// tool outputs. HANDOVER-unified-exec.md has the details.
//
//	<command_sessions>
//	Current command sessions for this thread (supersedes earlier snapshots). ...
//	4821: running
//	5310: exited; poll to collect
//	</command_sessions>
//
// A backend that would rather push can set Config.OnExit: it is called
// when a process exits after its exec_command call returned, with
// End.Uncollected set while no call has collected the exit yet.
//
// A call whose result carries an exit code returns after that process's
// End was sent, so a UI hears of the exit before the model does.
//
// # Events for the UI
//
// Config.Events gets Begin, Output (live, at most 8 KiB each) and End for
// every command, and Interaction for write_stdin calls. End comes when
// the process exits, which for a background terminal is often after the
// turn that started it ended: a UI keeps such a command as a background
// terminal (Codex's footer: "1 background terminal running · /ps to view
// · /stop to close") from its Begin to its End. List is what /ps shows
// (and what a UI that attaches later needs to rebuild that state).
//
// The events are sent from the package's goroutines. End is sent while
// the process's interaction lock is held: a handler must not call
// WriteStdin for that process (it would deadlock), and should be quick.
// No Output follows the End of the same process. Output text is valid
// UTF-8 in Result, End and Info (invalid bytes become U+FFFD); the raw
// Output chunks end on character boundaries.
//
// # Not here
//
// Codex also asks for approval, sandboxes commands, runs them on remote
// executors and checks writes to stdin with a reviewer. A backend wraps
// Exec and WriteStdin with whatever policy it has. PTYs are supported on
// Linux only (elsewhere tty=true fails).
package unifiedexec
