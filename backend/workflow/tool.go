package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The harness offers workflows to its main agent as one tool. ToolSpec is
// its definition, CallTool runs a call, and Guide is the text that teaches
// the model to write scripts: put it in the system prompt, or load it as a
// skill when the user asks for a workflow.

// ToolName is the name of the workflow tool.
const ToolName = "workflow"

// ToolSpec is a tool definition in the shape model APIs take.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Tool returns the definition of the workflow tool.
func (e *Engine) Tool() ToolSpec {
	return ToolSpec{Name: ToolName, Description: toolDescription, InputSchema: json.RawMessage(toolInputSchema)}
}

const toolDescription = `Run a workflow: a JavaScript script that orchestrates many subagents deterministically. The run starts in the background and this call returns at once with its run ID; its result arrives later as a message.

Call this only when the user asked for a workflow or for multi-agent orchestration in their own words, or ran a saved workflow. A workflow can start hundreds of agents; a task that would merely benefit from one is not a request. When unsure, say what a workflow would do and ask.

Pass "script" to run a new script, "name" to run a saved workflow, and "resumeFromRunId" to continue a paused, stopped or failed run of this conversation: the script runs again from the top, and agents that finished before the point where the run broke off are not run again. With "resumeFromRunId" a "script" replaces the run's script, for fixing a script and carrying on.`

const toolInputSchema = `{
  "type": "object",
  "properties": {
    "script": {"type": "string", "description": "The workflow script. It must begin with: export const meta = { name, description, phases? }"},
    "name": {"type": "string", "description": "Name of a saved workflow to run instead of a script."},
    "args": {"description": "Any JSON value. The script reads it as the global args."},
    "resumeFromRunId": {"type": "string", "description": "ID of an earlier run to continue from its finished agents."}
  },
  "additionalProperties": false
}`

// ToolInput is the input of the workflow tool.
type ToolInput struct {
	Script          string          `json:"script,omitempty"`
	Name            string          `json:"name,omitempty"`
	Args            json.RawMessage `json:"args,omitempty"`
	ResumeFromRunID string          `json:"resumeFromRunId,omitempty"`
}

// CallTool starts the run a tool call asks for and returns the text to
// give the model as the tool result. An error is a mistake in the call
// (a script that does not parse, an unknown name): return its text to the
// model as a failed tool result so it can correct the script.
//
// The run goes on in the background. When it ends (an EventRun whose
// status is no longer running), give the model the outcome with
// ResultText.
//
// by says who calls: by.Owner is recorded as the run's RunState.Owner
// (pass the session, or whatever the harness routes events and results
// by), and a run of another owner cannot be resumed.
func (e *Engine) CallTool(by Caller, input json.RawMessage) (string, RunState, error) {
	owner := by.Owner
	var in ToolInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "", RunState{}, fmt.Errorf("workflow: bad tool input: %w", err)
	}
	if in.Script == "" && in.Name == "" && in.ResumeFromRunID == "" {
		return "", RunState{}, errors.New("workflow: give a script, the name of a saved workflow, or resumeFromRunId")
	}
	if in.Script != "" && in.Name != "" {
		return "", RunState{}, errors.New("workflow: give either a script or the name of a saved workflow, not both")
	}
	if id := in.ResumeFromRunID; id != "" {
		// A model may continue the runs of its own conversation only: a
		// run ID seen elsewhere must not move that run here.
		st, ok := e.Run(id)
		if !ok || st.Owner != owner {
			return "", RunState{}, fmt.Errorf("%w: %s", ErrNoRun, id)
		}
	}
	st, err := e.Start(StartRequest{Script: in.Script, Name: in.Name, ProjectDir: by.ProjectDir, Args: in.Args, ResumeFrom: in.ResumeFromRunID, Owner: owner})
	if err != nil {
		return "", RunState{}, err
	}
	verb := "started"
	if st.Execution > 1 {
		verb = "resumed"
	}
	return fmt.Sprintf("Workflow %s %s in the background (run %s). Its result will arrive as a message when it ends; do not wait for it or poll. Tell the user it is running and carry on.", st.Name, verb, st.ID), st, nil
}

// ResultText words a run's outcome for the model, once the run is no
// longer running.
func ResultText(st RunState) string {
	var b strings.Builder
	switch st.Status {
	case StatusCompleted:
		fmt.Fprintf(&b, "Workflow %s (run %s) completed: %d agents", st.Name, st.ID, st.Agents)
		if st.Failed > 0 {
			fmt.Fprintf(&b, ", %d failed", st.Failed)
		}
		b.WriteString(".\n")
		if len(st.Result) > 0 {
			b.WriteString("Result:\n")
			b.Write(st.Result)
		} else {
			b.WriteString("The script returned no value.")
		}
	case StatusFailed:
		fmt.Fprintf(&b, "Workflow %s (run %s) failed: %s\n", st.Name, st.ID, st.Error)
		fmt.Fprintf(&b, "%d of %d agents had finished. If the script is at fault, correct it and call the workflow tool with resumeFromRunId %q and the corrected script: finished agents whose prompts did not change are not run again.", st.Done, st.Agents, st.ID)
	case StatusPaused:
		fmt.Fprintf(&b, "Workflow %s (run %s) was paused by the user with %d of %d agents finished. Do not resume it unless the user asks.", st.Name, st.ID, st.Done, st.Agents)
	case StatusStopped:
		fmt.Fprintf(&b, "Workflow %s (run %s) was stopped by the user with %d of %d agents finished. Do not resume it unless the user asks.", st.Name, st.ID, st.Done, st.Agents)
	default:
		fmt.Fprintf(&b, "Workflow %s (run %s) is %s.", st.Name, st.ID, st.Status)
	}
	return b.String()
}

// Guide returns the authoring reference for the model, with this engine's
// limits filled in.
func (e *Engine) Guide() string {
	r := strings.NewReplacer(
		"{{concurrent}}", fmt.Sprint(e.cfg.MaxConcurrent),
		"{{agents}}", fmt.Sprint(e.cfg.MaxAgents),
		"{{fanout}}", fmt.Sprint(e.cfg.MaxFanout),
		"{{attempts}}", fmt.Sprint(e.cfg.SchemaAttempts),
	)
	return r.Replace(guide)
}

const guide = `# Writing a workflow script

A workflow is a JavaScript script that you write and the workflow tool runs. The script does no work itself: it starts subagents with agent() and decides, from their results, what to start next. Use it to fan a task out over many items, to run independent checks side by side, or to chain stages where each item moves on as soon as its previous stage is done.

Each subagent starts with nothing but the prompt you give it. It cannot see this conversation, the script, or other agents' results. Write every prompt so it stands on its own: say what to do, on which files or inputs, what is already known, and what to hand back.

## Shape

The first statement exports the metadata, as a plain literal with no variables or calls:

    export const meta = {
      name: 'audit-routes',              // letters, digits, - and _
      description: 'Audit every route file for missing auth checks',
      phases: [{ title: 'Find' }, { title: 'Audit' }, { title: 'Report' }],   // optional
    }

The rest is the body of an async function: use await at the top level, and return the value that should come back to you as the result. There are no modules (no import, no require), no file or network access and no timers. console.log is the same as log().

## API

- agent(prompt, options?) starts one subagent and returns a promise. It resolves to the agent's final text, or, with options.schema, to the parsed value matching that JSON Schema. It resolves to null when the agent failed, so check for null before using a result.
  - schema: a JSON Schema. Use one whenever the script reads the result as data (a list to fan out over, a verdict to branch on). The output is validated and the agent is asked again until it fits, {{attempts}} attempts in all; after that the call fails (null).
  - label: a short name for the progress view. Give one in a fan-out, for example the file name.
  - phase: the phase this agent belongs to, when it differs from the current one.
  - timeoutMs: give up on an agent that takes longer (it fails: null). stallMs: restart an agent that has gone silent for that long.
  - Other options (for example model) are passed through to the harness.
- parallel(list) runs a list of thunks (functions returning a promise) or promises together and resolves to their results in order. An item that throws becomes null.
- pipeline(items, stage1, stage2, ...) sends every item through the stages independently, items side by side. stage1 gets (item, index); each later stage gets (previous result, item, index). An item whose stage throws becomes null. Prefer this to a parallel() per stage: an item does not wait for the slowest item of the previous stage.
- phase(title) sets the phase for the agents started after it. Titles listed in meta.phases must match exactly.
- log(message) shows a line in the progress view.
- args is the value passed as the tool's "args" (undefined when none was given).

## Rules

- The script must be deterministic: a resumed run executes it again from the top and reuses the results of calls it recognises by their prompt and options, up to the first call that has to run; everything after that runs again. Date.now(), new Date() without arguments and Math.random() throw. Take timestamps or seeds from args.
- Await every agent you start. When the script returns, agents still running are cancelled and their work is lost.
- At most {{concurrent}} agents run at once; the rest queue, so start everything you need and let the engine pace it. A run may make at most {{agents}} agent() calls, and one parallel() or pipeline() call takes at most {{fanout}} items. Do not launch far more agents than the task needs: every agent costs tokens.
- Keep work that needs judgement in agents and keep the script to plumbing: collecting, filtering, grouping, deciding what runs next.
- Return a compact value that JSON can hold (objects, arrays, strings, numbers). Have a final agent write the summary when the raw results are large.
- A failed agent is null, not an exception. Filter with results.filter(Boolean) or handle null where it matters.

## Example

    export const meta = {
      name: 'audit-routes',
      description: 'Audit every route file for missing auth checks',
      phases: [{ title: 'Find' }, { title: 'Audit' }, { title: 'Report' }],
    }

    phase('Find')
    const found = await agent(
      'List every file under src/routes that defines an HTTP handler. Return their paths relative to the repository root.',
      { schema: { type: 'object', properties: { files: { type: 'array', items: { type: 'string' } } }, required: ['files'] } },
    )
    if (!found || found.files.length === 0) return { findings: [], note: 'no route files found' }

    phase('Audit')
    const FINDINGS = {
      type: 'object',
      properties: { findings: { type: 'array', items: { type: 'object', properties: { line: { type: 'number' }, problem: { type: 'string' } }, required: ['problem'] } } },
      required: ['findings'],
    }
    const audits = await pipeline(
      found.files,
      (file) => agent('Read ' + file + ' and list every handler that does not check authentication before touching data. Report nothing else.', { label: file, schema: FINDINGS }),
      (audit, file) => audit && audit.findings.length
        ? agent('Verify each of these findings in ' + file + ' by reading the code, and return only the real ones: ' + JSON.stringify(audit.findings), { label: 'verify ' + file, schema: FINDINGS })
        : audit,
    )

    phase('Report')
    const real = audits.map((a, i) => ({ file: found.files[i], findings: a ? a.findings : null })).filter((a) => a.findings === null || a.findings.length)
    const report = await agent('Write a short report of these authentication findings, grouped by file, most serious first. Files whose findings are null could not be audited: list them separately. ' + JSON.stringify(real))
    return { report, files: found.files.length, flagged: real.length }
`
