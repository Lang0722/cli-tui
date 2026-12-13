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

## Where things are

| Path | What it is |
|---|---|
| `backend/workflow/workflow.go` | Package overview and the public types: `Spawner`, `AgentRequest`, `AgentResult`, `Config`, `RunState`, `AgentState`, `Event`. |
| `backend/workflow/engine.go` | `Open`, `Start`, `Resume`, `Restart`, `Pause`, `Stop`, `Wait`, `Run`, `Runs`, `Agents`, `Script`, `Forget`, `Close`. |
| `backend/workflow/exec.go` | One execution of a script: the loop that owns the JavaScript VM, `agent()`, retries, the slot queue. |
| `backend/workflow/script.go` | Parsing, the `meta` check, and the JavaScript prelude (`parallel`, `pipeline`, the determinism guards). |
| `backend/workflow/journal.go` | The per-run journal and call identity. |
| `backend/workflow/saved.go` | Saved workflows (project and user folders). |
| `backend/workflow/tool.go` | The `workflow` tool definition, `CallTool`, `ResultText`, and `Guide()`, the authoring reference for the model. |
| `backend/workflow/batch.go` | `Batcher`: turns engine events into a few updates a second per run. |
| `backend/mock/workflows.go` | The worked example of wiring it into a backend (~500 lines). |
| `protocol/workflows.go` | The UI contract, as a doc comment. |
| `tui/workflows.go` | What the UI does with it. |
| Tests | `backend/workflow/workflow_test.go`, `backend/mock/workflows_test.go`, `protocol/workflows_test.go`, `tui/workflows_test.go`. |

## Wiring steps

### 1. Open one engine

```go
batcher := workflow.NewBatcher(150*time.Millisecond, onBatch)
eng, err := workflow.Open(workflow.Config{
    Spawner:    mySpawner,
    Dir:        filepath.Join(stateDir, "workflows", "runs"),
    UserDir:    filepath.Join(stateDir, "workflows", "saved"),
    ProjectDir: filepath.Join(cwd, ".agenttui", "workflows"),
    OnEvent:    batcher.Event,
})
```

One engine serves every session; a run records which session started it
in `RunState.Owner`. `Open` loads the runs found in `Dir`. A run that
was running when the process died is loaded as paused, and resumes from
its journal like any paused run. Call `eng.Close()` on shutdown: it
pauses what is running and waits for the agents to return.

When the working directory changes, call `eng.SetProjectDir`.

### 2. Implement `Spawner`

`Spawn` runs one subagent to the end and returns its final message.

- **Context.** `ctx` is cancelled on pause, stop, a stall restart and a
  timeout. `Spawn` must return soon after: the engine waits for every
  agent before a run can be resumed.
- **`req.Prompt`** is all the agent gets. It has no view of the
  conversation or of other agents.
- **`req.Schema`** (may be nil) is a JSON Schema for the answer. Make the
  agent answer in JSON, by whatever means the harness has: a forced
  final tool call whose input schema is `req.Schema` is the most
  reliable. Return the JSON in `AgentResult.Output`; when it is empty
  the engine looks for JSON in `Text`. The engine validates the answer
  and, when it does not fit, calls `Spawn` again with `req.Attempt`
  raised and `req.Feedback` saying what was wrong (up to
  `Config.SchemaAttempts`, 5). Put `Feedback` in the retry's prompt.
  A harness whose agents can only answer in text can pass
  `req.Instructions()` as the prompt: it is `Prompt` plus the schema, how
  to answer, and the feedback.
- **`req.Options`** are the `agent()` options the engine does not read
  itself (`model`, and whatever else the harness wants to support).
- **`req.Started(threadID)`** tells the engine which thread runs the
  agent, so the UI can open its transcript from the progress row.
- **`req.Heartbeat()`** on every sign of life (a model delta, a tool
  call). It only matters when a stall timeout is set.
- **Usage limits.** Return a `*workflow.RateLimitError{RetryAfter: d}`;
  the engine shows the agent as waiting and spawns it again after `d`,
  without counting a failure.
- **Any other error** makes that `agent()` call resolve to `null` in the
  script. It does not fail the run.
- **Tokens** in the result feed the run's total.

In the UI protocol each agent is an ordinary subagent thread: announce
it with `ThreadStarted` (with a `Path`, so it is parent-owned and takes
no direct input), tag its events with the thread id, and close it when
it is done. The mock's `workflowSpawner.Spawn` does exactly this.

Subagent permission prompts go through the harness's own approval flow.
The engine has no part in it.

### 3. Offer the tool and the guide to the model

- `eng.Tool()` is the tool definition (name `workflow`, description,
  input schema: `script`, `name`, `args`, `resumeFromRunId`).
- `eng.Guide()` is the authoring reference with this engine's limits
  filled in. Put it in the system prompt, or load it when the user asks
  for a workflow (it is about 650 words plus an example;
  `TestGuideExample` runs that example).
- On a call: `text, run, err := eng.CallTool(sessionID, input)`. Return
  `text` as the tool result. On an error (a script that does not parse,
  an unknown name), return the error text as a failed tool result: the
  messages are written for the model to correct the script.

The tool returns at once. The run goes on in the background and the
turn ends normally.

The tool description tells the model to call it only when the user
asked for a workflow in their own words. That is the opt-in Claude Code
uses; a permission prompt on the tool call is a harness decision.

### 4. Forward progress to the UI

`Batcher` calls its sink with a `Batch` per run: at once for a status
change or a warning, after at most the interval otherwise. Convert it
to `protocol.WorkflowUpdated` (see `onWorkflowBatch` in the mock):

- `batch.Transition` (started, paused, resumed, stopped, completed,
  failed): send it **and record it in the session's history**. The UI
  prints a transcript row for it and replays the row on resume.
- Otherwise it is progress: send it to whoever is attached, do not
  record it.
- `batch.Reset` goes into `WorkflowUpdated.Reset`: a resume or restart
  runs the script again from the top, so the agent list starts over.

Put the session's runs in `SessionConfigured.Workflows` on every attach
(`eng.Runs()` filtered by owner).

### 5. Give the model the result

When a batch with `Transition` shows a run completed or failed, start a
turn in the owning session whose input is `workflow.ResultText(run)`
(wait for a running turn to end first). This is the one place the run's
output enters the main conversation: the agents' work never does, which
is what keeps the context small. `ResultText` also words paused and
stopped runs, if the harness wants the model to know of those.

### 6. Handle the ops

| Op | Do |
|---|---|
| `list_workflows{session_id}` | Reply `workflow_list{runs, saved}`: the session's runs, most recently started first, and `eng.Saved()`. |
| `list_workflows{run_id}` | The same, plus `run_id`, `agents` (`eng.Agents(id)`) and `logs` of that run. The UI asks when the user opens a run whose agents it has not seen. |
| `workflow_control{run_id, action}` | `pause` → `Pause`, `stop` → `Stop`, `resume` → `Resume`, `restart` → `Restart` (it waits for the agents to stop: call it off the op loop), `save` → `Save(id, scope)` then re-advertise the slash commands and reply with a fresh `workflow_list`, `forget` → `Forget(id)` then a fresh `workflow_list`. Check that the run belongs to the session. On an error send `error`. |

### 7. Saved workflows are slash commands

Advertise each of `eng.Saved()` in `SlashCommands`. When its
`SlashCommand` op arrives, start it with
`eng.Start(StartRequest{Name: name, Args: args, Owner: sessionID})`;
`Args` is the text after the name (the mock passes it as JSON when it
parses as JSON, as a string otherwise). A saved workflow is a plain
`<name>.js` file in `ProjectDir` or `UserDir`; a project one wins over a
user one of the same name. The model can also run one with
`{"name": ...}`.

## The contract with the UI

Events (session-scoped):

- `workflow_updated{run, agents?, reset?, logs?, warning?}`: `run` is
  the whole run state with counts and phases; `agents` are only the
  rows that changed.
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
they work on a busy loop). The scripts come from the harness's own
model; do not run scripts from elsewhere on that assumption alone.

## Pause, resume, restart

Every finished `agent()` call is appended to the run's journal. Resume
runs the script again from the top; a call the journal knows answers
from it without running an agent. That is why scripts must be
deterministic: `Date.now()`, `new Date()` with no arguments and
`Math.random()` throw.

- **Identity of a call:** a hash of its prompt, schema and passed-through
  options, plus how many times that same content was called before
  (`#1`, `#2`, …). Label, phase and timeouts are not part of it.
- **Reuse stops** at the first call the journal has never seen or that
  failed: everything after it runs live, even if a later call would
  match. A call that was merely interrupted by the pause does not stop
  it.
- **Pause** cancels the running agents and keeps the journal. Agents
  that were running start over on resume; an agent that finishes while
  the pause is in progress still counts.
- **Stop** is the same with a different status. A stopped run can be
  resumed.
- **Restart** rotates the journal away (`journal.1.jsonl`) and runs from
  nothing.
- **Fixing a failed run:** `resumeFromRunId` with a corrected `script`
  replaces the run's script and resumes; the calls before the changed
  part are reused.
- **Across process restarts:** state is on disk. `Open` finds the run,
  marks it paused, and `Resume` continues it.

On disk, per run: `<Dir>/<run-id>/script.js`, `run.json`,
`journal.jsonl`. `RunState.ScriptPath` points at the script, so a user
can read or edit it before resuming.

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
  does not see them. A run whose session is not loaded keeps its state
  in the engine but the mock sends its events nowhere.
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
- `go get` also raised `github.com/dlclark/regexp2/v2` to v2.11.0 and
  `golang.org/x/sync` to v0.24.0. `vendor/` is in step
  (`go mod vendor`).
