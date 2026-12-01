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
| Tests | `backend/unifiedexec/unifiedexec_test.go`, `backend/unifiedexec/robust_test.go` (the review regressions), `backend/mock/terminals_test.go`, `protocol/terminals_test.go`, `tui/terminals_test.go`, `e2e/basic_test.go` (`TestBackgroundTerminals`, `TestShellCommandInterrupt`). |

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
   thread_id, command, cwd, os_pid, recent_output}]}`: the running ones of
   every thread (`thread_id` empty for main), on every attach/resume
   (`Manager.List()` of each thread's manager).
6. A subagent's events carry its thread id in the envelope
   (`thread_id`), these included: see [Subagents](#subagents-one-manager-per-thread).

Ops the backend must handle:

| Op | Do |
|---|---|
| `clean_background_terminals{session_id, thread_id}` (`/stop`, `/clean`) | `CleanAll()` on **that thread's** manager (`thread_id` empty: main). Their end events follow (exit 137). Other threads' terminals keep running. |
| `terminate_background_terminal{process_id, thread_id, session_id}` | `Terminate(id)` on that thread's manager; ignore unknown IDs and threads. |
| `interrupt` | Cancel the turn's context: a running `Exec`/`WriteStdin` returns `ErrAborted` at once, **the process keeps running**. Send `turn_aborted` as usual. The same for a subagent's thread (`interrupt{thread_id}`). |
| closing a subagent (`close_agent`, its parent's session ending) | `Close()` on its manager (kills, sends their ends on its thread), then `thread_closed`. |
| `shutdown` | `Manager.Close()` for every session (kills everything, waits ≤ 2 s for the end events), and cancel running turns and `!` commands. **Do it before your process exits**: commands run in sessions of their own (`setsid`), so they outlive the backend otherwise. An in-process backend needs a synchronous close (the mock's `Backend.Close`, called by `main` after the UI exits); a backend in another process does it on `shutdown` or when its stdin closes. |

Ordering rules the UI relies on: begin before any delta or end of the same
`call_id`; no delta after the end; one end per `call_id`; an end may
arrive in any turn or between turns. A tool result that reports an exit
code is returned after that process's end was sent (the package does
this), so the cell is complete before the model's answer streams;
otherwise the UI shows the command as "Started" and prints a second
"Ran" cell after the answer. Nothing else is required: the UI copes with
an end whose begin it never saw (it uses `command` from the end or from
its terminal list).

## Wiring it into a Go backend (step by step)

The mock does each step; line references are to `backend/mock/terminals.go`.

1. **One `unifiedexec.Manager` per thread**: the session's main thread
   and each subagent its own, created lazily on the thread's first command
   (`runner.manager`). It belongs to the thread, not to a turn, and must
   outlive turns, interrupts and the UI switching to another session; a
   subagent's lives until the subagent is closed.

   ```go
   m := unifiedexec.New(unifiedexec.Config{
       Shell:  "bash",          // default $SHELL, else /bin/bash
       Cwd:    session.Cwd,     // update with SetCwd on /cd
       Env:    nil,             // default os.Environ(); unifiedexec.Env is added on top
       Events: myEvents{...},   // → protocol events, see step 3
       OnExit: nil,             // optional push hook, see step 5
       MaxOutputTokens: 0,      // cap on the model's max_output_tokens (Codex: the model's truncation policy)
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
   included), not the deltas. Cap the output you save (the mock keeps
   256 KiB of `End.Output`'s 1 MiB): every save and resume pays for it.
   If you keep a catch-up log for a UI that attaches later, merge a
   background command's deltas into its last one (they interleave with
   other events for as long as it runs).

4. **Before each model request** (each sampling step of a turn), take
   `snap := m.Snapshot()` and, when `!snap.Equal(lastSent)`, insert
   `snap.Fragment()` into the conversation history as a **developer
   message** (`step`). This is Codex's `<command_sessions>` world state,
   how the model learns that a command it started finished (Codex's
   feature `command_sessions_world_state`). Where exactly it goes is in
   [Where the `<command_sessions>` message goes](#where-the-command_sessions-message-goes).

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
   outlived its first wait (never for one whose exit `exec_command`
   itself returned), with `End.Uncollected` true while no call has
   collected the exit yet: push only those. Queue a message for the next
   turn, or start one, placed like the `<command_sessions>` message
   (history, developer role, never the system prompt). The mock only
   logs it.

6. **The ops** (`cleanTerminals`, `terminateTerminal`, `closeTerminals`)
   and `session_configured.background_terminals`
   (`backgroundTerminalsLocked`, from `m.List()`).

7. **Directory changes.** Call `SetCwd(newCwd)` on **every thread's
   manager** (main and each open subagent) when the session's directory
   changes, and create later managers there; relative `workdir`
   arguments resolve against it. Running commands keep their directory.
   The UI refuses `/cd` while main's terminals run (a subagent's do not
   block it).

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

## Where the `<command_sessions>` message goes

From Codex: `core/src/context/world_state/command_sessions.rs` (the
fragment, `role() == "developer"`), `core/src/session/mod.rs`
(`record_step_world_state_if_changed`,
`record_context_updates_and_set_reference_context_item`),
`core/src/session/turn.rs` (call sites), and the scenario test
`core/tests/suite/scenarios_command_sessions_tests.rs` with its snapshot
`snapshots/all__suite__scenarios__command_sessions__command_sessions_world_state.snap`,
which shows every request's input.

**Role and place.** It is a **message in the conversation history with
role `developer`** (an item of the Responses API `input`). Its content is
one text part: `snap.Fragment()` exactly, tags included. It is:

- **not the system prompt**: the base instructions (`instructions`) stay
  the same all session;
- **not a user message**: the user did not write it, and Codex matches it
  back by role (`developer`) and tag when it compacts or trims history;
- **not part of a tool result**: the `exec_command`/`write_stdin` output
  is unchanged (`Result.Text()`).

**Appended and kept.** It is appended once and stays in history like any
other item, so later requests carry it as part of the history. It is
never edited or removed in place. A newer snapshot is appended after it,
and its text says it supersedes the earlier ones.

**When.** Compute it before every model request of the thread (each
sampling step). Append it only when it differs from the last one
appended (`!snap.Equal(lastSent)`), then set `lastSent = snap`. Nothing
is added while it stays the same.

- **Start of a conversation (or a rebuilt one).** The first snapshot
  (`None.` when there is nothing) is part of the initial context, before
  the first user message. Codex merges it with the other developer
  context of that moment (the permissions instructions) into one
  developer message, as its own text part.
- **Start of a turn.** It goes after the existing history and **before the
  user's new message** (Codex records the context updates, then the
  input).
- **Inside a turn.** It goes **after the tool calls and their outputs** of
  the previous step, right before the next request.

Simplified from Codex's scenario (one thread; `…` is the fixed first line):

```
developer  <base instructions …>                        ← initial context
developer  [<command_sessions>…None.</command_sessions>, <permissions …>]
user       <environment_context …>
user       Start the command and print only its output.  ← request 1
assistant  exec_command {"cmd": "…", "yield_time_ms": 250}
tool       Process running with session ID 1000 …
developer  <command_sessions>…1000: running</command_sessions>
                                                         ← request 2
user       Keep the command running.                     ← request 3 (no change: nothing added)
developer  <command_sessions>…1000: exited; poll to collect</command_sessions>
user       Check the command after it exits.             ← a later turn
assistant  write_stdin {"session_id": 1000, "chars": ""}
tool       Process exited with code 7 …
developer  <command_sessions>…None.</command_sessions>   ← collected: gone
```

**Per thread.** Each thread (main, each subagent) has its own snapshot,
its own `lastSent`, and puts its own messages in its own history.

**`write_stdin` not offered.** If a request's tools do not include
`write_stdin`, set `snap.PollingUnavailable = true` before comparing and
rendering. The text then says so, and the sessions stay listed.

**Resume, restart, compaction.**
- Save `lastSent` with the session; Codex records it in the rollout. A
  resumed session then does not repeat a snapshot the model already has.
- The live processes decide, not the saved snapshot. After a backend
  restart the old processes are gone, so the first request appends
  `None.` (or the new ones), which replaces the stale IDs in the history.
- When history is compacted or rebuilt, put the current snapshot back
  into the new initial context: Codex restores it after compaction.

**APIs without a `developer` role.** For example, Anthropic Messages has
only a top-level `system` and user/assistant turns. Even then, do not
put it into the system prompt:
- it changes during a turn, and a changed system prompt invalidates the
  prompt cache of the whole conversation;
- the model would lose where it happened relative to the tool results.

Send the same text as a **user-role text block at the same position**:
- inside a turn: in the user message that carries the `tool_result`
  blocks, after them (tool results must come first in that message);
- at a turn start: in the user's message, before their text.

Say once in the system prompt that `<command_sessions>` blocks come from
the harness, not from the user. With Chat Completions, use a `developer`
message at that position (`system` for models without the developer
role).

## Subagents: one manager per thread

Checked against Codex (`core/src/state/service.rs` `SessionServices.
unified_exec_manager`, `session/handlers.rs` `clean_background_terminals`
and the shutdown handler, `agent/control/legacy.rs` `close_agent`, TUI
`app/thread_routing.rs` and `app/event_dispatch.rs`). In Codex every
thread, subagents included, is a session of its own with its own process
manager, and nothing is shared:

- **Own processes.** A subagent's `exec_command` runs on its manager. Its
  `<command_sessions>` lists only its processes; it cannot poll the
  parent's, nor the parent its. Session IDs are per manager (random), so
  two threads can both have a `4821`: key them by thread and ID. The 64
  process limit is per thread too.
- **Events on its thread.** Its begin, deltas, end and
  `terminal_interaction` carry its `thread_id`. The UI tracks them in that
  thread's conversation.
- **Outlive its turns.** A subagent's terminal keeps running after its task
  completes; its completion (`task_complete`, the parent's `wait`) does not
  wait for it. Interrupting the subagent (or the parent's turn, which
  interrupts its subagents' tasks) does not stop it.
- **Die with it.** Closing the subagent (`close_agent`, or a tree/session
  shutdown) terminates every process of its manager (Codex:
  `Op::Shutdown` → `terminate_all_processes`). Send their ends before
  `thread_closed` if you can; the UI forgets the thread's remaining
  terminals at `thread_closed` either way.
- **The UI is per thread on screen.** The footer, `/ps` and `/stop` are
  about the thread being watched (Codex keeps the list per `ChatWidget`
  and cleans `thread/backgroundTerminals/clean` for the active thread).
  `/stop` while watching a subagent sends
  `clean_background_terminals{thread_id}` and leaves main's terminals (and
  other subagents') running. `/ps` and `/stop` work in a parent-owned
  thread too (it refuses prompts, not commands). `/cd` refuses while
  main's terminals run.
- **`/cd` moves subagents too** (our choice; Codex's child inherits the
  parent's directory when it is spawned). After `/cd`, every open
  subagent's later commands run in the new directory, as main's do, and
  a subagent spawned later starts there. Commands already running keep
  theirs.
- **Attach.** `session_configured.background_terminals` lists every
  thread's, with `thread_id`; the UI files a subagent's under its thread
  when the catch-up announces it (`thread_started`). The thread's
  catch-up may also repeat the begin: that is fine.

In the mock (`backend/mock/agents.go`): `runner{b, l, a, ctx}` is a
thread that calls the tools (`a` nil for main); a subagent keeps its
`terminals` beside its other state; `closeAgent` closes its manager before
`thread_closed`; input sent to a subagent's thread can be `exec` /
`poll` / `write`, run on its own manager. The `agents` demo shows it:
Robie leaves an indexer running, which closing him kills; Bob leaves a
test watcher running in his thread after his task.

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
completion (1 h timeout), `source:"user_shell"`, no `process_id`, with
`command` on the end too. While a turn runs it belongs to that turn:
the turn's `task_complete` waits for it, and an interrupt kills it (exit
code -1, output `command aborted by user`). One that arrives while the
turn is finishing runs right after, as its own turn. **Outside a turn it
is a turn of its own** (`task_started` … `task_complete`/`turn_aborted`),
so Esc can stop it. The model gets it on its next request as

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

## Review results (what was checked, fixed, and left)

Two independent reviews of the first version, plus experiments (race
detector, a random stress run mixing every call, goroutine/fd leak
counts, injected delays). Fixed, each with a test that fails without the
fix:

- **Last output lost at exit** (`collect` checked "output closed" after
  draining without the lock; the final chunk could land in between). The
  check is now inside the same locked section.
- **PTY commands that redirect their own stdio were killed** (closing
  the PTY master on EIO hung up the terminal: SIGHUP, exit 129), and a
  failed PTY write terminated the process. The master now stays open
  until the process is released; a failed write only fails the call.
- **A write into a PTY nobody reads blocked forever**, ignoring the
  interrupt and holding the process's lock. Writes now poll the context
  every 50 ms.
- **`max_output_tokens` / `yield_time_ms` overflow**: huge values from
  the model panicked `Result.Text` or turned a 300 s poll into 5 s. Both
  are clamped before multiplying; `Config.MaxOutputTokens` caps the
  request.
- **`OnExit` fired for commands whose exit `exec_command` had already
  returned**, and `Uncollected` could be true for an ID about to vanish.
  The call's claim now ends in the same locked step as the collection.
- **Output events after the end event** with a slow listener; **exit
  results before the end event** (the UI then split one command into
  "Started" + "Ran" around the answer). Both orders are now guaranteed.
- **Invalid UTF-8** in `Result.Output`, `End.Output`, `Info.Output` (a
  protobuf string field would refuse it): converted like Codex's
  `from_utf8_lossy`.
- **Performance**: the 1 MiB tail buffer reallocated every ~128 KiB
  (about 5 allocated bytes per output byte); it is now an amortised ring
  (no allocation per push), reads are 64 KiB, live chunks are copied
  only while someone streams them, and `List` copies 4 KiB per process
  instead of the whole transcript.
- `/stop` racing a starting command (it survived, and its ID could be
  reused), a begin without an end when the manager closed mid-start.
- Mock/UI: quitting left background terminals and `!` commands running;
  a fresh session with a running terminal could be dropped and become
  unreachable; `/cd` did not move later commands; a `!` command could
  outlive its turn and show three cells; the wait cell came after the
  answer and survived an interrupt; `/ps` overflowed very narrow
  terminals; a replayed command whose backend died was waited for forever;
  up to 1 MiB per command went into the session file; background
  deltas grew the catch-up log.

Deliberate differences from Codex: output an interrupted call had
already taken goes back to the next call (Codex drops it); `OnExit` is
an addition.

Known and left as is:

- The group kill after a process is reaped (`kill(-pgid)`) could in
  theory hit a new group that reused the ID; Linux does not reuse a
  PID that is still a live group's ID, so only an emptied group is
  exposed. Fixing it needs `waitid(WNOWAIT)`.
- Without a PTY, input other than Ctrl-C is refused (Codex's rule);
  over a PTY, input past the 4 KiB line buffer of a program in
  canonical mode is dropped by the kernel.
- The mock does not record turn boundaries in its history, so on
  resume a background command's exit can appear inside the replayed
  turn rather than after it.
- Exited processes nobody collects keep their buffers (up to 2 MiB) and
  PTY until collected, pruned, `/stop` or shutdown, as in Codex.

## Porting to another language

Port `doc.go`'s semantics and the constants at the top of `manager.go`;
the trickiest parts are `process.collect` (when a call returns: deadline,
exit + output closed, or 50 ms after exit if a grandchild holds the output
open), the exit watcher (`Manager.watch`: end event only after the live
output drained, under the interaction lock) and `headTail`. Mind the
review results above: check "output closed" in the same critical section
as the drain, keep a PTY master open until the process is released,
never let a PTY write block without watching the interrupt, and clamp
the model's numbers before multiplying. The tests in
`unifiedexec_test.go` and `robust_test.go` are the executable spec; port
them first.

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
`-log` file for `<command_sessions>` and the tool results. Subagents:
`use subagents`, approve Bob's test run, then Alt+→ to Bob: his footer
shows his watcher and main's does not; `/stop` there stops only his;
Robie's indexer ended when he was closed (Ctrl+T in his thread); send
Bob `exec echo hi` to run a command on his manager. The mock tests:
`go test -run 'TestSubagentTerminalsPerThread' ./backend/mock` and
`go test -run 'TerminalsPerThread' ./tui`.
