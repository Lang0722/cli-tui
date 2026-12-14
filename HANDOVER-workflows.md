# Handover: dynamic workflows in the real harness

This note is for whoever connects the workflow engine to the real agent
harness. The reference runs today against the TUI with the mock backend:
start `./agenttui`, type `run a workflow to audit the packages` (or
`run a large workflow over many items` for 41 agents and a queue), open
`/workflows`, press Enter on the run, then `p` to pause, `r` to resume,
`s` to save it and run it again as a slash command.

It follows Claude Code's *dynamic workflows*: the model writes a
JavaScript script at run time, and a deterministic runtime executes it.
The script does no work itself; it starts subagents with `agent()` and
decides from their results what to start next.

## Who does what

| Part | Responsibility |
|---|---|
| `backend/workflow` (the engine) | Runs the script, enforces the limits, queues agents, validates structured output, journals results, pauses, resumes, restarts, stores saved workflows, reports progress. Knows nothing of the TUI or the wire protocol. |
| The harness | Runs one subagent when asked (`Spawner`), offers the `workflow` tool to its main model, forwards progress events to the UI, and gives the model the run's result when it ends. |
| The TUI | Shows state only: transcript rows, a footer line, `/workflows`. It sends pause, resume, stop, restart, save and forget. |

The engine's only dependency on the harness is this interface:

```go
type Spawner interface {
    Spawn(ctx context.Context, req AgentRequest) (AgentResult, error)
}
```

`backend/workflow/wfproto` is the bridge between the engine and this
repository's UI protocol: it converts the engine's state into protocol
events and carries out the UI's two ops. A Go backend that speaks this
protocol calls its functions (the steps below name them) and writes no
conversion code of its own. The engine itself imports neither.

## Where things are

| Path | What it is |
|---|---|
| `backend/workflow/workflow.go` | Package overview and the public types: `Spawner`, `AgentRequest`, `AgentResult`, `Config`, `RunState`, `AgentState`, `Event`. |
| `backend/workflow/engine.go` | `Open`, `Start`, `Resume`, `Restart`, `Pause`, `Stop`, `Wait`, `Run`, `Runs`, `Agents`, `Script`, `MarkReported`, `Forget`, `Close`; runs on disk, shared between processes. |
| `backend/workflow/lock*.go` | The per-run file lock that lets several processes use one `Dir`. |
| `backend/workflow/exec.go` | One execution of a script: the loop that owns the JavaScript VM, `agent()`, retries, the slot queue. |
| `backend/workflow/script.go` | Parsing, the `meta` check, and the JavaScript prelude (`parallel`, `pipeline`, the determinism guards). |
| `backend/workflow/journal.go` | The per-run journal and call identity. |
| `backend/workflow/saved.go` | Saved workflows (project and user folders). |
| `backend/workflow/tool.go` | The `workflow` tool definition, `CallTool`, `ResultText`, and `Guide()`, the authoring reference for the model. |
| `backend/workflow/batch.go` | `Batcher`: turns engine events into a few updates a second per run. |
| `backend/workflow/wfproto` | Engine ↔ protocol: `Updated`, `Recorded`, `Runs`, `List`, `Control`, `Commands`, `StartCommand`, `Unreported`, `Owns`. |
| `backend/mock/workflows.go` | The worked example of wiring it into a backend (~500 lines). |
| `protocol/workflows.go` | The UI contract, as a doc comment. |
| `tui/workflows.go` | What the UI does with it. |
| Tests | `backend/workflow/*_test.go` (`regress_test.go` holds one test per bug the reviews found), `backend/workflow/wfproto/wfproto_test.go`, `backend/mock/workflows*_test.go`, `protocol/workflows_test.go`, `tui/workflows*_test.go`, `e2e/workflows_test.go` (the real program in a terminal). |

## Wiring steps

### 1. Open one engine

```go
batcher := workflow.NewBatcher(150*time.Millisecond, onBatch)
eng, err := workflow.Open(workflow.Config{
    Spawner:  mySpawner,
    Dir:      filepath.Join(stateDir, "workflows", "runs"),
    UserDir:  filepath.Join(stateDir, "workflows", "saved"),
    Reserved: commandNames, // every /name that already means something
    OnEvent:  batcher.Event,
})
```

One engine serves every session; a run records which session started it
in `RunState.Owner`. Call `eng.Close()` on shutdown: it pauses what is
running and waits for the agents to return.

- **Who is calling.** Calls made for a session take a
  `workflow.Caller{Owner, ProjectDir}`: the session's id, and the folder
  of project workflows of the directory that session works in
  (`<cwd>/.agenttui/workflows` in the mock). Sessions in different
  directories then see different project workflows. `Config.ProjectDir`
  is only the default for a harness with a single directory.
- **Reserved names.** A saved workflow becomes `/name`. Put the
  harness's own slash commands and the UI's (`tui.DefaultCommands`) in
  `Config.Reserved`: a workflow cannot be saved under such a name, and a
  file that has one is listed with an error and not run.
- **Runs survive the process.** `Open` loads the runs found in `Dir`. A
  run that was running when the process died is loaded as paused, and
  resumes from its journal like any paused run.
- **Several processes may share `Dir`** (two terminals of the same
  user). A run executes in one process, which holds a lock file in the
  run's folder; the others see its state from `run.json` and get
  `workflow.ErrElsewhere` when they try to pause, stop, resume, restart
  or forget it. They do not receive its progress events: the UI of the
  other process shows it as of the last `Runs()` call. When the owning
  process is gone, any other one may resume the run.

### 2. Implement `Spawner`

`Spawn` runs one subagent to the end and returns its final message. It
is called from many goroutines at once (up to `MaxConcurrent` per run).

- **Context.** `ctx` is cancelled on pause, stop, a stall restart and a
  timeout. `Spawn` must return soon after: the engine waits for every
  agent, and so do `Close` and the next `Resume`. Whatever it returns
  after the cancellation is thrown away, result or error, so a
  half-written answer does no harm and the agent runs again on resume.
- **`req.Prompt`** is all the agent gets. It has no view of the
  conversation or of other agents.
- **`req.Schema`** (may be nil) is a JSON Schema for the answer. Make the
  agent answer in JSON, by whatever means the harness has: a forced
  final tool call whose input schema is `req.Schema` is the most
  reliable. Return the JSON in `AgentResult.Output`; when it is empty
  the engine looks for JSON in `Text` (the last value in the text that
  fits the schema, so prose around it or an example before it does not
  matter). The engine validates the answer and, when it does not fit,
  calls `Spawn` again with `req.Attempt` raised and `req.Feedback`
  saying what was wrong (`Config.SchemaAttempts` spawns in all, 5). Put
  `Feedback` in the retry's prompt. A harness whose agents can only
  answer in text can pass `req.Instructions()` as the prompt: it is
  `Prompt` plus the schema, how to answer, and the feedback.
- **`req.Options`** are the `agent()` options the engine does not read
  itself (`model`, and whatever else the harness wants to support).
  They are part of a call's identity for resume.
- **`req.Started(threadID)`** tells the engine which thread runs the
  agent, so the UI can open its transcript from the progress row.
- **`req.Heartbeat()`** on every sign of life (a model delta, a tool
  call). It only matters when a stall timeout is set (`StallTimeout`, or
  `stallMs` on a call), and the watchdog arms itself the first time any
  agent calls it: a harness that never calls `Heartbeat` has no stall
  detection, and one that calls it must call it for every agent.
- **Usage limits.** Return a `*workflow.RateLimitError{RetryAfter: d}`;
  the engine shows the agent as waiting and spawns it again after `d`,
  without counting a failure and without a limit on how often. Return an
  ordinary error once the harness wants to give up.
- **Any other error** makes that `agent()` call resolve to `null` in the
  script. It does not fail the run.
- **Tokens** in the result feed the run's total.

In the UI protocol each agent is an ordinary subagent thread: announce
it with `ThreadStarted` (with a `Path`, so it is parent-owned and takes
no direct input), tag its events with the thread id, and close it when
it is done. The mock's `workflowSpawner.Spawn` does exactly this.

`Spawn` can be called for a session that is not loaded (a run goes on
after its conversation was closed, or is resumed from another one). Load
the session, or fail the call; the mock loads it, and pauses the run
when it cannot.

Subagent permission prompts go through the harness's own approval flow.
The engine has no part in it.

### 3. Offer the tool and the guide to the model

- `eng.Tool()` is the tool definition (name `workflow`, description,
  input schema: `script`, `name`, `args`, `resumeFromRunId`).
- `eng.Guide()` is the authoring reference with this engine's limits
  filled in. Put it in the system prompt, or load it when the user asks
  for a workflow (it is about 650 words plus an example;
  `TestGuideExample` runs that example).
- On a call: `text, run, err := eng.CallTool(caller, input)`, where
  `caller` is the session's `workflow.Caller`. Return `text` as the tool
  result. On an error (a script that does not parse, an unknown name),
  return the error text as a failed tool result: the messages are
  written for the model to correct the script, with line and column
  numbers of the script as the model wrote it.
- `resumeFromRunId` only reaches a run of the calling session; another
  session's run id answers "no such run".

The tool returns at once. The run goes on in the background and the
turn ends normally.

The tool description tells the model to call it only when the user
asked for a workflow in their own words. That is the opt-in Claude Code
uses; a permission prompt on the tool call is a harness decision.

### 4. Forward progress to the UI

`Batcher` calls its sink with a `Batch` per run: at once for a status
change or a warning, after at most the interval otherwise.
`wfproto.Updated(batch)` is the event to send (see `onWorkflowBatch` in
the mock):

- **`batch.Transition`** (started, paused, resumed, stopped, completed,
  failed): send it, **and record `wfproto.Recorded(upd)` in the
  session's history**. The UI prints a transcript row for exactly the
  updates that carry `transition`, live or replayed; the recorded copy
  is the run and the flag without the agent rows.
- **Otherwise it is progress** (counts, agent rows, a run that is being
  paused): send it to whoever is attached, do not record it.
- **Keep the order.** Send updates and `workflow_list` replies through
  the same lock, and build a list inside it (the mock builds and sends
  it under the session's send lock). A list that was taken before an
  update but arrives after it would otherwise show an older state; the
  UI ignores what it can tell is older, but it cannot tell everything.
- **A session with runs is not disposable.** A harness that drops or
  hides conversations nobody typed into must keep one whose only content
  is a workflow started from a slash command: `wfproto.Owns(eng, id)`.

Put the session's runs in `SessionConfigured.Workflows` on every attach:
`wfproto.Runs(eng, owner)`, the runs that are going and the 50 most
recent others.

### 5. Give the model the result

A run that completed or failed has an outcome the model must be told:
`RunState.Unreported()`. When the owning session has no turn running,
start a turn whose input is `workflow.ResultText(run)` and call
`eng.MarkReported(run.ID)` once it is delivered. This is the one place
the run's output enters the main conversation: the agents' work never
does, which is what keeps the context small.

Check for unreported runs in two places: when a batch with `Transition`
arrives, and when a session is loaded (`wfproto.Unreported(eng, owner)`,
oldest first). The mark is stored with the run, so an outcome that could
not be delivered before the program closed is delivered after the next
start, and none is delivered twice. A resume or restart clears it.

`ResultText` also words paused and stopped runs, if the harness wants
the model to know of those.

### 6. Handle the ops

| Op | Do |
|---|---|
| `list_workflows{run_id?}` | Send `wfproto.List(eng, caller, op)`: the session's runs, most recently started first, the saved workflows of its project and of the user, and with `run_id` that run's agents and log (the UI asks when the user opens a run whose agents it has not seen). A run of another session is never shown. |
| `workflow_control{run_id, action}` | `out, err := wfproto.Control(eng, caller, op, late)`. It checks that the run belongs to the session and calls `Pause`, `Stop`, `Resume`, `Restart` (in the background: it waits for the agents to stop, and reports a failure through `late`), `Save` or `Forget`. On `err` send an `error` event. `out.Saved`: tell the user where it was written and advertise the slash commands again. `out.Relist`: send a fresh `workflow_list`. `out.Forgot`: call `batcher.Forget` with it. |

The status change itself arrives as engine events. Between a pause or
stop and the moment the agents have returned, the run is still
`running` with `halting` set to the status it is about to have; the UI
shows "pausing" or "stopping".

### 7. Saved workflows are slash commands

Advertise `wfproto.Commands(eng, projectDir)` in `SlashCommands`, again
when the session's directory changes. When a `SlashCommand` op names one
(`wfproto.IsCommand`), start it with `wfproto.StartCommand(eng, caller,
name, text)`: the text after the name becomes the script's `args`, as
JSON when it parses as JSON and as a string otherwise. A saved workflow
is a plain `<name>.js` file in the project folder or `UserDir`; a
project one wins over a user one of the same name, unless the project
file does not parse and the user one does. The model can also run one
with `{"name": ...}`.

## The contract with the UI

Events (session-scoped):

- `workflow_updated{run, transition?, agents?, reset?, logs?, warning?}`:
  `run` is the whole run state with counts and phases; `agents` are only
  the rows that changed; `transition` marks a status change, which is a
  transcript row.
- `workflow_list{runs, saved, run_id?, agents?, logs?}`.
- `session_configured{..., workflows}`.

The details and the field meanings are in `protocol/workflows.go`.

What the UI shows: `• Started workflow name` and `• Workflow name
completed` rows (also paused, resumed, restarted, stopped, failed); a
footer line `workflow name running · 12/41 agents · /workflows to view`;
and `/workflows`, the list of runs and saved workflows, where Enter
opens a run (phases with bars, agent rows, the log) and Enter on an
agent shows that agent's thread. `R` (restart) and `f` (forget) ask for
a second press, since both throw results away.

## The script

`eng.Guide()` is the full reference. In short:

```js
export const meta = { name: 'audit-routes', description: '…', phases: [{ title: 'Find' }] }

phase('Find')
const found = await agent('List …', { schema: {...} })   // → parsed JSON, or null if the agent failed
const audits = await pipeline(found.files,
  (file) => agent('Audit ' + file, { label: file, schema: FINDINGS }),
  (audit, file) => agent('Verify … ' + JSON.stringify(audit)))
return { audits }
```

- `agent(prompt, {schema, label, phase, timeoutMs, stallMs, ...})`,
  `parallel(list)`, `pipeline(items, ...stages)`, `phase(title)`,
  `log(message)`, `args`.
- `meta` must be the first statement and a pure literal.
- No `import`, `require`, timers, file or network access. `console.log`
  is `log`.
- What the script returns is the run's result and must be writable as
  JSON: a cycle, a function or a BigInt in it fails the run with a
  message that says so.
- Limits (all in `Config`): 16 agents at once per run, 1,000 `agent()`
  calls per execution, 4,096 items per `parallel`/`pipeline` call. Over
  the fan-out limit the call throws (the script can catch it); over the
  agent limit the run fails. Queued agents start in the order the script
  called them.
- One warning event when a run passes 25 agents (`Config.LargeRun`).

The runtime is [goja](https://github.com/dop251/goja), a JavaScript
interpreter in pure Go: no Node, no cgo, no subprocess.

**This is not a security sandbox.** A script cannot reach files, the
network or the shell because those are not there to call, and that is
all. A script that loops forever or allocates without end uses CPU and
memory until the run is stopped (stop and pause interrupt the VM, so
they work on a busy loop). A regular expression that backtracks without
end is cut off after two seconds (the package sets
`regexp2.DefaultMatchTimeout` when the program has not). One call into
a built-in that takes long by itself (sorting or joining a huge array)
cannot be interrupted until it returns. The scripts come from the
harness's own model; do not run scripts from elsewhere on that
assumption alone.

## Pause, resume, restart

Every `agent()` call is written to the run's journal when it starts and
when it ends. Resume runs the script again from the top; a call the
journal has a result for answers from it without running an agent. That
is why scripts must be deterministic: `Date.now()`, `new Date()` with no
arguments and `Math.random()` throw.

- **Identity of a call:** a hash of its prompt, schema and passed-through
  options, plus how many times that same content was called before
  (`#1`, `#2`, …). Label, phase and timeouts are not part of it.
- **What is reused.** Saved results answer at once, so the resumed
  script runs in one stretch through everything the journal can answer,
  until it has to wait for an agent that must really run. The calls of
  that first stretch are reused. Every call after it runs live, and the
  saved results the stretch did not reach are dropped: they belong to a
  path the script no longer takes (the script was edited, or a call that
  failed last time now gives another answer). In the common shapes this
  means: a `parallel` or `pipeline` that was half done keeps its finished
  items and runs the rest; an edit to a later part of the script keeps
  everything before it.
- **A failed call is not reused.** It runs again on resume.
- **Pause** cancels the running agents and keeps the journal. Agents
  that were running start over on resume, also one that returned after
  the pause was asked for.
- **Stop** is the same with a different status. A stopped run can be
  resumed.
- **Restart** rotates the journal away (`journal.1.jsonl`) and runs from
  nothing.
- **Fixing a failed run:** `resumeFromRunId` with a corrected `script`
  replaces the run's script and resumes. Without a script, the file on
  disk is read again, so an edit a user made to it counts.
- **Across process restarts:** state is on disk. `Open` finds the run,
  marks it paused, and `Resume` continues it. A journal whose last line
  was cut off by a crash is read up to that line.

On disk, per run: `<Dir>/<run-id>/script.js`, `run.json`,
`journal.jsonl`, `lock`. `RunState.ScriptPath` points at the script, so
a user can read or edit it before resuming.

## What it does not do

- **No input from the user in the middle of a run.** Claude Code's
  workflows have none either. A script that needs a decision returns,
  and the next workflow takes the decision as `args`.
- **No prompt-cache sharing between agents.** That is a property of how
  the harness builds each subagent's request: give the agents of a run
  the same system prompt and tool list, byte for byte, and vary only the
  final user message.
- **No account-level usage control.** The engine paces agents (16 at
  once) and waits out a `RateLimitError`; a budget in tokens or money is
  the harness's to enforce, by returning errors from `Spawn` or by
  calling `Pause`.
- **Runs belong to the session that started them.** Another session
  does not see them and cannot control or resume them. A run whose
  session is not attached goes on; the mock loads the session to record
  the run's status changes and to give the model the outcome, and sends
  progress only to an attached one.
- **No live view across processes.** Two programs on one `Dir` do not
  run the same run twice, but only the one that executes a run gets its
  events.
- **No real model has driven it yet.** Everything here is tested with
  scripted agents (the mock's and the tests'). The first run against the
  real harness is the test of the tool description and the guide: watch
  whether the model writes `meta` first, awaits its agents, and returns
  a small value.
- **No nested workflows.** A workflow agent that itself calls the
  `workflow` tool starts an independent run; nothing stops it, and
  nothing links the two. Leave the tool out of the subagents' tool list
  unless that is wanted.

## Dependencies added

- `github.com/dop251/goja` (the interpreter), with
  `github.com/go-sourcemap/sourcemap`, `github.com/google/pprof` and
  `golang.org/x/text` as its own requirements.
- `github.com/google/jsonschema-go` was already in the module (through
  the MCP SDK) and is now a direct requirement, for output validation.
- `github.com/dlclark/regexp2/v2` (goja's regular expressions, raised
  to v2.11.0) is a direct requirement, for the match timeout.
- `golang.org/x/sync` was raised to v0.24.0. `vendor/` is in step
  (`go mod vendor`).
