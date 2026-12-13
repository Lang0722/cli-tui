package mock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agenttui/backend/workflow"
	"agenttui/protocol"
)

// Dynamic workflows (protocol/workflows.go), with the real engine of
// package backend/workflow: the scripts below are parsed and run by it.
// Only the agents are pretend. This file is everything a harness has to
// write around the engine:
//
//   - a Spawner: each agent() call becomes a parent-owned subagent thread
//     of the session that owns the run, and its last message is the
//     result;
//   - the engine's events, batched, forwarded as WorkflowUpdated;
//   - the workflow tool call in a turn, and a turn that reports the
//     result when a run ends;
//   - ListWorkflows, WorkflowControl, and saved workflows as slash
//     commands.
//
// Say "workflow" for a run that audits the repository's packages, or
// "large workflow" for a fan-out big enough to get the large-run warning.
// Then /workflows: pause, resume, stop, restart, save.

// wfDelay is how long one step of a pretend agent takes. Tests shorten
// it.
var wfDelay = 400 * time.Millisecond

func (b *Backend) initWorkflows(dir string) error {
	b.wfBatch = workflow.NewBatcher(150*time.Millisecond, b.onWorkflowBatch)
	eng, err := workflow.Open(workflow.Config{
		Spawner:       workflowSpawner{b},
		Dir:           filepath.Join(dir, "workflows", "runs"),
		ProjectDir:    workflowProjectDir(b.cwd),
		UserDir:       filepath.Join(dir, "workflows", "saved"),
		MaxConcurrent: 4, // few enough that a fan-out visibly queues
		OnEvent:       b.wfBatch.Event,
	})
	if err != nil {
		return fmt.Errorf("workflows: %w", err)
	}
	b.wf = eng
	return nil
}

func workflowProjectDir(cwd string) string {
	return filepath.Join(cwd, ".agenttui", "workflows")
}

// commands are the slash commands the mock advertises: its own and one
// per saved workflow.
func (b *Backend) commands() []protocol.CommandInfo {
	out := append([]protocol.CommandInfo(nil), mockCommands...)
	for _, s := range b.wf.Saved() {
		if s.Error != "" {
			continue
		}
		out = append(out, protocol.CommandInfo{Name: s.Name, Description: "(workflow) " + s.Description, AvailableDuringTask: true})
	}
	return out
}

// workflowSpawner runs a workflow's agents as subagent threads.
type workflowSpawner struct{ b *Backend }

func (s workflowSpawner) Spawn(ctx context.Context, req workflow.AgentRequest) (workflow.AgentResult, error) {
	b := s.b
	run, _ := b.wf.Run(req.RunID)
	b.mu.Lock()
	l := b.sessions[run.Owner]
	b.mu.Unlock()
	if l == nil {
		return workflow.AgentResult{}, fmt.Errorf("session %s is not loaded", run.Owner)
	}
	var out workflow.AgentResult
	var failure error
	path := fmt.Sprintf("/root/%s/%d-%s", req.Workflow, req.Seq, slug(req.Label))
	a := b.spawnAgent(l, ctx, "", "", path, req.Prompt, func(a *subagent, ctx context.Context) (string, bool) {
		out, failure = pretendAgent(a, ctx, req)
		if failure != nil {
			return failure.Error(), ctx.Err() == nil && a.say(ctx, "I could not do this: "+failure.Error())
		}
		return out.Text, ctx.Err() == nil
	})
	req.Started(a.id)
	<-a.done // its task ends when ctx is cancelled
	b.closeAgent(a)
	if a.result.Status != protocol.AgentCompleted {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		return out, errors.New("the agent was interrupted")
	}
	return out, failure
}

// pretendAgent is what a workflow agent "does": a command or two, then an
// answer, shaped by the schema when there is one. "fail" in the prompt
// makes it fail.
func pretendAgent(a *subagent, ctx context.Context, req workflow.AgentRequest) (workflow.AgentResult, error) {
	h := fnv.New32a()
	h.Write([]byte(req.Prompt))
	seed := int(h.Sum32() % 1000)
	steps := 1 + seed%3
	for i := 0; i < steps; i++ {
		req.Heartbeat()
		cmd, cmdOut := "rg -n \"TODO|FIXME\" "+slug(req.Label), "(no matches)\n"
		if i > 0 {
			cmd, cmdOut = "go vet ./...", "ok\n"
		}
		id := fmt.Sprintf("%s-x%d", a.id, agentSeq.Add(1))
		a.emit(protocol.ExecCommandBegin{CallID: id, Command: []string{"bash", "-lc", cmd}})
		if !sleep(ctx, wfDelay) {
			a.emit(protocol.ExecCommandEnd{CallID: id, ExitCode: 130})
			return workflow.AgentResult{}, ctx.Err()
		}
		a.emit(protocol.ExecCommandEnd{CallID: id, ExitCode: 0, AggregatedOutput: cmdOut, DurationMs: wfDelay.Milliseconds()})
	}
	tokens := int64(900 + 7*len(req.Prompt))
	if strings.Contains(strings.ToLower(req.Prompt), "fail") {
		return workflow.AgentResult{Tokens: tokens}, errors.New("the model refused the request")
	}
	if len(req.Schema) > 0 {
		var schema map[string]any
		json.Unmarshal(req.Schema, &schema)
		raw, _ := json.Marshal(sample(schema, "", seed))
		text := "```json\n" + string(raw) + "\n```"
		a.emit(protocol.AgentMessage{Message: text})
		return workflow.AgentResult{Text: text, Output: raw, Tokens: tokens}, nil
	}
	text := "Done: " + firstLine(req.Prompt, 80)
	if strings.Contains(strings.ToLower(req.Prompt), "report") {
		text = "**Audit report**\n\n- `backend/mock`: one unchecked error in the session store.\n- `tui`: no findings.\n- The other packages are clean."
	}
	if !a.say(ctx, text) {
		return workflow.AgentResult{}, ctx.Err()
	}
	return workflow.AgentResult{Text: text, Tokens: tokens}, nil
}

// sample makes a value that fits a JSON Schema, well enough for the demo
// scripts.
func sample(schema map[string]any, name string, seed int) any {
	if enum, ok := schema["enum"].([]any); ok && len(enum) > 0 {
		return enum[seed%len(enum)]
	}
	typ, _ := schema["type"].(string)
	switch typ {
	case "object":
		out := map[string]any{}
		props, _ := schema["properties"].(map[string]any)
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if p, ok := props[k].(map[string]any); ok {
				out[k] = sample(p, k, seed)
			}
		}
		return out
	case "array":
		items, _ := schema["items"].(map[string]any)
		if name == "packages" || name == "files" {
			return []any{"backend/mock", "backend/stdio", "backend/workflow", "protocol", "tui", "config"}
		}
		n := seed % 3
		if name == "items" {
			n = 40
		}
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, sample(items, strings.TrimSuffix(name, "s"), seed+i))
		}
		return out
	case "number", "integer":
		return 1 + seed%120
	case "boolean":
		return seed%2 == 0
	case "string":
		if name == "problem" {
			return []string{"an error is dropped", "a lock is held across a send", "an unbounded read"}[seed%3]
		}
		return fmt.Sprintf("%s %d", strings.TrimSpace(name+" value"), seed)
	}
	return nil
}

func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
		if b.Len() >= 32 {
			break
		}
	}
	if out := strings.Trim(b.String(), "-"); out != "" {
		return out
	}
	return "agent"
}

func firstLine(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// The demo scripts, as the model would write them.
const auditScript = `export const meta = {
  name: 'audit-packages',
  description: 'Audit every package of the repository and report the findings',
  phases: [{ title: 'Find' }, { title: 'Audit' }, { title: 'Report' }],
}

phase('Find')
const found = await agent(
  'List the Go packages of this repository. Return their import paths relative to the module root.',
  { schema: { type: 'object', properties: { packages: { type: 'array', items: { type: 'string' } } }, required: ['packages'] } },
)
if (!found || found.packages.length === 0) return { report: 'No packages found.' }

phase('Audit')
const FINDINGS = {
  type: 'object',
  properties: { findings: { type: 'array', items: { type: 'object', properties: { line: { type: 'number' }, problem: { type: 'string' } }, required: ['problem'] } } },
  required: ['findings'],
}
const audits = await pipeline(
  found.packages,
  (pkg) => agent('Read the package ' + pkg + ' and list error handling problems: dropped errors, locks held across sends, unbounded reads. Report nothing else.', { label: pkg, schema: FINDINGS }),
  (audit, pkg) => audit && audit.findings.length
    ? agent('Verify each of these findings in ' + pkg + ' by reading the code, and return only the real ones: ' + JSON.stringify(audit.findings), { label: 'verify ' + pkg, schema: FINDINGS })
    : audit,
)

phase('Report')
const flagged = audits.map((a, i) => ({ package: found.packages[i], findings: a ? a.findings : null })).filter((a) => a.findings === null || a.findings.length)
log(flagged.length + ' of ' + found.packages.length + ' packages have findings')
const report = await agent('Write a short report of these findings, grouped by package, most serious first: ' + JSON.stringify(flagged))
return { report, packages: found.packages.length, flagged: flagged.length }
`

const largeScript = `export const meta = {
  name: 'survey-items',
  description: 'Survey a long list of items, one agent each',
  phases: [{ title: 'List' }, { title: 'Survey' }],
}

phase('List')
const list = await agent('List the items to survey.', { schema: { type: 'object', properties: { items: { type: 'array', items: { type: 'string' } } }, required: ['items'] } })

phase('Survey')
const notes = await pipeline(list.items, (item, i) => agent('Survey ' + item + ' and note anything unusual.', { label: 'item ' + (i + 1) }))
return { surveyed: notes.filter(Boolean).length, of: list.items.length }
`

// workflowDemo is a turn in which the "model" calls the workflow tool.
func (t *turn) workflowDemo(text string) bool {
	b := t.b
	script, plan := auditScript, "one agent lists the packages, each package is then audited and its findings verified side by side, and a last agent writes the report"
	if containsAny(strings.ToLower(text), "large", "big", "many") {
		script, plan = largeScript, "one agent lists the items, then each item gets an agent of its own"
	}
	if !t.say("I'll run this as a workflow: " + plan + ".") {
		return false
	}
	input, _ := json.Marshal(workflow.ToolInput{Script: script})
	call := fmt.Sprintf("wf-call-%d", agentSeq.Add(1))
	t.emit(protocol.ToolCallBegin{CallID: call, Tool: workflow.ToolName, Arguments: string(input)})
	result, _, err := b.wf.CallTool(t.l.id(), input)
	if err != nil {
		t.emit(protocol.ToolCallEnd{CallID: call, Result: err.Error(), IsError: true})
		return t.say("The workflow could not start: " + err.Error())
	}
	t.emit(protocol.ToolCallEnd{CallID: call, Result: result})
	t.addTokens(1500)
	return t.say("The workflow is running in the background, so you can keep working. `/workflows` shows its progress and lets you pause, resume or stop it; I'll report the result when it ends.")
}

// runSaved starts a saved workflow from its slash command. args is the
// text after the name: JSON if it parses as JSON, a string otherwise.
func (b *Backend) runSaved(l *live, name, args string) {
	var raw json.RawMessage
	if args = strings.TrimSpace(args); args != "" {
		if json.Valid([]byte(args)) {
			raw = json.RawMessage(args)
		} else {
			raw, _ = json.Marshal(args)
		}
	}
	if _, err := b.wf.Start(workflow.StartRequest{Name: name, Args: raw, Owner: l.id()}); err != nil {
		b.tell(l, protocol.Error{Message: "/" + name + ": " + err.Error()})
	}
}

// onWorkflowBatch forwards a batch of engine events to the session that
// owns the run.
func (b *Backend) onWorkflowBatch(batch workflow.Batch) {
	b.mu.Lock()
	l := b.sessions[batch.Run.Owner]
	b.mu.Unlock()
	if l == nil {
		return // its session is not loaded: the run's state stays in the engine
	}
	run := workflowRun(batch.Run)
	upd := protocol.WorkflowUpdated{Run: run, Reset: batch.Reset, Logs: batch.Logs, Warning: strings.Join(batch.Warnings, "\n")}
	for _, a := range batch.Agents {
		upd.Agents = append(upd.Agents, workflowAgent(a))
	}
	if batch.Transition {
		// A status change is part of the conversation: recorded, and
		// replayed with the history. What it knows of agents and logs
		// goes with it, since a Reset must not arrive apart from them.
		b.send(l, "", upd)
		if batch.Run.Status == workflow.StatusCompleted || batch.Run.Status == workflow.StatusFailed {
			go b.reportWorkflow(l, batch.Run)
		}
		return
	}
	b.tell(l, upd) // progress: only for whoever is watching now
}

// reportWorkflow is the turn in which the "model" receives a run's
// result and tells the user. It waits for the session's running turn.
func (b *Backend) reportWorkflow(l *live, st workflow.RunState) {
	for {
		b.mu.Lock()
		active := l.active
		if l.cancel == nil {
			ctx, cancel := context.WithCancel(context.Background())
			l.cancel = cancel
			b.turn.Add(1)
			t := &turn{b: b, l: l, ctx: ctx, done: make(chan struct{})}
			l.active = t
			b.mu.Unlock()
			go func() {
				defer close(t.done)
				t.emit(protocol.TaskStarted{ContextWindow: contextWindow, StartedAt: time.Now()})
				t.addTokens(st.Tokens / 20) // the result, not the agents' work, enters the context
				t.finish(t.say(workflowSummary(st)))
			}()
			return
		}
		b.mu.Unlock()
		if active == nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		<-active.done
	}
}

func workflowSummary(st workflow.RunState) string {
	if st.Status == workflow.StatusFailed {
		return fmt.Sprintf("The **%s** workflow failed after %d of %d agents: %s\n\nIts finished agents are kept: resume it from `/workflows` once the cause is fixed.", st.Name, st.Done, st.Agents, st.Error)
	}
	head := fmt.Sprintf("The **%s** workflow finished: %d agents", st.Name, st.Agents)
	if st.Replayed > 0 {
		head += fmt.Sprintf(" (%d reused from before the pause)", st.Replayed)
	}
	if st.Failed > 0 {
		head += fmt.Sprintf(", %d failed", st.Failed)
	}
	head += "."
	var result map[string]any
	if json.Unmarshal(st.Result, &result) == nil {
		if report, ok := result["report"].(string); ok {
			return head + "\n\n" + report
		}
	}
	if len(st.Result) > 0 {
		return head + "\n\n```json\n" + capText(string(st.Result), 2000) + "\n```"
	}
	return head
}

func workflowRun(st workflow.RunState) protocol.WorkflowRun {
	run := protocol.WorkflowRun{
		ID: st.ID, Name: st.Name, Description: st.Description, Status: string(st.Status), Error: st.Error,
		Result: capText(string(st.Result), 4000),
		Agents: st.Agents, Running: st.Running, Queued: st.Queued, Done: st.Done, Failed: st.Failed, Replayed: st.Replayed,
		Tokens: st.Tokens, Resumable: st.Resumable(), Execution: st.Execution, Restarted: st.Restarted, ScriptPath: st.ScriptPath,
		StartedAt: st.StartedAt, UpdatedAt: st.UpdatedAt, FinishedAt: st.FinishedAt,
	}
	for _, p := range st.Phases {
		run.Phases = append(run.Phases, protocol.WorkflowPhase{Title: p.Title, Detail: p.Detail, Agents: p.Agents, Running: p.Running, Done: p.Done, Failed: p.Failed})
	}
	return run
}

func workflowAgent(a workflow.AgentState) protocol.WorkflowAgent {
	return protocol.WorkflowAgent{Seq: a.Seq, Label: a.Label, Phase: a.Phase, Status: string(a.Status), Replayed: a.Replayed, ThreadID: a.ThreadID, Error: a.Error}
}

// workflowRuns are a session's runs, most recent first. It is safe to
// call with b.mu held: the engine has its own locks and never calls the
// mock while it holds them.
func (b *Backend) workflowRuns(session string) []protocol.WorkflowRun {
	var out []protocol.WorkflowRun
	for _, st := range b.wf.Runs() {
		if st.Owner == session {
			out = append(out, workflowRun(st))
		}
		if len(out) == 50 {
			break
		}
	}
	return out
}

func (b *Backend) listWorkflows(op protocol.ListWorkflows) {
	l, err := b.target(op.SessionID, false)
	if err != nil {
		return
	}
	list := protocol.WorkflowList{Runs: b.workflowRuns(l.id()), RunID: op.RunID}
	for _, s := range b.wf.Saved() {
		list.Saved = append(list.Saved, protocol.SavedWorkflow{Name: s.Name, Description: s.Description, Scope: string(s.Scope), Path: s.Path, Error: s.Error})
	}
	if op.RunID != "" {
		for _, a := range b.wf.Agents(op.RunID) {
			list.Agents = append(list.Agents, workflowAgent(a))
		}
		if st, ok := b.wf.Run(op.RunID); ok {
			list.Logs = st.Logs
		}
	}
	b.tell(l, list)
}

func (b *Backend) workflowControl(op protocol.WorkflowControl) {
	l, err := b.target(op.SessionID, false)
	if err != nil {
		return
	}
	fail := func(err error) {
		b.tell(l, protocol.Error{Message: "workflow " + op.Action + ": " + strings.TrimPrefix(err.Error(), "workflow: ")})
	}
	st, ok := b.wf.Run(op.RunID)
	if !ok || st.Owner != l.id() {
		fail(workflow.ErrNoRun)
		return
	}
	switch op.Action {
	case protocol.WorkflowPause:
		err = b.wf.Pause(op.RunID)
	case protocol.WorkflowStop:
		err = b.wf.Stop(op.RunID)
	case protocol.WorkflowResume:
		_, err = b.wf.Resume(op.RunID)
	case protocol.WorkflowRestart:
		// Restart waits for the run's agents to stop: not on the op loop.
		go func() {
			if _, err := b.wf.Restart(op.RunID); err != nil {
				fail(err)
			}
		}()
	case protocol.WorkflowSave:
		scope := workflow.ScopeUser
		if op.Scope == string(workflow.ScopeProject) {
			scope = workflow.ScopeProject
		}
		var s workflow.Saved
		if s, err = b.wf.Save(op.RunID, scope); err == nil {
			b.tell(l, protocol.BackgroundEvent{Message: fmt.Sprintf("Saved the workflow as /%s (%s)", s.Name, s.Path)})
			b.notice(protocol.SlashCommands{Commands: b.commands()})
			b.listWorkflows(protocol.ListWorkflows{SessionID: l.id()})
		}
	case protocol.WorkflowForget:
		if err = b.wf.Forget(op.RunID); err == nil {
			b.wfBatch.Forget(op.RunID)
			b.listWorkflows(protocol.ListWorkflows{SessionID: l.id()})
		}
	default:
		err = fmt.Errorf("unknown action %q", op.Action)
	}
	if err != nil {
		fail(err)
	}
}
