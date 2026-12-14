# agenttui

A Go terminal UI for agent loops. It re-implements the **design and
interaction model of the Codex CLI TUI** (`codex-rs/tui`) with Bubble Tea v2.
It is tuned for **gnome-terminal (VTE)** and drives *your* agent loop through
a small event protocol.

**Scope, honestly:** Codex's TUI is about 335k lines of Rust. This is about
16k lines of Go (tests included). It covers Codex's backend-agnostic chat UI: transcript cells,
streaming, composer, approvals, pickers, transcript pager, resume and
backtrack, subagent threads, MCP (the `/mcp` inventory, startup status and
elicitation forms, with the mock running real servers through the official
Go SDK), the configurable status line and window title,
and the remappable keymap. Much of the rest of Codex depends on Codex's own services (login,
model catalog, MCP OAuth, plugins, voice, cloud tasks, the agents dashboard),
and that part is out of scope. The [parity table](#parity-with-codex) at the
end lists each area.

```
╭─────────────────────────────────────────────────╮
│ >_ Agent (v0.1.0)                               │
│                                                 │
│ model:     mock-model medium   /model to change │
│ directory: ~/cli-tui                            │
╰─────────────────────────────────────────────────╯

› please add a timeout

• Explored
  └ List ls -la
    Read go.mod, server.go
    Search TODO in internal

• Edited internal/server.go (+3 -2)
    40      ctx := r.Context()
    41 -    // TODO: handle timeouts
    41 +    ctx, cancel := context.WithTimeout(ctx, s.timeout)

• Ran go test ./...
  └ ok      example/internal    0.412s

• Planning the fix (14s • esc to interrupt)

• Queued follow-up inputs
  ↳ also update the docs
    ⇧← edit last queued message

› Ask Agent to do anything

  mock-model medium · ~/cli-tui · please add a timeout
  ? for shortcuts
```

## Try the demo

```bash
go build -o agenttui ./cmd/agenttui
```

```bash
./agenttui resume
```

This opens the picker with four saved demo conversations; Enter resumes one
and you keep chatting. The built-in mock agent reacts to keywords:

| type | what you get |
|---|---|
| anything | a markdown chat answer |
| `demo` / `fix` / `edit` | a full coding turn: exploration, plan, patch approval, command approval, tool call, summary |
| `markdown` / `table` | tables, highlighted code, nested and task lists, quotes, links |
| `math` / `latex` | inline and display TeX formulas rendered in Unicode |
| `investigate` / `debug` | short messages between tool calls (explore, run a failing test, explore again), then an answer: each in-between message is an ordinary `•` agent message between the tool cells, as in Codex |
| `question` | a mid-turn question picker (choose, or type your own answer) |
| `subagents` / `agents` | two helper agents: spawn, a worker's approval from its own thread, wait, close (watch them with Alt+←/→ or `/subagents`) |
| `delegate` | a parent-owned `/root/reviewer` agent (activity rows, read-only view) |
| `hooks` | lifecycle hooks around a command: a prompt hook that only adds context, a policy hook that blocks the command, and (once trusted in `/hooks`) a failing Stop hook |
| `mcp` | real MCP servers: `docs` runs its read-only `search` tool, then `tracker.create_issue` asks for approval (allow once, for the session, always, or cancel) and, while it runs, the tracker server asks for an issue form (text, choice and yes/no fields) and files it |
| `mcp call docs.search {"query":"ctx"}`, `mcp read docs://go/std` | call any MCP tool (JSON arguments) or read a resource |
| `error` | an error event |
| `background` / `dev server` | background terminals: a dev server that keeps running and a test run that finishes after the turn (its `• Ran` cell then appears by itself); see the footer, `/ps` and `/stop` |
| `check` / `poll` (with terminals running) | the agent polls them (`Waiting for background terminal`) and reports which are still running |
| `workflow` (`large workflow` for 41 agents) | a dynamic workflow: the agent writes a script that fans work out over many subagents and runs it in the background; watch the footer, then `/workflows` (Enter opens the run, `p` pauses, `r` resumes, `s` saves it as a slash command) |
| `exec [tty] [yield=MS] cmd`, `poll ID [yield=MS]`, `write ID text` | call the agent's `exec_command` / `write_stdin` tools directly (`write 1234 hello\n`, `write 1234 \x03`); the reply is the tool result the model sees |
| `!ls -la` | a real shell command you run ("You ran"); outside a turn it is a turn of its own, so Esc stops it |
| `$` | the skill popup; pick one (e.g. `$repo-scout map the code`) and the agent reads its `SKILL.md` and follows it |
| `/model`, `/approvals` | backend-driven pickers |

Then try ← on an empty prompt (the agent command center: every saved
conversation with its status; Enter opens one), Ctrl+T (transcript), Esc Esc (rewind to an earlier prompt), Ctrl+R
(history search), `/skills` (enable or disable the demo skills), `/hooks`
(turn the demo hooks on or off, trust new ones), `/mcp` and `/mcp verbose`
(the MCP servers), `/mcp login github`, `/reload-mcp` (restart the servers
while you type; `postgres` fails), `/fork`, `/cd ..`, `/export`,
and quitting followed by `./agenttui resume -last`.
Sessions live in `$XDG_DATA_HOME/agenttui/mock-sessions` (by default
`~/.local/share/agenttui/mock-sessions`). Use `-sessions DIR` to change that,
and `-reset-demo` to restore the demo history. The demo skills are
`SKILL.md` files in its `skills/` subdirectory.

## Run

```bash
./agenttui                                        # new session, mock backend
./agenttui resume [-last | -id ID]                # resume a saved session
./agenttui -- python3 examples/echo_agent.py      # your agent loop as a subprocess
```

Other flags:
- `-show-reasoning`: also print reasoning into the scrollback (otherwise it appears in Ctrl+T only, as in Codex).
- `-steer`: Enter sends input immediately while a turn runs (otherwise it is queued).
- `-notify=false`
- `-no-reflow`
- `-log FILE`: backend stderr.
- `-config FILE`: the settings file (default `$XDG_CONFIG_HOME/agenttui/config.toml`). See [Settings](#settings).

Go 1.26+ is required. Dependencies are vendored, so builds work offline.

## Plugging in your agent loop

There are two ways to connect it.

**In-process (Go):** implement `protocol.Backend`.
- `Submit` must not block for a whole turn.
- `Events` is the event stream; close it when the backend exits.

```go
type Backend interface {
    Submit(ctx context.Context, op protocol.Op) error
    Events() <-chan protocol.Event
}
tui.Run(ctx, tui.Options{Backend: myLoop})
```

**Subprocess (any language):** exchange one JSON object per line.
- Ops go to the agent's stdin, events come back on its stdout.
- `examples/echo_agent.py` is a complete reference of about 200 lines. It
  streams answers, runs `!` commands with streamed output, honours
  `interrupt` (killing the command's process group), and handles `rewind`.
  It keeps no history, so it answers `list_sessions` with an empty list and
  `resume_session` with an `error`.
- `backend/mock` shows realistic event ordering, session storage, rewind and pickers.
- `backend/mcpconn` and `backend/mock/mcp.go` show how a backend connects to
  MCP servers with the official Go SDK; see [MCP servers](#mcp-servers).

```
stdin  ← {"type":"user_input","text":"fix the tests","images":["/tmp/a.png"]}
stdout → {"id":"1","msg":{"type":"agent_message_delta","delta":"Sure"}}
```

### Ops (UI → backend)

| op | sent when |
|---|---|
| `user_input{text,images?,skills?}` | Enter, or a queued message when the turn ends. Images come from Ctrl+V / Alt+V or a pasted image path. `skills` lists the enabled skills mentioned as `$name` in the text: `[{name,path}]`. |
| `interrupt` | Esc or Ctrl+C while running; reply with `turn_aborted`. Background terminals keep running. |
| `exec_approval` / `patch_approval{call_id,decision}` | answers an approval. `decision` is one of `approved`, `approved_for_session`, `approved_for_prefix` (exec only, with `prefix`: the request's `proposed_prefix`), `denied`, `abort`. |
| `shell_command{command}` | `!cmd` shell mode; run it and report it with `exec_command_*` and `source:"user_shell"`. During a turn it is part of that turn (send `task_complete` after its end). Outside a turn, frame it with `task_started` … `task_complete` (Codex runs it as a turn of its own, which `interrupt` aborts: end it with exit code -1 and `command aborted by user`). |
| `clean_background_terminals{thread_id?}` | `/stop` (alias `/clean`): kill every background terminal of the thread on screen (`thread_id` empty: main); their `exec_command_end` events follow. See [Background terminals](#background-terminals). |
| `terminate_background_terminal{process_id,thread_id?}` | kill one background terminal of a thread; its `exec_command_end` follows |
| `selection_response{id,index,text?}` | answers a `selection_request`; `index` -1 means cancelled or answered with `text` |
| `rewind{user_message_index}` | Esc Esc then Enter: drop that user message (0-based) and everything after it |
| `slash_command{name,args}` | backend slash commands: the built-in `/new`, `/model`, `/approvals`, `/compact`, `/init`, `/review`, and any the backend advertised with `slash_commands` |
| `list_sessions` / `resume_session{id}` | resume picker / chosen session (an empty id means the most recent). If the session can't be loaded, send an `error`. |
| `list_skills{cwd,force_reload?}` | after each `session_configured` and directory change, and with `force_reload` when the Enable/Disable Skills view closes; reply with `skills_list` |
| `set_skill_enabled{path,enabled}` | a skill toggled in `/skills`; persist it (report failures with `error`) |
| `change_directory{cwd}` | `/cd [path]`: an existing directory, already resolved against the current one (`~` expanded). Answer with `session_configured` (`resumed:true`, the conversation in `initial_messages`, the new `cwd`), or just `session_updated{cwd}`; report failures with `error` |
| `fork_session{name?}` | `/fork [name]`: copy the conversation into a new session and continue there. Answer with the new session's `session_configured` (`resumed:true`, `initial_messages`, `forked_from` = the parent's id, `forked_from_title`, and `title` = `name` if given) |
| `list_hooks` | `/hooks`; reply with `hooks_list` |
| `list_tasks{limit}` | the agent command center opens (← on an empty prompt, or `/agents`), and again with 10 more for each "Show more"; reply with `task_list`. Enter on a task sends `resume_session`. |
| `list_mcp_servers` | `/mcp` or `/mcp verbose`; reply with `mcp_server_list` (the UI waits 10 s). `/mcp login <name>` is sent as `slash_command{name:"mcp",args:"login <name>"}`. |
| `resolve_elicitation{server_name,request_id,action,content?,persist?}` | answers an `elicitation_request`: `action` is `accept`, `decline` or `cancel` (Esc). `content` is the accepted form's answers by property name, in the schema's order (strings and booleans); `persist` is `session` or `always` for "Allow for this session" / "Always allow". |
| `list_workflows{run_id?}` | `/workflows` opens (the session's runs and the saved workflows), or a run is opened (`run_id`: that run's agents and log too); reply with `workflow_list`. See [Dynamic workflows](#dynamic-workflows). |
| `workflow_control{run_id,action,scope?}` | a key in `/workflows`: `action` is `pause`, `resume`, `stop`, `restart`, `save` (`scope` `user` or `project`) or `forget` |
| `set_hook_enabled{key,enabled}` / `trust_hooks{keys}` | a hook toggled or trusted in `/hooks`; persist it (report failures with `error`, e.g. `Failed to update hook config: …`) |
| `shutdown` | UI exit |

`user_input`, `interrupt`, `shell_command`, the approvals and
`selection_response` carry `thread_id` when they are for a subagent thread
(see [Subagents](#subagents)). Session-scoped ops also carry `session_id`
(see [Concurrent sessions](#concurrent-sessions)).

### Events (backend → UI)

Every event is optional. A turn is framed by `task_started` … `task_complete`
(or `turn_aborted`). `task_started` may carry `started_at` (when the turn
began), which the elapsed time counts from.

| event | renders as |
|---|---|
| `session_configured` | the header box. Set `resumed:true` when answering a resume, and `title` to name the conversation. `background_terminals:[{process_id,call_id,thread_id?,command,cwd?,os_pid?,recent_output?}]` lists the running background terminals of every thread of the session. Optional `permissions` (e.g. `workspace-write`) and `approval_mode` (e.g. `on-request`) show in `/status` and the status line. `initial_messages` replays a saved conversation: a list of event `msg` objects, e.g. `{"type":"user_message","message":"hi","images":["/tmp/a.png"]}` then `{"type":"agent_message","message":"…"}`, exec, patch, plan and tool events. |
| `session_updated{model?,reasoning_effort?,cwd?,permissions?,approval_mode?}` | a mid-session settings change (after `/model`, `/approvals`, …): prints `Model changed to …` / `Permissions updated to …` and updates the header, `/status` and the status line. Omitted fields keep their value. |
| `slash_commands{commands:[{name,description,available_during_task}]}` | adds backend commands to the `/` popup (each advertisement replaces the last). Names that clash with a built-in are ignored. |
| `session_title{title}` | renames the conversation (status line and window title `thread-name`) |
| `agent_message_delta` / `agent_message` | `• …` markdown streamed into scrollback line by line. Tables are held back until complete; dropped deltas are repaired from the final message. If another event (a command, a tool call) cuts the stream off first, a late `agent_message` with the same text is not printed again; one that extends it corrects the message where it first appeared. |
| `agent_reasoning_delta` / `agent_reasoning` / `agent_reasoning_section_break` | the latest `**title**` becomes the status header; the text goes to the Ctrl+T transcript as one gray italic cell per reasoning block (sections joined, the leading title dropped, as in Codex) |
| `exec_command_begin` / `output_delta` / `end` | `• Running` → `• Ran cmd`, with the first and last 5 output lines around `… +N lines (⌃t to view transcript)`. Reads, lists and searches merge into `• Explored`, with `(exit N)` on failures. `source` is `user_shell` for `!` commands and `unified_exec_startup` for background terminals, which also carry `process_id` (begin and end); `end` may repeat `command`. |
| `terminal_interaction{call_id,process_id,stdin}` | the agent polled (`stdin` empty) or wrote to a background terminal: `Waiting for background terminal` with the command under the status row; `• Waited for background terminal` / `↳ Interacted with background terminal` in the Ctrl+T transcript only |
| `exec_approval_request` / `apply_patch_approval_request` | numbered approval modal; Ctrl+A shows the full command or diff. An exec request may carry `proposed_prefix` (e.g. `["go","test"]`) to offer "don't ask again for commands that start with `go test`"; without it the option is "don't ask again for this command in this session". |
| `patch_apply_begin` / `end` | `• Edited path (+a -d)` with a line-numbered, tinted, syntax-highlighted diff; `✘ Failed to apply patch` on failure |
| `tool_call_begin` / `end` | `• Calling` / `• Called server.tool(args)` / `• Failed` |
| `plan_update` | `• Updated Plan · 1/3 complete` checklist |
| `thread_started{thread_id,nickname?,role?,path?,accepts_input?,model?}` / `thread_closed{thread_id}` | register / end a subagent thread. The thread's prompts are `user_message` events in it (see Subagents) |
| `collab_tool_call{call_id,tool,status,receiver_thread_ids,prompt,model,reasoning_effort,agents_states}` | `• Spawned Robie [explorer] (model effort)`, `• Sent input to …`, `• Waiting for …` / `• Finished waiting` with each agent's state, `• Resumed …`, `• Closed …` |
| `sub_agent_activity{kind,agent_thread_id,agent_path}` | ``• Started `/root/reviewer` `` (also `Interacted with`, `Interrupted`, `Completed`) |
| `selection_request{id,title,items,allow_freeform}` | a picker in place of the composer (digits, j/k, search when there are more than 9 items) |
| `session_list` | the resume picker |
| `skills_list{skills:[{name,display_name?,description?,short_description?,path,enabled,scope?}],errors?:[{path,message}]}` | the skills catalog for `$` mentions and `/skills` (disabled skills included; `plugin:skill` names show as `skill (plugin)`). New `errors` print `⚠ Skipped loading N skill(s) due to invalid SKILL.md files.` and one `⚠ path: message` line each. Reads of a listed `SKILL.md` show as `Read SKILL.md (name skill)`. Can also be sent unprompted. |
| `hooks_list{hooks:[{key,event,matcher?,source?,source_path?,plugin_id?,handler?,command?,async?,timeout_sec?,context_limit?,status_message?,enabled,trust}],warnings?,errors?}` | the `/hooks` browser. `event` is a Codex hook event (`PreToolUse`, `Stop`, …); `trust` is `managed`, `trusted`, `untrusted` or `modified` (the last two need review before they run). |
| `hook_started{run_id,event,status_message}` / `hook_completed{run_id,status,output:[{kind,text}]}` | a hook run: after 300 ms its message joins the status row (`· checking command policy`). A completed run whose output is only `context` leaves nothing; others print `• Blocked by hook` / `• Hook failed` / `• Hook stopped` with `  └ ` output lines, or `↳ Hook · warning`. `status` is `completed`, `failed`, `blocked` or `stopped`; `kind` is `warning`, `stop`, `feedback`, `context` or `error`. |
| `task_list{tasks:[{id,title?,preview?,cwd?,status?,updated_at,unread?,model?,reasoning_effort?}],has_more?}` | the agent command center, newest first. `status` is `needs_input`, `error`, `working`, `ready` or `inactive` (the default); `preview` is the first prompt (shown when there is no `title`). The conversation on screen shows its live state whatever the backend says. |
| `task_updated{task}` | one task's row changed (same fields as in `task_list`); sent unasked. Updates the command center in place and the footer's `N background tasks need input`; a task that starts waiting while in the background also sends a desktop notification. |
| `mcp_server_list{servers:[{name,status?,auth?,tools?:[{name,title?,description?}],resources?:[{name,title?,uri}],resource_templates?:[{name,title?,uri_template}]}]}` | the `/mcp` output (`🔌  MCP Tools`, one `• name: status (N tools)` row each, sorted by name; `/mcp verbose` adds auth, tools, resources and templates). `status` is `connected`, `starting`, `auth_required`, `failed`, `not_started`, `disabled` or `cancelled`; `auth` is `unsupported`, `not_logged_in`, `bearer_token`, `oauth` or `unknown`. |
| `mcp_startup_update{server,status,error?}` | MCP server startup (`starting`, then `ready`, `failed` or `cancelled`): `Booting MCP server: x` / `Starting MCP servers (1/3): y, z` in the status row. Messages typed meanwhile are queued until every server finished. Failures print `⚠ error`; at the end `⚠ MCP startup incomplete (failed: …)` and, for cancelled ones, `⚠ MCP startup interrupted. The following servers were not initialized: …`. Not tied to a session. |
| `elicitation_request{server_name,request_id,message,requested_schema?,kind?,tool_params?,persist?}` | an MCP server asks the user; see [MCP servers](#mcp-servers). Belongs in the attach catch-up while pending. |
| `workflow_updated{run,transition?,agents?,reset?,logs?,warning?}` | a workflow run changed: a transcript row when `transition` is set (its status changed: `• Started workflow name`, `• Workflow name completed`, …), the footer line and the `/workflows` view otherwise. `agents` are the rows that changed. See [Dynamic workflows](#dynamic-workflows). |
| `workflow_list{runs,saved?,run_id?,agents?,logs?}` | answers `list_workflows` |
| `token_count` | `N% context left` (or `NK used`) |
| `error` / `warning` / `background_event` | `■` red, `⚠`, dim `•` |
| `stream_error` | a transient detail line under the status row |

### Concurrent sessions

A backend may run several sessions at once, as Codex keeps a task running
when the command center switches to another. The UI shows one session at
a time, the *attached* one: the session of the last `session_configured`.
Everything here is optional; a backend that runs one conversation at a
time can ignore it. The full rules are in `protocol/sessions_live.go`.

- **Envelope.** Events may carry `session_id` next to `id` and
  `thread_id`. The UI drops events of any other session than the attached
  one, so a backend may broadcast. Events about the backend itself
  (`session_list`, `task_list`, `task_updated`, `slash_commands`,
  `skills_list`, `hooks_list`, `shutdown_complete`) are never dropped, and
  `session_configured` always attaches.
- **Switching does not stop a session.** The command center sends
  `resume_session` (Enter) or `slash_command{name:"new"}` (`n`) while a turn
  runs; that turn, its approvals and its subagents go on in the background.
- **Catch-up.** Answer the attach with `session_configured`
  (`initial_messages` = the history before the running turn) followed by
  live events that rebuild what a watcher would see now: the turn's
  `user_message`, `task_started` with `started_at` (the elapsed time goes
  on from there), the turn's events so far (deltas may be merged, finished
  calls sent as begin + end), every request still waiting for an answer,
  and each open subagent's `thread_started` and events. After that, send
  each later event of the session exactly once. The mock does this by
  recording and sending under the lock that attaching takes. A live
  `user_message` the UI didn't send itself (the catch-up's, or a message
  queued before the switch that runs later) is drawn when it arrives.
- **Ops name their session.** `user_input`, `shell_command`, `interrupt`,
  the approvals, `selection_response`, `rewind`, `slash_command`,
  `change_directory` and `fork_session` carry `session_id`: the session the
  UI was showing. Apply them to that session even if another is attached
  by now (the user answered, then switched). When the user switches away
  from a busy session, the messages queued behind its turn are sent to it
  this way, and run there. `interrupt{session_id}` is the command center's
  stop key.
- **Status.** Send `task_updated` when a background turn starts, finishes
  or starts waiting for the user; set `unread` for a task that finished or
  started waiting while it was not attached (attaching clears it).

```
stdout → {"id":"7","session_id":"s1","msg":{"type":"exec_approval_request","call_id":"c5","command":["go","test"]}}
stdout → {"msg":{"type":"task_updated","task":{"id":"s1","status":"needs_input","unread":true,"updated_at":"…"}}}
stdin  ← {"type":"exec_approval","call_id":"c5","decision":"approved","session_id":"s1"}
```

## Keys

These are the defaults. Ctrl+C, Ctrl+D, Ctrl+Z, Ctrl+V / Alt+V and the
`/` `!` `@` prefixes are fixed; everything else can be remapped with `/keymap`
(see [Settings](#settings)), and the hints on screen follow your bindings.

| key | action |
|---|---|
| Enter | send (queues while running, or sends now with `-steer`) |
| Tab | queue a message while running; complete in popups |
| Ctrl+J / Alt+Enter / Shift+Enter* | newline |
| `/` · `@` · `!` | command popup · fuzzy file search · shell mode |
| Esc | interrupt; close a popup. With an empty composer, Esc Esc opens backtrack: ←/→ pick a prompt, Enter rewinds. |
| Ctrl+C | clear input → interrupt → press twice to quit |
| ↑/↓, Ctrl+R / Ctrl+S | history (as in Codex, only from an empty prompt or an unedited recalled one with the cursor at its start or end; elsewhere the arrows move the cursor); reverse-i-search |
| Ctrl+W, Alt+Backspace, Ctrl+Backspace, Ctrl+U/K, Alt+D, Ctrl+Delete, Ctrl+Y | word and line kills, then yank |
| Ctrl+V / Alt+V | paste a clipboard image (needs `wl-paste` or `xclip`) |
| Ctrl+G | edit the prompt in `$VISUAL` / `$EDITOR` |
| Shift+← / Alt+↑ | pop the last queued message back for editing |
| Ctrl+T | transcript pager: `/` find, `n`/`N`, pgup/pgdn, home/end, q |
| Ctrl+O · Ctrl+L · Ctrl+Z | copy last response · clear the screen · suspend |
| ← | the agent command center (empty composer) |
| Alt+← / Alt+→ | watch the previous / next subagent thread (empty composer) |
| `?` | shortcut overlay (empty composer) |

\* Shift+Enter works only if the terminal reports it (kitty keyboard protocol);
the overlay shows ⇧enter or ⌃j accordingly.

Local slash commands: `/status`, `/diff` (opens a pager), `/transcript`,
`/resume`, `/copy`, `/export [file]`, `/clear`, `/cd [path]`, `/pwd`, `/fork [name]`,
`/mention`, `/skills`, `/hooks`, `/agents`, `/statusline`, `/title`, `/keymap`, `/ps`, `/stop` (`/clean`), `/workflows`, `/subagents`, `/quit`. The other built-in
commands, and the ones the backend advertises, are sent as `slash_command`.
An unknown `/name` is not sent: like Codex it prints
`Unrecognized command '/name'` and keeps the draft (paths such as
`/usr/bin/x` and text starting with a space are sent as prompts).
While a task runs, `/model`, `/approvals`, `/diff`, `/status`, `/copy`,
`/pwd`, `/mention`, `/skills`, `/hooks`, `/agents`, `/transcript`, `/statusline`, `/title`,
`/ps`, `/stop`, `/workflows`, `/subagents` and `/quit` still work; the rest wait for the turn to end.

## Skills

As in Codex, typing `$` opens a popup of the enabled skills from the
backend's `skills_list` (`› Repo Scout  [Skill] Summarize the repo layout`).
It filters as you type, ranking exact and prefix matches and your most used
skills first. Enter or Tab inserts `$name `, which is highlighted in the
composer, and the mentioned skills are sent with the prompt in
`user_input.skills`. Shell variables such as `$HOME` don't open it.

`/skills` offers **List skills** (types `$`) and **Enable/Disable Skills**: a
searchable `[x]` list where space or Enter toggles a skill
(`set_skill_enabled`) and Esc closes it with a summary such as
`Enabled 1 skill, disabled 1 skill`.

## MCP servers

The MCP servers belong to the backend; the UI shows them and answers them,
as Codex does.

- `/mcp` lists the servers with their status and tool count; `/mcp verbose`
  adds authentication, tools, resources and resource templates.
  `/mcp login <name>` asks the backend to sign in.
- While servers start (`mcp_startup_update`), the status row reads
  `Booting MCP server: docs` or `Starting MCP servers (1/3): postgres,
  tracker`, even with no turn running, and the window title spins. Messages
  you send are queued (with their preview) until the round is over.
  Failures and the round's summary print as `⚠` warnings.
- An `elicitation_request` with a `requested_schema` opens a form in place
  of the composer, one field at a time (`Field 1/4 (1 required
  unanswered)`): `string` properties take text, `boolean` ones are
  True/False, and `enum` (with `enumNames`) or `oneOf` `{const,title}`
  properties are a single choice; `title`, `description`, `default` and
  `required` are honored. Enter answers and moves on (submitting on the last
  field, or jumping to the first unanswered required one with "Answer
  required fields before submitting."), ←/→ or ⌃p/⌃n change field in
  choices (⌃p/⌃n and PgUp/PgDn in text), digits pick, Esc cancels and Ctrl+C
  clears the text first.
- Without a schema (or with an empty object) it asks for permission: Allow,
  Deny or Cancel, or with `kind:"tool_call"` Allow or Cancel under the
  first three `tool_params` (`query: …`). `persist:["session","always"]`
  adds "Allow for this session" and "Always allow".
- A schema the form can't show (numbers, multi-select) falls back to the
  approval modal: "Yes, provide the requested info", "No, but continue
  without it" and "Cancel this request".

Two deliberate differences from current Codex: the startup row shows even
when no turn is running, and startup warnings are transcript cells (Codex
now collects them in its warnings view).

### Connecting to servers (the official SDK)

The servers themselves are the backend's job. The mock connects to them
with the official Go SDK, `github.com/modelcontextprotocol/go-sdk` (v1.8.0,
vendored), which does the protocol: the handshake and version negotiation
(2026-07-28 down to 2024-11-05), paging, tools, resources, cancellation,
notifications, and the stdio and streamable HTTP transports.
`backend/mcpconn` adds what the SDK leaves to the application:

```go
cfg := mcpconn.ServerConfig{Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-everything"}}
t, err := cfg.Transport(logFile)          // stdio subprocess, or streamable HTTP with url
client := mcp.NewClient(&mcp.Implementation{Name: "my-agent", Version: "1.0"},
	&mcp.ClientOptions{ElicitationHandler: askTheUser})
start, cancel := context.WithTimeout(ctx, cfg.StartupTimeout())
cs, err := client.Connect(start, t, nil)
cancel()
if err != nil {
	return t.Explain(err)                 // "server exited with exit status 1: <last stderr line>", *AuthError, ...
}
defer cs.Close()
for tool, err := range cs.Tools(ctx, nil) { ... }   // pages for you; also Resources, ResourceTemplates
res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"message": "hi"}})
```

- **Config:** `ServerConfig` reads Codex's `[mcp_servers.<name>]` keys:
  `command`, `args`, `env`, `env_vars`, `cwd`, `url`,
  `bearer_token_env_var`, `http_headers`, `env_http_headers`, `enabled`,
  `startup_timeout_sec` (10), `tool_timeout_sec` (60), `enabled_tools`,
  `disabled_tools`. Stdio servers get only `HOME`, `PATH`, `USER`, `LANG`
  and a few more from your environment, plus `env_vars` and `env`.
- **Transports:** a stdio server runs in its own process group (Unix) and
  stops the spec's way (close stdin, then SIGTERM, then SIGKILL), with its
  stderr kept. HTTP requests carry the configured headers and token.
- **Errors:** `Explain` (a failed connect) and `Ended` (what
  `cs.Wait()` returned) give the exit status and last stderr line of a
  stdio server, or an `*AuthError` for a 401/403, which the SDK reports
  only as text.
- **Form order:** the SDK decodes an elicitation's `requestedSchema` into a
  map and loses its property order; `t.OrderedSchema(schema)` gives the
  server's bytes back, so the form asks in the server's order.
- **Which conversation asks:** a server on 2026-07-28 returns a form inside
  the tool call's result, and the SDK calls your handler with `CallTool`'s
  context; put your turn on it. An older server sends `elicitation/create`
  on its own, with no call context: route it to the call in flight on that
  server. The mock does both and turns the request into an
  `elicitation_request` for the UI.

### The mock's servers

With no `[mcp_servers]` in config.toml the mock starts its demo servers,
all real ones: `docs` and `tracker` (in-process), `github` (streamable HTTP
on 127.0.0.1, which answers 401 until `/mcp login github`) and `postgres`
(a subprocess that fails; `/reload-mcp` enables it). With `[mcp_servers]` it
starts those instead (`-log FILE` collects their stderr):

```toml
[mcp_servers.notes]
command = "python3"
args = ["/path/to/examples/mcp_server.py"]   # a stdio server in ~140 lines
tool_timeout_sec = 30

[mcp_servers.remote]
url = "https://example.com/mcp"
bearer_token_env_var = "REMOTE_MCP_TOKEN"
```

Then `/mcp`, `mcp call notes.add {"a": 2, "b": 3}` or `mcp call notes.greet`
(which asks for your name). The mock asks before running any tool not
annotated `readOnlyHint: true`; "Always allow" is kept in
`mcp-approvals.json` in the sessions directory. Startup errors use Codex's
wording: ``MCP client for `x` timed out after 10 seconds. Add or adjust
`startup_timeout_sec` …``, ``The `x` MCP server is not logged in.``

## Background terminals

The agent's shell tool can leave commands running: Codex's *unified exec*.
`backend/unifiedexec` is a complete implementation for a Go backend (the
mock uses it); `protocol/terminals.go` documents the events.

- **The tools.** `exec_command{cmd,workdir?,tty?,yield_time_ms?,max_output_tokens?}`
  starts `bash -lc cmd` and waits up to `yield_time_ms` (default 10 s,
  250 ms to 30 s). A command that finishes returns its output and
  `Process exited with code N`; one that is still running returns
  `Process running with session ID N` and keeps running, through the end of
  the turn and through interrupts. `write_stdin{session_id,chars?,yield_time_ms?}`
  types into it (with `tty:true`) or, with `chars` empty, polls it (5 s to
  300 s, returning early when it exits). Output is capped at 1 MiB (head and
  tail) and truncated to `max_output_tokens` (10 000) for the model.
- **How the model learns that one finished.** Codex pulls: nothing is added
  to the conversation when a process exits; the model sees the exit when it
  polls. Before each model request the backend can append a
  `<command_sessions>` developer message to the conversation history (not
  the system prompt) listing the sessions (`4821: running`,
  `5310: exited; poll to collect`); the mock always does (see its `-log`).
  Placement details: `HANDOVER-unified-exec.md`.
  A backend that would rather push can use `unifiedexec.Config.OnExit`.
- **In the UI.** The footer counts them, `1 background terminal running ·
  /ps to view · /stop to close` (after the status row while a turn runs).
  A command's cell runs like any other; once something else is committed
  after it, it is committed as `• Started cmd`, and its exit, whenever it
  comes, prints `• Ran cmd` with the output. `/ps` lists them with their
  last 3 lines of output; `/stop` (or `/clean`) kills them all. `/cd` is
  refused while any run.
- **Subagents** (as in Codex) each have their own: a helper's commands run
  on its own process manager, its model polls only those, they outlive its
  task and interrupts, and closing the helper kills them. `/cd` moves the
  helpers' later commands along with the main agent's. The footer, `/ps`
  and `/stop` are about the thread on screen. In the mock's `agents` demo
  Robie's indexer dies when he is closed, and Bob's test watcher keeps
  running in his thread.
- **Porting it to a real backend:** see
  [HANDOVER-unified-exec.md](HANDOVER-unified-exec.md) (the UI contract,
  wiring steps, exact model-facing texts, and the review results).

## Dynamic workflows

For work that fans out over many items, the agent can write a *workflow*:
a JavaScript script that starts subagents and decides from their results
what to start next (the design of Claude Code's dynamic workflows).
`backend/workflow` is a complete engine for a Go backend (the mock uses
it), `backend/workflow/wfproto` connects it to the protocol, and
`protocol/workflows.go` documents the events. It has been tested with
scripted agents only: no real model has written a script for it yet.

```js
export const meta = { name: 'audit-packages', description: 'Audit every package', phases: [{ title: 'Find' }, { title: 'Audit' }] }

// PACKAGES and FINDINGS are JSON Schemas, declared in the script.
phase('Find')
const found = await agent('List the Go packages of this repository.', { schema: PACKAGES })
phase('Audit')
const audits = await pipeline(found.packages,
  (pkg) => agent('Audit ' + pkg + ' for unchecked errors.', { label: pkg, schema: FINDINGS }),
  (audit, pkg) => audit.findings.length ? agent('Verify these findings in ' + pkg + ': ' + JSON.stringify(audit.findings), { schema: FINDINGS }) : audit)
return { audits }
```

- **The script API.** `agent(prompt, {schema?, label?, phase?, timeoutMs?,
  stallMs?})` starts one subagent and resolves to its final text, to the
  parsed and validated value when a JSON Schema is given, or to `null`
  when it failed. `parallel(list)` runs thunks side by side;
  `pipeline(items, ...stages)` sends each item through the stages on its
  own; `phase(title)` and `log(message)` feed the progress view; `args`
  is the caller's input. The script has no imports, files, network or
  timers.
- **The engine is independent of the UI and the protocol.** It needs one
  thing from a harness, `Spawner.Spawn(ctx, AgentRequest) (AgentResult,
  error)`, which runs a subagent. Scripts run in process on
  [goja](https://github.com/dop251/goja), a JavaScript interpreter in
  pure Go.
- **Limits.** 16 agents run at once per run and the rest queue in script
  order; 1,000 `agent()` calls per run; 4,096 items per `parallel` or
  `pipeline` call; one warning when a run passes 25 agents. Output that
  does not fit its schema is asked for again, up to 5 times.
- **Pause, resume, restart.** Every finished agent is written to the
  run's journal. A resume runs the script again from the top and answers
  the calls it recognises from the journal, up to the first call that
  has to run for real; from there on agents run. So a half-done fan-out
  keeps its finished items. That needs deterministic scripts:
  `Date.now()`, `new Date()` and `Math.random()` throw. Runs are on disk
  and survive a restart of the backend (they come back paused), and two
  programs can share the folder: a run executes in one of them. A failed
  run can be resumed with a corrected script.
- **In the UI.** The run goes on in the background while you keep
  working. The transcript gets a row when it starts and when it ends,
  the footer shows `workflow audit-packages running · 5/8 agents ·
  /workflows to view`, and the agent reports the result in a turn of its
  own. `/workflows` lists the session's runs and the saved workflows:
  Enter opens a run (phases with progress bars, one row per agent, the
  log), Enter on an agent shows that agent's transcript, and `p` pauses,
  `r` resumes, `x` stops, `R` restarts (asked twice), `s` / `S` save the
  script for the user or the project, `f` forgets the run (asked twice).
- **Saved workflows** are `<name>.js` files, in `.agenttui/workflows` of
  the project or in the user's folder, and each is a slash command:
  `/audit-packages some args`.
- **Not a sandbox.** The script cannot reach files or the network because
  the runtime has no such functions; it is not isolated against a script
  that uses CPU or memory without end (stopping the run interrupts it).
- **Compared with Claude Code:** the script API, limits, background
  runs, resume and saved workflows are covered. There is no input from
  the user in the middle of a run (Claude Code has none either), and
  prompt-cache sharing between agents and usage budgets are left to the
  harness.
- **Porting it to a real backend:** see
  [HANDOVER-workflows.md](HANDOVER-workflows.md) (the `Spawner`, the tool
  definition and authoring guide for the model, events, result delivery,
  and the resume rules).

## Directories, forks and hooks

`/cd [path]` (default `~`) changes the session's working directory. The
path is resolved against the current directory and checked first
(`Cannot access directory …`, `Not a directory: …`); it needs an idle main
session with nothing queued and no background terminals. The backend's answer redraws the conversation,
then `• Working directory changed to: ~/dir`.

`/fork [name]` continues the conversation in a copy. While the backend
creates it, `Forking conversation…` replaces the composer; then the fork is
redrawn from the top with `• Thread forked from <title> (<id>)` under the
header and `• Fork created. You can continue here.` at the end. `/status`
shows `Forked from:`. A session needs at least one prompt to be forked.

`/hooks` lists the backend's lifecycle hooks per event (installed, active
and needing review). Enter opens an event's hooks with their details;
space or Enter turns one on or off, `t` trusts the selected hook (or, on
the events page, all of them), Esc goes back. Managed hooks can't be
changed, and new or modified hooks must be trusted before they can run.

## Agent command center

← on an empty prompt (or `/agents`) opens Codex' agent command center
full-screen: the backend's tasks (`task_list`) grouped by project, with
status tabs (`All`, `Needs you`, `Working`, `Ready`, `Inactive`; Tab /
Shift+Tab), a status dot (red ● needs input, red ! error, green ● working,
cyan ○ ready, gray ○ inactive, blue ● unread) and the time of the last
update. From 90 columns a details pane shows the selected task's model,
project and prompt.

↑/↓ (or j/k) move, PgUp/PgDn page, Enter or → opens a task (resumes it;
the current one just returns to the chat), Esc goes back, `n` starts a new
task, `x` stops a working or waiting task, `g` cycles the grouping
(Project, Directory, Status, Model), `?` lists the shortcuts and "Show
more" loads ten more tasks. Codex' search, rename, fork, archive, hide,
delete and pins are not ported yet.

The center opens on the tab and grouping it was left on, also in the
next run (saved as `tui.agents_view` in the settings file). `n` starts the
new task on a cleared screen, as opening a task does; `/new` typed in the
prompt keeps the old chat above the new header, as in Codex.

Opening another task (or `n`) while a turn runs does not stop it: like
Codex, the task goes on in the background, the messages queued behind it
are sent to it, and its row updates live (Working, Needs input, then Ready
with the unread dot). When a background task waits on an approval or a
question, the footer says `1 background task needs input · ← to view`;
opening it shows the request again. Coming back to a task that is still
running replays its history and picks the turn up where it is (see
[Concurrent sessions](#concurrent-sessions)).

## Subagents

A backend that runs helper agents (Codex' multi-agent mode) gives each
one a thread id. Events for that thread carry it in the envelope; events
without one belong to the main conversation:

```
{"msg":{"type":"thread_started","thread_id":"t1","nickname":"Robie","role":"explorer"}}
{"thread_id":"t1","msg":{"type":"user_message","message":"Map the repository layout."}}
{"thread_id":"t1","msg":{"type":"exec_command_begin","call_id":"c1","command":["ls"]}}
```

- The main transcript shows the collab rows. Each thread's own events
  build that thread's transcript off screen.
- Send a thread's input as a `user_message` in that thread: the task it was
  spawned with and each later instruction from the parent. As in Codex,
  the thread's view shows them as `› …` prompts, so you can see what the
  helper was asked. Input you type into the thread is drawn when you send
  it; its `user_message` echo is not drawn again. The main thread works the
  same way: your input's echo is skipped, any other live `user_message` is
  drawn.
- `/subagents` lists main and the open threads (`(current)`,
  `(needs approval)` first). Alt+←/→ cycle through them with an empty
  composer. A closed thread drops out of both (Codex keeps it, dimmed); an
  open helper that has finished its task stays, so you can send it more
  work. Switching clears the screen and reprints the chosen thread,
  and the footer names it (`Main [default]`, `Robie [explorer]`,
  `` `/root/reviewer` ``).
- Input, `!` commands and Esc / Ctrl+C go to the watched thread (with its
  `thread_id`). A thread with `accepts_input:false` (or a `path` and no
  `accepts_input`) is parent-owned: the composer reads "Viewing sub-agent —
  direct input is disabled" and refuses prompts.
- An approval or question from a thread you aren't watching opens where you
  are, under a `Thread: <name>` header; `o` opens that thread.
- When the watched thread closes, the UI switches back to main. Once every
  helper is closed, `/subagents` says so and the footer stops naming the
  thread. For path-addressed agents,
  `/subagents` first prints a "Sub-agents running" summary.

**Revert.** With an empty composer, Esc Esc opens the transcript in backtrack
mode; ←/→ (or h/l) pick an earlier prompt and Enter reverts to it. The UI
sends `rewind{user_message_index}`, drops that prompt and everything after it
from the transcript, prints "Conversation reverted to this point. File
changes are unchanged.", and puts the prompt (with its images) back in the
composer for editing. Reverting is refused while a turn runs or while steered
input is pending.

## Settings

`$XDG_CONFIG_HOME/agenttui/config.toml` (or `-config FILE`). `/statusline`,
`/title` and `/keymap` rewrite it, and so does the agent command center when
its tab or grouping changed; unknown keys or an invalid keymap stop the UI
at startup with an error.

```toml
[tui]
status_line = ["model-with-reasoning", "current-dir", "git-branch", "context-remaining"]
status_line_use_colors = true
terminal_title = ["activity", "thread-name", "project-name"]

[tui.agents_view]                   # the command center's last view
filter = "working"                  # all, needs_you, working, ready, inactive
group = "directory"                 # project, directory, status, model

[tui.keymap.global]
open_transcript = "f5"              # one key
copy = ["ctrl-o", "leader c"]       # alternatives; "leader" is ctrl-x by default

[tui.keymap.composer]
toggle_shortcuts = []               # unbind
```

**Status line and window title** (`/statusline`, `/title`): a picker where
space toggles an item, ←/→ reorder it, typing searches, and a live preview
shows the result. Enter saves and Esc cancels. `/statusline model git-branch`
sets items for this session only (without saving), and `/statusline --clear`
hides the line.
Status line items are joined with ` · ` above the footer hint; title items
are joined with ` | `. Items:
`model` `model-with-reasoning` `reasoning` `current-dir` `project-name`
`hostname` `git-branch` `branch-changes` `run-state` `context-remaining`
`context-used` `context-window-size` `used-tokens` `total-input-tokens`
`total-output-tokens` `app-version` `thread-id` `thread-name` `thread-title`
`task-progress` `permissions` `approval-mode`; the title adds `app-name` and `activity` (a spinner while
working, a blinking "Action Required" while input is needed). The defaults
are `model-with-reasoning, current-dir, thread-name` and
`activity, thread-name, project-name`.

**Keymap** (`/keymap`): browse actions by group (All, Common, Customized,
Unbound, App, Composer, Editor, Navigation, Approval) or search them, then
replace a key, add an alternative, bind a two-stroke chord (`ctrl-x ctrl-t`)
or a `leader` key, or remove your override. Conflicts are shown before
anything is saved, and changes apply immediately. `/keymap debug` shows
exactly what your terminal sends for a key. Contexts are `global`, `chat`,
`composer`, `editor`, `pager`, `list` and `approval`. Key names look like
`ctrl-t`, `alt-enter`, `shift-left`, `page-down`, `f5` or `minus`.

## gnome-terminal notes

- **Inline, not fullscreen.** The transcript is the terminal's real
  scrollback: scrollbar, wheel, Ctrl+Shift+F and selection all work. Mouse
  reporting is never enabled.
- **Resize reflow** (as in Codex): after a width change the screen and the
  scrollback are cleared, and the transcript is re-emitted at the new width.
  This also clears shell output from before the session started; use
  `-no-reflow` to keep it.
- **Where the composer sits.** The live area is anchored at its top row, as
  in Codex: output inserted above pushes it down until it reaches the bottom,
  and after a turn it stays on the last rows. Specifically:
  - The resume picker is full-screen (alternate screen). Resuming from inside
    a session clears the screen and replays the chosen conversation, as Codex
    does when switching threads.
  - Closing a tall overlay (`/keymap`, `/statusline`, a long picker or
    approval) rebuilds the screen so the composer returns to the bottom.
  - Esc Esc rewinds rebuild the screen from the trimmed transcript.
  - A short popup (e.g. the `/` command list) leaves blank rows under the
    composer when it closes, until the next output fills them. Codex behaves
    the same way.
- **Colors.** Text uses the 16 ANSI colors, so your profile's palette applies.
  The prompt bands, the shimmer and the diff tints are blended from the real
  background, read via OSC 11.
- **Links** are OSC 8 hyperlinks showing only their label (Ctrl+click opens
  them). As in Codex, that applies to web links in terminals known to
  support OSC 8 (VTE/gnome-terminal, kitty, iTerm2, WezTerm, Ghostty,
  Alacritty, Konsole, Windows Terminal, VS Code). Elsewhere, and under
  tmux, screen or zellij, links read `label (url)`.
- **Keys VTE can't tell apart.** VTE has neither the kitty keyboard protocol
  nor xterm's modifyOtherKeys, so some combinations arrive as the bytes of
  others:
  - Ctrl+Backspace sends ^H, the same byte as Ctrl+H. When the terminal's
    Backspace sends DEL (the default; checked through the terminal's erase
    character), ^H is taken as Ctrl+Backspace and deletes the previous word.
    A custom `ctrl-h` binding still fires when `ctrl-backspace` is unbound.
  - Ctrl+Shift+*letter* sends the same byte as Ctrl+*letter*. A
    `ctrl-shift-<letter>` binding (and `ctrl-alt-shift-<letter>`) therefore
    also fires on Ctrl+*letter* when nothing in the active context is bound
    to Ctrl+*letter* itself. `/keymap` says so when it captures a key.
    Ctrl+Shift with arrows, Delete, Home/End and function keys is reported
    distinctly and works as is.
  - Ctrl+Delete (delete the next word) is reported distinctly.
- **Clipboard.** VTE ignores OSC 52, so `/copy` and Ctrl+O use `wl-copy`,
  `xclip` or `xsel`.
- **Notifications.** When the window is unfocused, a finished turn or an
  approval or question rings the bell and sends OSC 777 (desktop notifications
  in Fedora and Ubuntu builds). The window title shows a spinner while
  working, and a blinking `[ ! ] Action Required` while input is needed.

## Performance

Bubble Tea redraws after every event, so the per-event and per-frame paths
are kept incremental. `go test ./tui -run X -bench .` (Update + View per
event, 4 vCPU):

| scenario | before | now |
|---|---|---|
| stream a 25 KB answer in 4-byte deltas | 108 s | 0.26 s |
| one delta into a 20 KB code block that is still open | 51 ms | 3 ms |
| 8 MB of live command output in 4 KB chunks | 291 s | 0.12 s |
| resume a 300-turn session (16.5k lines) | 1.4 s | 0.11 s |
| one Ctrl+T pager frame over that session | 14 ms | 0.1 ms |
| idle frame while a turn runs | 11 ms | 0.03 ms |

What makes this work:

- **Streaming.** Only the markdown after the last finished block is
  re-rendered. A randomized test checks the output is identical to a full
  render. A code block that is still open is highlighted from a few lines
  before its end, reusing the rows above once the lexer is seen to
  resynchronise there; a finished answer is highlighted whole.
- **Event batching.** Events are applied in batches of up to 512 per frame,
  and adjacent text deltas in a batch are merged, so the answer is rendered
  once per frame.
- **Live command output** follows Codex: a 1 MiB budget, then the first and
  last 50 lines, with very long lines shortened in the middle.
- **Caches** for highlighted code (bounded by the size of what it holds;
  tokens of one type share a style), styled spans, the pager's search text
  and the approval body.

## Parity with Codex

This was checked against an inventory of the Codex TUI source and its render
snapshots.

**Implemented**
- **Transcript cells:** user, agent, reasoning, exec ("Ran", "You ran",
  "Explored"), patch, plan, tool calls, approval records, errors and warnings,
  session header, turn separator.
- **Streaming:** newline-gated commits, a live tail, table holdback, and repair
  of dropped deltas.
- **Composer:**
  - Emacs-style editing keys, kill and yank, history, reverse-i-search.
  - Large pastes collapse into placeholders that delete as a unit; image
    attachments.
  - External editor, `!` shell mode, queued messages with their preview.
  - Footer modes and the `?` overlay.
- **Popups and modals:**
  - Slash and `@` popups.
  - Approval modal with its variants' options and "view all".
  - Generic pickers and questions, resume picker.
  - Skills: the `$` popup, `/skills` and Enable/Disable Skills, `SKILL.md`
    read labels and load warnings.
- **Transcript and history:** Ctrl+T transcript with find; Esc Esc
  backtrack and rewind; resize reflow.
- **Rendering:**
  - Markdown with tables (falling back to records when narrow), task lists,
    nested lists, quotes, rules and highlighted code. Headings are drawn
    without their `#` marks, in Codex's per-level styles (h1 bold
    underlined, h2 bold, h3 bold italic, h4–h6 italic); setext (`===` / `---` underlined)
    headings, closing `#`s and headings in list items are supported.
  - Lists follow CommonMark and Codex: items nest by content column, ordered
    lists count from their first number, and a blank row follows an item
    that took more than one row. A different marker starts a new list.
    Quotes and code blocks can sit inside an item. Empty items and items
    whose text starts on the next line are supported. Ordered markers are
    light blue; quotes are green throughout.
  - HTML entities ending in `;` are decoded, as in CommonMark (so
    `?a=1&region=2` stays as written). HTML blocks and indented code are
    shown verbatim; an indented `# x` or `- x` is code. A `md`/`markdown`
    fence that holds a table is rendered as markdown.
  - Local file links show their label plus the target in code style,
    relative to the session directory, with `#L12C3` shown as `:12:3`.
  - TeX math, as in Codex: `$…$` and `\(…\)` inline, standalone `$$…$$`
    and `\[…\]` display formulas, laid out in Unicode (scripts, fractions,
    roots, `\mathbb`, accents, `\sum`/`\int` limits, `aligned` and
    `pmatrix`, `\boxed`, …). Code, links and HTML are left alone, and so are
    `$5`, `$HOME` and `echo $$`. Unsupported formulas, and display layouts
    wider than the terminal, stay as written. While streaming, an unclosed
    display formula stays in the live area until it closes.
  - Diffs with tints and highlighting.
- **Terminal and session:** title, notifications, resume, `/copy`,
  `/export`, `/clear`, `/cd`, `/fork`.
- **Agent command center:** ← / `/agents`, status tabs, grouping, details
  pane, "Show more", tasks that keep running in the background, `x` stop
  (search, rename and the other task actions not yet).
- **MCP:** `/mcp` and `/mcp verbose`, the startup status row with held
  input and its warnings, elicitation forms and tool-call approvals
  (including the remembered answers), and the approval fallback.
- **Hooks:** the `/hooks` browser (enable, trust, details) and hook run
  rows and cells.
- **Background terminals:** the footer count, "Started" cells and late
  "Ran" cells, `Waiting for background terminal`, the wait and interaction
  transcript cells, `/ps`, `/stop` (`/clean`), and the reference
  `backend/unifiedexec` (exec_command, write_stdin, `<command_sessions>`).
- **Dynamic workflows** (after Claude Code, not Codex): the reference
  `backend/workflow` engine, transcript rows, the footer line and
  `/workflows`.
- **Subagents:** collab and activity rows, per-thread transcripts,
  `/subagents`, Alt+←/→, cross-thread approvals, parent-owned threads,
  the running-agents feed.
- **Settings:** configurable status line and window title (`/statusline`,
  `/title`); remappable keymap with chords, leader and the `/keymap` editor
  and inspector.

**Not ported**

- **Codex-specific:** login and onboarding, model catalog and rate-limit
  cards, the MCP OAuth flow (the backend's: `/mcp login` is forwarded; the
  mock fakes it for its demo server), plugins and apps, voice
  and realtime, side conversations, worktrees,
  goals, pets, Daybreak, update prompts. Generic equivalents are the
  backend-driven `selection_request` and slash-command forwarding.
- **Secondary, not done yet:**
  - The fullscreen "owned transcript" mode, with mouse selection and semantic
    copy.
  - Vim mode.
  - Mermaid diagrams, reference-style links (`[text][ref]`), Codex file
    citations and follow-up directives.
  - Emphasis and links that span a soft line break (`**a\nb**`), which
    stay literal.
  - Table column sizing differs from Codex's in some narrow layouts.
  - Smooth line-by-line commit animation. Lines appear as soon as they
    complete, which is equivalent to Codex's catch-up mode.
  - Raw mode (`/raw`); the warnings view (F2).
  - Inline image previews (Kitty/Sixel; VTE has no Kitty graphics).
  - Paste-burst detection for terminals without bracketed paste. VTE has
    bracketed paste.

## Testing

```bash
go test ./...
```

- **Unit and model tests** (`tui/`, `protocol/`, `backend/`) feed events and
  keys straight into the UI model. They include randomized markdown
  streaming checks and benchmarks (`go test ./tui -run X -bench .`).
- **Model fuzzer** (`TestModelFuzz`) drives the model with random keys,
  pastes, resizes and backend events, and checks every frame for panics
  and for rows wider or taller than the terminal. It runs 15 seeds by
  default; `FUZZ_SEEDS=400 go test ./tui -run ModelFuzz` runs more, and
  `FUZZ_SEED=n` replays one.
- **End-to-end tests** (`e2e/`) build the real binary, run it in tmux (a
  real terminal emulator) with an isolated `$HOME`, type keys like a user
  and read the screen and scrollback back. They cover:
  - startup, quitting and the shortcut overlay;
  - chat turns, history and Ctrl+R, multi-line prompts, queueing and Esc
    interrupt;
  - `!` shell commands, approvals (approve, prefix rule, decline) and
    question pickers;
  - slash commands, `/approvals` and `/model` (also during a turn),
    `/statusline` and `/export`;
  - the Ctrl+T pager and find, Esc Esc rewind and `@` file mentions;
  - resume (picker and `-last`), resize reflow and subagents;
  - the agent command center (←, Esc back, Enter resumes);
  - background tasks: a turn that goes on while another task is open (back
    after it finished and mid-turn, each message shown once), a queued
    message that runs there after the switch and its turn's elapsed time,
    an approval that waits in the background, and `x` stop;
  - skills: the `$` popup, mentions and Enable/Disable Skills;
  - MCP: `/mcp` and `/mcp verbose`, `/mcp login`, a tool approval for the
    session, the issue form with its validation, Esc cancel, messages
    held during `/reload-mcp`, and `examples/mcp_server.py` configured in
    config.toml;
  - workflows: a run started by the agent, `/workflows`, pause and
    resume with reused agents, save, and the saved slash command;
  - layout: the composer stays on the last row after turns, approvals,
    `/resume` inside a session and closing `/keymap`;
  - the stdio backend (`examples/echo_agent.py`).

  They need `tmux` (and `python3` for the stdio test); they are skipped
  without tmux or with `-short`. A failing test prints the final screen.

## Layout

```
protocol/        backend contract + JSONL codec (protocol.go, sessions.go, interaction.go, skills.go, lineage.go, hooks.go, tasks.go, mcp.go, terminals.go, workflows.go, wire.go)
config/          settings file (TOML)
backend/mock     scripted demo agent: sessions, demo history, pickers, rewind, skills, /cd, /fork, hooks, tasks, MCP servers, background terminals, workflows, real "!" commands
backend/unifiedexec  Codex's unified exec: exec_command / write_stdin tools, background processes (PTY or pipes), output limits, <command_sessions>
backend/workflow  dynamic workflows: the script runtime (goja), agent / parallel / pipeline, limits, journal and resume, saved workflows, the model's tool and guide; wfproto connects it to the protocol
backend/mcpconn  [mcp_servers] config, stdio and HTTP transports and error reasons for the official MCP Go SDK
backend/stdio    subprocess adapter (any language)
tui/             the UI (app, cells, exec, diff, markdown, highlight, composer, popups,
                 approval, interaction, pager, printer, resume, surfaces, keymap, agents, skills, lineage, hooks, center, mcp, terminals, workflows)
cmd/agenttui     entry point
e2e/             end-to-end tests: the real binary in tmux, driven by keystrokes
examples/        echo_agent.py reference backend, mcp_server.py stdio MCP server
```
