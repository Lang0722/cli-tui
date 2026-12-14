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
	"agenttui/backend/workflow/wfproto"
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
	// A workflow may not take the name of a command: the mock's own here.
	// A real harness adds the UI's local commands (tui.DefaultCommands).
	reserved := []string{"new", "compact", "model", "approvals", "mcp", "reload-mcp", "workflows"}
	for _, c := range mockCommands {
		reserved = append(reserved, c.Name)
	}
	eng, err := workflow.Open(workflow.Config{
		Spawner:       workflowSpawner{b},
		Dir:           filepath.Join(dir, "workflows", "runs"),
		UserDir:       filepath.Join(dir, "workflows", "saved"),
		Reserved:      reserved,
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

// callerLocked is session l as the engine knows it: the owner of its
// runs, with the project workflows of the directory it works in.
func (b *Backend) callerLocked(l *live) workflow.Caller {
	cwd := b.cwd
	if l.f.Meta.Cwd != "" {
		cwd = l.f.Meta.Cwd
	}
	return workflow.Caller{Owner: l.id(), ProjectDir: workflowProjectDir(cwd)}
}

func (b *Backend) caller(l *live) workflow.Caller {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.callerLocked(l)
}

// commands are the slash commands the mock advertises: its own and one
// per saved workflow of the attached session's project.
func (b *Backend) commands() []protocol.CommandInfo {
	b.mu.Lock()
	dir := ""
	if b.attached != nil {
		dir = b.callerLocked(b.attached).ProjectDir
	}
	b.mu.Unlock()
	return append(append([]protocol.CommandInfo(nil), mockCommands...), wfproto.Commands(b.wf, dir)...)
}

// workflowSpawner runs a workflow's agents as subagent threads.
type workflowSpawner struct{ b *Backend }

func (s workflowSpawner) Spawn(ctx context.Context, req workflow.AgentRequest) (workflow.AgentResult, error) {
	b := s.b
	run, _ := b.wf.Run(req.RunID)
	// The agents are threads of the session that owns the run. It is
	// kept loaded while it has runs (attach); should it be gone all the
	// same, the run cannot go on: failing agent after agent would let the
	// script finish with nulls.
	l, err := b.target(run.Owner, true)
	if err != nil || run.Owner == "" {
		b.wf.Pause(req.RunID)
		return workflow.AgentResult{}, fmt.Errorf("the run's session %q cannot be loaded", run.Owner)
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
	result, _, err := b.wf.CallTool(b.caller(t.l), input)
	if err != nil {
		t.emit(protocol.ToolCallEnd{CallID: call, Result: err.Error(), IsError: true})
		return t.say("The workflow could not start: " + err.Error())
	}
	t.emit(protocol.ToolCallEnd{CallID: call, Result: result})
	t.addTokens(1500)
	return t.say("The workflow is running in the background, so you can keep working. `/workflows` shows its progress and lets you pause, resume or stop it; I'll report the result when it ends.")
}

// runSaved starts a saved workflow from its slash command. args is the
// text after the name.
func (b *Backend) runSaved(l *live, name, args string) {
	if _, err := wfproto.StartCommand(b.wf, b.caller(l), name, args); err != nil {
		b.tell(l, protocol.Error{Message: "/" + name + ": " + err.Error()})
	}
}

// onWorkflowBatch forwards a batch of engine events to the session that
// owns the run.
func (b *Backend) onWorkflowBatch(batch workflow.Batch) {
	upd := wfproto.Updated(batch)
	if !batch.Transition {
		b.mu.Lock()
		l := b.sessions[batch.Run.Owner]
		b.mu.Unlock()
		if l != nil {
			b.tell(l, upd) // progress: only for whoever is watching now
		}
		return
	}
	// A status change is part of the conversation: it is recorded in the
	// session's history (send keeps wfproto.Recorded of it) and replayed
	// with it, so the session is loaded if it is not.
	l, err := b.target(batch.Run.Owner, true)
	if err != nil || batch.Run.Owner == "" {
		return
	}
	b.send(l, "", upd)
	if batch.Run.Unreported() {
		b.reportWorkflows(l)
	}
}

// reportWorkflows gives the model the outcome of each run of l that it
// has not been given yet, one turn each, when the session has no turn
// running. It is called when a run ends and when a session is attached:
// an outcome that could not be delivered before the program closed is
// delivered after the next start, since the engine keeps the "reported"
// mark with the run.
func (b *Backend) reportWorkflows(l *live) {
	for _, st := range wfproto.Unreported(b.wf, l.id()) {
		b.mu.Lock()
		if l.reporting == nil {
			l.reporting = map[string]bool{}
		}
		busy := l.reporting[st.ID]
		l.reporting[st.ID] = true
		b.mu.Unlock()
		if !busy {
			go b.reportWorkflow(l, st)
		}
	}
}

// reportWorkflow is the turn in which the "model" receives a run's
// result and tells the user. It waits for the session's running turn.
func (b *Backend) reportWorkflow(l *live, st workflow.RunState) {
	defer func() {
		b.mu.Lock()
		delete(l.reporting, st.ID)
		b.mu.Unlock()
	}()
	for {
		if b.closing.Load() {
			return // not delivered: the next start does it
		}
		b.mu.Lock()
		active := l.active
		if l.cancel == nil {
			ctx, cancel := context.WithCancel(context.Background())
			l.cancel = cancel
			b.turn.Add(1)
			t := &turn{b: b, l: l, ctx: ctx, done: make(chan struct{})}
			l.active = t
			b.mu.Unlock()
			defer close(t.done)
			t.emit(protocol.TaskStarted{ContextWindow: contextWindow, StartedAt: time.Now()})
			t.addTokens(st.Tokens / 20) // the result, not the agents' work, enters the context
			said := t.say(workflowSummary(st))
			// Delivered, or dismissed by the user (an interrupt): either
			// way it is not brought up again. A turn cut off by shutdown
			// did not deliver it.
			if said || !b.closing.Load() {
				b.wf.MarkReported(st.ID)
			}
			t.finish(said)
			return
		}
		b.mu.Unlock()
		if active == nil {
			time.Sleep(20 * time.Millisecond)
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

// listWorkflows answers the UI's request for the session's runs and the
// saved workflows. The list is taken and sent under the lock that orders
// the session's events: it never says less than an update sent before it.
func (b *Backend) listWorkflows(op protocol.ListWorkflows) {
	l, err := b.target(op.SessionID, false)
	if err != nil {
		return
	}
	by := b.caller(l)
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	b.mu.Lock()
	attached := b.attached == l
	b.mu.Unlock()
	if attached {
		b.events <- protocol.Event{ID: fmt.Sprint(b.turn.Load()), Session: l.id(), Msg: wfproto.List(b.wf, by, op)}
	}
}

func (b *Backend) workflowControl(op protocol.WorkflowControl) {
	l, err := b.target(op.SessionID, false)
	if err != nil {
		return
	}
	fail := func(err error) { b.tell(l, protocol.Error{Message: err.Error()}) }
	out, err := wfproto.Control(b.wf, b.caller(l), op, fail)
	if err != nil {
		fail(err)
		return
	}
	if out.Saved != nil {
		b.tell(l, protocol.BackgroundEvent{Message: fmt.Sprintf("Saved the workflow as /%s (%s)", out.Saved.Name, out.Saved.Path)})
		b.notice(protocol.SlashCommands{Commands: b.commands()})
	}
	if out.Forgot != "" {
		b.wfBatch.Forget(out.Forgot)
	}
	if out.Relist {
		b.listWorkflows(protocol.ListWorkflows{SessionID: l.id()})
	}
}
