package tui

import (
	"strings"
	"testing"
	"time"

	"agenttui/protocol"
)

func wfRunning(done, agents int) protocol.WorkflowRun {
	return protocol.WorkflowRun{ID: "wf-1", Name: "audit-packages", Description: "Audit every package.",
		Status: protocol.WorkflowRunning, Execution: 1, Agents: agents, Done: done, Running: agents - done,
		StartedAt: time.Now(),
		Phases:    []protocol.WorkflowPhase{{Title: "Review", Agents: agents, Done: done, Running: agents - done}, {Title: "Verify"}}}
}

// A run from start to finish: a row when it starts and when it ends, a
// footer line in between, nothing for progress.
func TestWorkflowRowsAndFooter(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	printedPlain(m)

	ev(m, protocol.WorkflowUpdated{Run: wfRunning(0, 0), Transition: true})
	out := printedPlain(m)
	if !strings.Contains(out, "• Started workflow audit-packages") || !strings.Contains(out, "Audit every package.") ||
		!strings.Contains(out, "/workflows to watch, pause or stop") {
		t.Fatalf("start row:\n%s", out)
	}
	ev(m, protocol.WorkflowUpdated{Run: wfRunning(1, 4), Agents: []protocol.WorkflowAgent{
		{Seq: 1, Label: "review tui", Phase: "Review", Status: protocol.WorkflowAgentDone, ThreadID: "t1"},
		{Seq: 2, Label: "review protocol", Phase: "Review", Status: protocol.WorkflowAgentRunning, ThreadID: "t2"},
	}, Logs: []string{"4 packages"}})
	if out := printedPlain(m); strings.TrimSpace(out) != "" {
		t.Fatalf("progress printed a row:\n%s", out)
	}
	if v := plainView(m); !strings.Contains(v, "workflow audit-packages running · 1/4 agents · /workflows to view") {
		t.Fatalf("footer:\n%s", v)
	}

	// With a background terminal as well, the footer names both.
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "1001", "npm run dev"))
	ev(m, protocol.TaskComplete{})
	if v := plainView(m); !strings.Contains(v, "1 background terminal running") || !strings.Contains(v, "workflow audit-packages running") {
		t.Fatalf("footer with a terminal:\n%s", v)
	}
	printedPlain(m)

	// A warning is shown once, in the transcript.
	ev(m, protocol.WorkflowUpdated{Run: wfRunning(1, 30), Warning: "Workflow audit-packages has started 30 agents."})
	if out := printedPlain(m); !strings.Contains(out, "has started 30 agents. /workflows shows it and can pause or stop it.") {
		t.Fatalf("warning:\n%s", out)
	}

	done := wfRunning(4, 4)
	done.Status, done.Running, done.Tokens = protocol.WorkflowCompleted, 0, 52_000
	done.FinishedAt = done.StartedAt.Add(72 * time.Second)
	done.Phases[0].Running = 0
	ev(m, protocol.WorkflowUpdated{Run: done, Transition: true})
	out = printedPlain(m)
	if !strings.Contains(out, "• Workflow audit-packages completed") || !strings.Contains(out, "4 agents · 52K tokens · 1m 12s") ||
		!strings.Contains(out, "Review 4/4") {
		t.Fatalf("end row:\n%s", out)
	}
	if v := plainView(m); strings.Contains(v, "workflow audit-packages running") {
		t.Fatalf("footer after the end:\n%s", v)
	}
}

func TestWorkflowStatusRows(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.WorkflowUpdated{Run: wfRunning(0, 0), Transition: true})
	printedPlain(m)

	paused := wfRunning(2, 5)
	paused.Status, paused.Running, paused.Resumable = protocol.WorkflowPaused, 0, true
	ev(m, protocol.WorkflowUpdated{Run: paused, Transition: true})
	if out := printedPlain(m); !strings.Contains(out, "• Paused workflow audit-packages") ||
		!strings.Contains(out, "2 of 5 agents finished · /workflows to resume") {
		t.Fatalf("paused:\n%s", out)
	}

	// A resume: the agent list starts over, the reused ones marked.
	resumed := wfRunning(2, 2)
	resumed.Execution, resumed.Replayed = 2, 2
	ev(m, protocol.WorkflowUpdated{Run: resumed, Reset: true, Transition: true, Agents: []protocol.WorkflowAgent{
		{Seq: 1, Label: "a", Status: protocol.WorkflowAgentDone, Replayed: true},
		{Seq: 2, Label: "b", Status: protocol.WorkflowAgentDone, Replayed: true}}})
	if out := printedPlain(m); !strings.Contains(out, "• Resumed workflow audit-packages") {
		t.Fatalf("resumed:\n%s", out)
	}
	if r := m.wf.runs["wf-1"]; len(r.agents) != 2 || !r.full {
		t.Fatalf("agents after the reset: %+v", r)
	}

	failed := resumed
	failed.Status, failed.Error, failed.Failed, failed.Agents = protocol.WorkflowFailed, "agent #3 (c): boom", 1, 3
	ev(m, protocol.WorkflowUpdated{Run: failed, Transition: true})
	if out := printedPlain(m); !strings.Contains(out, "• Workflow audit-packages failed") || !strings.Contains(out, "agent #3 (c): boom") ||
		!strings.Contains(out, "2 of 3 agents finished, 1 failed") {
		t.Fatalf("failed:\n%s", out)
	}

	restarted := wfRunning(0, 0)
	restarted.Execution, restarted.Restarted = 3, true
	ev(m, protocol.WorkflowUpdated{Run: restarted, Reset: true, Transition: true})
	if out := printedPlain(m); !strings.Contains(out, "• Restarted workflow audit-packages") {
		t.Fatalf("restarted:\n%s", out)
	}
	if r := m.wf.runs["wf-1"]; len(r.agents) != 0 {
		t.Fatalf("agents after the restart: %+v", r.agents)
	}

	stopped := restarted
	stopped.Status = protocol.WorkflowStopped
	ev(m, protocol.WorkflowUpdated{Run: stopped, Transition: true})
	if out := printedPlain(m); !strings.Contains(out, "• Stopped workflow audit-packages") {
		t.Fatalf("stopped:\n%s", out)
	}
}

// /workflows: the list, a run with its phases, agents and log, and the
// keys that control it.
func TestWorkflowsView(t *testing.T) {
	m, be := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	m.runCommand("workflows", "")
	if _, ok := lastOp(be).(protocol.ListWorkflows); !ok {
		t.Fatalf("op %#v", lastOp(be))
	}
	if v := plainView(m); !strings.Contains(v, "Workflows") || !strings.Contains(v, "No workflow has run in this session.") {
		t.Fatalf("empty view:\n%s", v)
	}

	ev(m, protocol.WorkflowUpdated{Run: wfRunning(1, 3), Agents: []protocol.WorkflowAgent{
		{Seq: 1, Label: "review tui", Phase: "Review", Status: protocol.WorkflowAgentDone, ThreadID: "t1"},
		{Seq: 2, Label: "review protocol", Phase: "Review", Status: protocol.WorkflowAgentRunning, ThreadID: "t2"},
		{Seq: 3, Label: "review backend", Phase: "Review", Status: protocol.WorkflowAgentQueued},
	}, Logs: []string{"3 packages to review"}})
	old := protocol.WorkflowRun{ID: "wf-0", Name: "survey-items", Status: protocol.WorkflowPaused, Resumable: true,
		Execution: 1, Agents: 40, Done: 12, StartedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-30 * time.Minute)}
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{wfRunning(1, 3), old},
		Saved: []protocol.SavedWorkflow{{Name: "audit-packages", Description: "Audit every package.", Scope: "project"}}})
	v := plainView(m)
	for _, want := range []string{"› ● audit-packages", "running", "1/3 agents", "Review 1/3",
		"‖ survey-items", "paused", "12/40 agents", "30m ago",
		"Saved", "/audit-packages  project  Audit every package.",
		"enter open · p pause · x stop · R restart · s save (S: to the project) · esc close"} {
		if !strings.Contains(v, want) {
			t.Fatalf("list lacks %q:\n%s", want, v)
		}
	}

	// The paused run: resume and forget apply; pause does not.
	press(m, "down")
	if v := plainView(m); !strings.Contains(v, "r resume · x stop · R restart") || !strings.Contains(v, "f forget") {
		t.Fatalf("hints for a paused run:\n%s", v)
	}
	n := len(be.ops)
	press(m, "p")
	if len(be.ops) != n {
		t.Fatalf("pause sent for a paused run: %#v", lastOp(be))
	}
	press(m, "r")
	if op, _ := lastOp(be).(protocol.WorkflowControl); op.RunID != "wf-0" || op.Action != protocol.WorkflowResume {
		t.Fatalf("op %#v", lastOp(be))
	}
	// Opening it asks for its agents: the UI has not seen them.
	press(m, "enter")
	if op, _ := lastOp(be).(protocol.ListWorkflows); op.RunID != "wf-0" {
		t.Fatalf("op %#v", lastOp(be))
	}
	if v := plainView(m); !strings.Contains(v, "Workflow survey-items") || !strings.Contains(v, "0 of 40 loaded…") {
		t.Fatalf("run before its agents came:\n%s", v)
	}
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{wfRunning(1, 3), old}, RunID: "wf-0",
		Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "item 1", Status: protocol.WorkflowAgentDone},
			{Seq: 2, Label: "item 2", Status: protocol.WorkflowAgentInterrupted}}, Logs: []string{"paused by the user"}})
	if v := plainView(m); strings.Contains(v, "loaded…") || !strings.Contains(v, "#1   item 1") ||
		!strings.Contains(v, "interrupted") || !strings.Contains(v, "paused by the user") {
		t.Fatalf("run with its agents:\n%s", v)
	}
	press(m, "esc")
	if m.wf.view == nil || m.wf.view.runID != "" || m.wf.view.cursor != "wf-0" {
		t.Fatalf("esc from a run: %+v", m.wf.view)
	}

	// The running one.
	press(m, "up", "enter")
	v = plainView(m)
	for _, want := range []string{"Workflow audit-packages  ● running", "Audit every package.", "1/3 agents · 2 running",
		"● Review", "1/3  2 running", "○ Verify", "Agents",
		"› ✓ #1   review tui", "● #2   review protocol", "○ #3   review backend", "queued  Review",
		"Log", "3 packages to review", "enter watch agent · p pause · x stop"} {
		if !strings.Contains(v, want) {
			t.Fatalf("run lacks %q:\n%s", want, v)
		}
	}
	for key, want := range map[string]protocol.WorkflowControl{
		"p": {RunID: "wf-1", Action: protocol.WorkflowPause},
		"x": {RunID: "wf-1", Action: protocol.WorkflowStop},
		"R": {RunID: "wf-1", Action: protocol.WorkflowRestart},
		"s": {RunID: "wf-1", Action: protocol.WorkflowSave, Scope: "user"},
		"S": {RunID: "wf-1", Action: protocol.WorkflowSave, Scope: "project"},
	} {
		press(m, key)
		if key == "R" {
			// A restart throws the finished agents away: asked twice.
			if _, sent := lastOp(be).(protocol.WorkflowControl); sent && lastOp(be).(protocol.WorkflowControl).Action == protocol.WorkflowRestart {
				t.Fatal("restart sent on the first press")
			}
			if v := plainView(m); !strings.Contains(v, "Press R again to restart audit-packages from scratch") {
				t.Fatalf("no question:\n%s", v)
			}
			press(m, key)
		}
		want.SessionID = "s" // ops name the session they are for
		if op, _ := lastOp(be).(protocol.WorkflowControl); op != want {
			t.Fatalf("%s sent %#v, want %#v", key, lastOp(be), want)
		}
	}
	n = len(be.ops)
	press(m, "f", "r") // neither applies to a running run
	if len(be.ops) != n {
		t.Fatalf("sent %#v for a running run", lastOp(be))
	}

	// An agent whose thread the UI has: Enter shows it.
	evIn(m, "", protocol.ThreadStarted{ThreadID: "t2", Nickname: "review protocol", Role: "workflow", Path: "/root/audit-packages/2-review-protocol"})
	press(m, "down", "enter")
	if m.wf.view != nil || m.thread != "t2" {
		t.Fatalf("after enter on an agent: view %+v, thread %q", m.wf.view, m.thread)
	}

	// A forgotten run leaves the open view. Only a run that is not going
	// can be forgotten: a list without a running one is older than it.
	m.showThread("")
	m.runCommand("workflows", "")
	press(m, "enter")
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{old}})
	if m.wf.view.runID != "wf-1" || len(m.wf.runs) != 2 {
		t.Fatalf("a list from before the run started took it away: %+v, %d runs", m.wf.view, len(m.wf.runs))
	}
	stopped := wfRunning(1, 3)
	stopped.Status, stopped.Running = protocol.WorkflowStopped, 0
	ev(m, protocol.WorkflowUpdated{Run: stopped, Transition: true})
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{old}})
	if m.wf.view.runID != "" || len(m.wf.runs) != 1 {
		t.Fatalf("after the run was forgotten: %+v, %d runs", m.wf.view, len(m.wf.runs))
	}
	// Forgetting deletes the run: asked twice, and another key takes the
	// question back.
	n = len(be.ops)
	press(m, "f")
	if v := plainView(m); len(be.ops) != n || !strings.Contains(v, "Press f again to forget survey-items") {
		t.Fatalf("first f: %#v\n%s", lastOp(be), v)
	}
	press(m, "down", "f")
	if len(be.ops) != n {
		t.Fatalf("forget sent after another key: %#v", lastOp(be))
	}
	press(m, "f")
	if op, _ := lastOp(be).(protocol.WorkflowControl); op.RunID != "wf-0" || op.Action != protocol.WorkflowForget {
		t.Fatalf("op %#v", lastOp(be))
	}
	press(m, "esc")
	if m.wf.view != nil {
		t.Fatal("esc did not close the list")
	}
}

// A resumed session: history prints the rows, the runs come from
// session_configured, and replayed events do not count as live ones.
func TestWorkflowsOnResume(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	paused := wfRunning(2, 5)
	paused.Status, paused.Running, paused.Resumable = protocol.WorkflowPaused, 0, true
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s2", Resumed: true,
		Workflows: []protocol.WorkflowRun{paused},
		InitialMessages: []protocol.EventMsg{
			protocol.UserMessage{Message: "audit it"},
			protocol.WorkflowUpdated{Run: wfRunning(0, 0)},
			protocol.WorkflowUpdated{Run: paused},
		}})
	out := printedPlain(m)
	if strings.Count(out, "• Started workflow audit-packages") != 1 || strings.Count(out, "• Paused workflow audit-packages") != 1 {
		t.Fatalf("replay:\n%s", out)
	}
	if r := m.wf.runs["wf-1"]; r == nil || r.run.Status != protocol.WorkflowPaused || len(m.wf.runs) != 1 {
		t.Fatalf("runs %+v", m.wf.runs)
	}
	if v := plainView(m); strings.Contains(v, "workflow audit-packages running") {
		t.Fatalf("footer for a paused run:\n%s", v)
	}

	// A new session forgets them.
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s3"})
	if len(m.wf.runs) != 0 {
		t.Fatalf("runs kept across sessions: %+v", m.wf.runs)
	}
}

// Names and text from a script cannot write escapes to the terminal.
func TestWorkflowTextIsSanitized(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	esc := "\x1b]0;PWNED\x07\x1b[2J"
	run := wfRunning(0, 1)
	run.Name, run.Description, run.Error = "n"+esc, "d"+esc, "e"+esc
	run.Phases[0].Title = "p" + esc
	ev(m, protocol.WorkflowUpdated{Run: run, Logs: []string{"l" + esc},
		Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "a" + esc, Phase: "p" + esc, Status: protocol.WorkflowAgentFailed, Error: "x" + esc}}})
	m.runCommand("workflows", "")
	check := func(step string) {
		t.Helper()
		m.width, m.height = 120, 60
		for _, s := range append(m.out.takeQueued(), m.View().Content) {
			if strings.Contains(s, "\x1b]0;") || strings.Contains(s, "\x1b[2J") {
				t.Fatalf("%s: escape reached the terminal: %q", step, s)
			}
		}
	}
	check("list")
	press(m, "enter")
	check("run")
}

func TestProgressBar(t *testing.T) {
	st := newTestModel().st
	text := func(done, failed, total int) string {
		var b strings.Builder
		for _, s := range progressBar(st, done, failed, total, 8) {
			b.WriteString(s.Text)
		}
		return b.String()
	}
	for _, c := range []struct {
		done, failed, total int
		want                string
	}{
		{0, 0, 0, "░░░░░░░░"},
		{0, 0, 4, "░░░░░░░░"},
		{2, 0, 4, "████░░░░"},
		{4, 0, 4, "████████"},
		{99, 1, 100, "████████"}, // a failure always shows
		{1, 0, 1000, "░░░░░░░░"},
	} {
		if got := text(c.done, c.failed, c.total); got != c.want {
			t.Errorf("bar(%d, %d, %d) = %q, want %q", c.done, c.failed, c.total, got, c.want)
		}
	}
}
