# Handover: porting the background-terminal (unified exec) backend

This note is for whoever moves the agent's shell execution into the real
backend. The reference is in this repository and runs today against the
TUI: start `./agenttui -log /tmp/agent.log`, type `start the dev server in
the background`, then `check on them`, `/ps`, `/stop`, and read the log to
see what the model is given.

It ports Codex's *unified exec* (`codex-rs/core/src/unified_exec`): the
agent's commands run with `exec_command`; one that has not finished after
its first wait keeps running as a *background terminal*, across turns and
interrupts, and the model polls it or types into it with `write_stdin`.

## Where things are

| Path | What it is |
|---|---|
| `backend/unifiedexec/` | The engine. Standard library only, Linux PTYs (pipes elsewhere). Import it from a Go backend as is. |
| `backend/unifiedexec/doc.go` | The package overview: tools, turns, the pull model, events. |
| `backend/mock/terminals.go` | The worked example of wiring it into a backend (~380 lines): one manager per session, events → protocol, the tool calls, `<command_sessions>`, the ops. |
| `backend/mock/mock.go` (`runShell`, `handle`) | User `!` commands (not unified exec) and the op handlers. |
| `protocol/terminals.go` | The UI contract: events, ops and their ordering, as a doc comment. |
| `tui/terminals.go` | What the UI does with them (footer, `/ps`, `/stop`, wait/interaction cells). |
| Tests | `backend/unifiedexec/unifiedexec_test.go`, `backend/mock/terminals_test.go`, `protocol/terminals_test.go`, `tui/terminals_test.go`, `e2e/basic_test.go` (`TestBackgroundTerminals`, `TestShellCommandInterrupt`). |

## The contract with the UI

Events the backend sends (all scoped to the session, like other events):

1. `exec_command_begin{call_id, command, cwd, source:"unified_exec_startup", process_id}`
   for every `exec_command`, sent when the command started (after the
   150 ms early-exit check). `process_id` is the session ID the model sees,
   as a string.
2. `exec_command_output_delta{call_id, chunk}` while it runs, inside or
   outside a turn.
3. `exec_command_end{call_id, exit_code, aggregated_output, duration_ms,
   source:"unified_exec_startup", process_id, command}` **when the process
   exits**, which for a background terminal is usually after the turn
   ended (`task_complete` already sent). `source` and `process_id` are
   required on the end: the UI uses them to drop the terminal from its
   list and to print a fresh `• Ran` cell.
4. `terminal_interaction{call_id, process_id, stdin}` for each
   `write_stdin` call while a turn runs: `stdin` empty for a poll.
   `call_id` is the **`exec_command` call that started the process**, not
   the `write_stdin` call.
5. `session_configured{..., background_terminals:[{process_id, call_id,
   command, cwd, os_pid, recent_output}]}`: the running ones, on every
   attach/resume (`Manager.List()`).

Ops the backend must handle:

| Op | Do |
|---|---|
| `clean_background_terminals{session_id}` (`/stop`, `/clean`) | `Manager.CleanAll()`. Their end events follow (exit 137). |
| `terminate_background_terminal{process_id, session_id}` | `Manager.Terminate(id)`; ignore unknown IDs. |
| `interrupt` | Cancel the turn's context: a running `Exec`/`WriteStdin` returns `ErrAborted` at once, **the process keeps running**. Send `turn_aborted` as usual. |
| `shutdown` | `Manager.Close()` for every session (kills everything, waits ≤ 2 s for the end events). |

Ordering rules the UI relies on: begin before any delta or end of the same
`call_id`; one end per `call_id`; an end may arrive in any turn or between
turns. Nothing else is required: the UI copes with an end whose begin it
never saw (it uses `command` from the end or from its terminal list).

## Wiring it into a Go backend (step by step)

The mock does each step; line references are to `backend/mock/terminals.go`.

1. **One `unifiedexec.Manager` per conversation/session**, created lazily
   on the first command (`execFor`). It belongs to the session, not to a
   turn, and must outlive turns, interrupts and the UI switching to
   another session.

   ```go
   m := unifiedexec.New(unifiedexec.Config{
       Shell:  "bash",          // default $SHELL, else /bin/bash
       Cwd:    session.Cwd,     // update with SetCwd on /cd
       Env:    nil,             // default os.Environ(); unifiedexec.Env is added on top
       Events: myEvents{...},   // → protocol events, see step 3
       OnExit: nil,             // optional push hook, see step 5
   })
   ```

2. **Register the two tools** with the model: names
   `unifiedexec.ToolExecCommand` / `ToolWriteStdin`, descriptions and
   JSON schemas `ExecCommandSchema` / `WriteStdinSchema`. On a call:

   ```go
   req, err := unifiedexec.ParseExecArgs(callID, rawArgs)   // or ParseWriteArgs
   res, err := m.Exec(turnCtx, req)                          // or m.WriteStdin
   text := res.Text()
   if err != nil {
       text = unifiedexec.ToolError(unifiedexec.ToolExecCommand, err, elapsed)
   }
   // give `text` to the model as the tool result
   ```

   `Exec` blocks up to the yield time (default 10 s, max 30 s); a poll up
   to 300 s. Run tool calls from the turn's goroutine with the turn's
   context. Parallel tool calls are fine: one call at a time *per process*
   is enforced inside.

3. **Map the four callbacks to protocol events** (`execEvents`, top of the
   file): `Begin` → `exec_command_begin`, `Output` → `exec_command_output_delta`,
   `End` → `exec_command_end` (copy `Command`), `Interaction` →
   `terminal_interaction`; `ProcessID` as `strconv.Itoa`. The callbacks run
   on the package's goroutines (the output streamer, the exit watcher):
   - **never call back into the Manager for the same process from them**
     (`End` runs while the process's interaction lock is held, so a
     `WriteStdin` on it from inside `End` deadlocks);
   - keep them quick: a slow `Output` only makes live output drop chunks
     (the end event still has all of it), but a blocked `End` keeps that
     process's lock and stalls a `write_stdin` on it.
   Record begin/end in the session history (the mock does; late ends
   included), not the deltas.

4. **Before each model request** (each sampling step of a turn), take
   `snap := m.Snapshot()` and, when `!snap.Equal(lastSent)`, add
   `snap.Fragment()` as a developer message (`step`). This is Codex's
   `<command_sessions>` world state, how the model learns that a command it
   started finished (Codex's feature `command_sessions_world_state`):

   ```
   <command_sessions>
   Current command sessions for this thread (supersedes earlier snapshots). …
   4821: running
   5310: exited; poll to collect
   </command_sessions>
   ```

5. **Push instead of pull (optional).** Codex never tells the model on its
   own that a background command exited. If you want that, set
   `Config.OnExit`: it is called after the end event of a process that
   outlived its first wait, with `End.Uncollected` true while no call has
   collected the exit yet. Queue a message for the next turn, or start
   one. The mock only logs it.

6. **The ops** (`cleanTerminals`, `terminateTerminal`, `closeTerminals`)
   and `session_configured.background_terminals`
   (`backgroundTerminalsLocked`, from `m.List()`).

7. **Directory changes.** Call `m.SetCwd(newCwd)` when the session's
   directory changes; relative `workdir` arguments resolve against it.
   The UI refuses `/cd` while terminals run.

## What the model sees (exact texts)

`Result.Text()`:

```
Chunk ID: 3fa2c1
Wall time: 1.5021 seconds
Process running with session ID 4821      ← or: Process exited with code 0
Original token count: 13
Output:
> mock-app@1.0.0 dev
Server listening on http://localhost:3000
```

Output over `max_output_tokens` (default 10 000; tokens = bytes/4, rounded
up) keeps both ends: `Warning: truncated output (original token count:
N)` and `Total output lines: L` above, `…X tokens truncated…` in the
middle. Over 1 MiB a call keeps 512 KiB of head and tail with `... N
bytes omitted ...`.

Errors (`ToolError`): `aborted by user` texts on interrupt,
`write_stdin failed: Unknown process id N`, `write_stdin failed: stdin is
closed for this session; rerun exec_command with tty=true to keep stdin
open`, `exec_command failed: …`.

## Behaviour to keep (Codex's)

- Limits: exec yield 250 ms–30 s (default 10 s); write 250 ms–30 s
  (default 250 ms); poll 5 s–300 s; 64 processes, pruning the least
  recently used (exited first, never one of the 8 most recent or one in
  use); session IDs random in 1000–99999; 1 MiB per output buffer.
- A command that exits within 150 ms is never stored: `Exec` returns its
  exit and sends its end itself.
- An exited process stays known until a call *collects* it (the next
  `write_stdin` returns its exit code; after that its ID is unknown).
- Without `tty:true` stdin is `/dev/null`; only `"\x03"` is accepted (sent
  as SIGINT to the process group). Kill is SIGKILL to the group; exit codes
  of signalled processes are 128+signal (137 after `/stop`).
- The environment gets `NO_COLOR=1 TERM=dumb LANG/LC_*=C.UTF-8 PAGER=cat
  GIT_PAGER=cat GH_PAGER=cat COLORTERM= CODEX_CI=1`.

## User `!` commands are different

`shell_command` (the user's `!cmd`) is not unified exec: run it to
completion (1 h timeout), `source:"user_shell"`, no `process_id`. While a
turn runs it belongs to that turn (interrupt kills it: exit code -1,
output `command aborted by user`). **Outside a turn it is a turn of its
own** (`task_started` … `task_complete`/`turn_aborted`), so Esc can stop
it. The model gets it on its next request as

```
<user_shell_command>
<command>
ls -la
</command>
<result>
Exit code: 0
Duration: 0.0123 seconds
Output:
…
</result>
</user_shell_command>
```

See `runShell`, `turn.shell` and `userShellRecord` in the mock.

## Not included (add your own policy around Exec/WriteStdin)

Approvals, sandboxing, remote executors, the stdin reviewer, Windows
PTYs (`tty:true` fails off Linux; macOS needs a `/dev/ptmx` variant of
`pty_linux.go`). History persistence across backend restarts: processes
die with the backend; on restart `background_terminals` is simply empty.

## Porting to another language

Port `doc.go`'s semantics and the constants at the top of `manager.go`;
the trickiest parts are `process.collect` (when a call returns: deadline,
exit + output closed, or 50 ms after exit if a grandchild holds the output
open), the exit watcher (`Manager.watch`: end event only after the live
output drained, under the interaction lock) and `headTail`. The tests in
`unifiedexec_test.go` are the executable spec; port them first.

## Checking a port

```bash
go test -race ./backend/unifiedexec ./backend/mock ./protocol ./tui
```

```bash
go test -run 'TestBackgroundTerminals|TestShellCommandInterrupt' ./e2e
```

Then by hand: `background`, wait for the tests' `• Ran` cell to appear by
itself, `check on them` (status row says `Waiting for background
terminal`), `/ps`, `/stop`, Ctrl+T for the wait/interaction cells, and the
`-log` file for `<command_sessions>` and the tool results.
