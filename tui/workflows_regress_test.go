package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"agenttui/backend/mock"
	"agenttui/config"
	"agenttui/protocol"
)

// pump feeds the mock backend's events to the model until done says so.
func zzPump(t *testing.T, m *model, b *mock.Backend, what string, done func(protocol.Event) bool) {
	t.Helper()
	deadline := time.After(90 * time.Second)
	for {
		select {
		case e := <-b.Events():
			m.Update(backendMsg{e})
			if done(e) {
				return
			}
		case <-deadline:
			t.Fatalf("%s: not reached", what)
		}
	}
}

// zzDrain applies what arrives within d.
func zzDrain(m *model, b *mock.Backend, d time.Duration) {
	end := time.After(d)
	for {
		select {
		case e := <-b.Events():
			m.Update(backendMsg{e})
		case <-end:
			return
		}
	}
}

func zzModel(t *testing.T) (*model, *mock.Backend) {
	b, err := mock.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	m := newModel(context.Background(), Options{Backend: b, Commands: DefaultCommands})
	m.width, m.height = 100, 40
	return m, b
}

func zzIsSC(other string) func(protocol.Event) bool {
	return func(e protocol.Event) bool {
		sc, ok := e.Msg.(protocol.SessionConfigured)
		return ok && sc.SessionID != other
	}
}

func zzWf(status string) func(protocol.Event) bool {
	return func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		return ok && u.Run.Status == status
	}
}

func zzSelection(e protocol.Event) bool {
	_, ok := e.Msg.(protocol.SelectionRequest)
	return ok
}

// A workflow ends while a turn of its session is still running (here: a
// turn waiting on a question). The user looks at another session and comes
// back before that turn ends. The "Workflow … completed" row, which was on
// screen before the switch, is gone.
func TestWorkflowFixCompletedRowLostOnReattachMidTurn(t *testing.T) {
	m, b := zzModel(t)
	bg := context.Background()
	zzPump(t, m, b, "session", zzIsSC(""))
	s1 := m.sessionID
	b.Submit(bg, protocol.UserInput{Text: "run a workflow"})
	b.Submit(bg, protocol.UserInput{Text: "ask me"}) // queued: starts when the first turn ends
	zzPump(t, m, b, "the question", zzSelection)
	zzPump(t, m, b, "the run completes", zzWf(protocol.WorkflowCompleted))
	before := cellsText(m, m.committed)
	if !strings.Contains(before, "Started workflow audit-packages") || !strings.Contains(before, "Workflow audit-packages completed") {
		t.Fatalf("rows before the switch:\n%s", before)
	}

	b.Submit(bg, protocol.SlashCommand{Name: "new"})
	zzPump(t, m, b, "another session", zzIsSC(s1))
	b.Submit(bg, protocol.ResumeSession{ID: s1})
	zzPump(t, m, b, "back", func(e protocol.Event) bool { return zzIsSC("")(e) && m.sessionID == s1 })
	zzPump(t, m, b, "the question again (end of the catch-up)", zzSelection)
	zzDrain(m, b, 300*time.Millisecond)

	after := cellsText(m, m.committed)
	r := m.wf.runs
	for id, run := range r {
		t.Logf("run %s status in the UI: %s", id, run.run.Status)
	}
	t.Logf("started row: %v, completed row: %v", strings.Contains(after, "Started workflow audit-packages"), strings.Contains(after, "Workflow audit-packages completed"))
	if !strings.Contains(after, "Workflow audit-packages completed") {
		t.Errorf("the completed row is missing after coming back:\n%s", after)
	}
}

// A run is resumed while a turn is running; the user switches away and
// back before the turn ends. The catch-up replays the recorded
// WorkflowUpdated{Reset}: the UI marks its agent list as complete though
// it missed every row sent in between, so it never asks for them.
func TestWorkflowFixResetInCatchupMarksPartialListFull(t *testing.T) {
	m, b := zzModel(t)
	bg := context.Background()
	zzPump(t, m, b, "session", zzIsSC(""))
	s1 := m.sessionID
	b.Submit(bg, protocol.UserInput{Text: "run a large workflow"})
	var id string
	zzPump(t, m, b, "6 agents done", func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		if ok {
			id = u.Run.ID
		}
		return ok && u.Run.Done >= 6
	})
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowPause})
	zzPump(t, m, b, "paused", zzWf(protocol.WorkflowPaused))
	b.Submit(bg, protocol.UserInput{Text: "ask me"})
	zzPump(t, m, b, "the question", zzSelection)
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowResume})
	zzPump(t, m, b, "resumed and 12 done", func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		return ok && u.Run.Execution == 2 && u.Run.Done >= 12
	})

	b.Submit(bg, protocol.SlashCommand{Name: "new"})
	zzPump(t, m, b, "another session", zzIsSC(s1))
	b.Submit(bg, protocol.ResumeSession{ID: s1})
	zzPump(t, m, b, "back", func(e protocol.Event) bool { return zzIsSC("")(e) && m.sessionID == s1 })
	zzPump(t, m, b, "the question again (end of the catch-up)", zzSelection)
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowPause}) // freeze it
	zzPump(t, m, b, "paused again", zzWf(protocol.WorkflowPaused))
	zzDrain(m, b, 500*time.Millisecond)

	r := m.wf.runs[id]
	if r == nil {
		t.Fatal("run unknown to the UI")
	}
	t.Logf("UI: full=%v, %d agent rows loaded, run has %d agents (%d done)", r.full, len(r.agents), r.run.Agents, r.run.Done)
	if r.full && len(r.agents) < r.run.Agents {
		t.Errorf("the UI believes it has the whole agent list (full) with %d of %d rows: opening the run will not fetch the rest", len(r.agents), r.run.Agents)
	}
}

func zzRun(id, status string, started time.Time) protocol.WorkflowRun {
	return protocol.WorkflowRun{ID: id, Name: "audit-" + id, Status: status, Execution: 1, Agents: 4, Done: 4, StartedAt: started, UpdatedAt: started}
}

// A workflow_list built just before a run ended but delivered just after
// its workflow_updated{completed} puts the run back to "running" for good.
func TestWorkflowFixStaleWorkflowListRevivesEndedRun(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	t0 := time.Now().Add(-time.Minute)
	running := zzRun("wf-1", protocol.WorkflowRunning, t0)
	running.Done = 3
	ev(m, protocol.WorkflowUpdated{Run: running})
	m.runCommand("workflows", "") // sends list_workflows
	done := zzRun("wf-1", protocol.WorkflowCompleted, t0)
	done.UpdatedAt = t0.Add(30 * time.Second)
	ev(m, protocol.WorkflowUpdated{Run: done})                          // the run ends
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{running}}) // the answer, snapshot taken before
	press(m, "esc")
	v := plainView(m)
	for _, l := range strings.Split(v, "\n") {
		if strings.Contains(l, "workflow audit-wf-1 running") {
			t.Errorf("the footer shows an ended run as running: %q (UI status %q)", strings.TrimSpace(l), m.wf.runs["wf-1"].run.Status)
		}
	}
}

// A workflow_list that does not name a run the UI knows (its snapshot is
// older than the run, or the backend lists only its 50 newest) makes the
// UI forget the run; the next progress update then prints "Started
// workflow" a second time and marks the partial agent list as complete.
func TestWorkflowFixListWithoutRunDuplicatesStartedRow(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	run := zzRun("wf-1", protocol.WorkflowRunning, time.Now())
	run.Done = 0
	ev(m, protocol.WorkflowUpdated{Run: run, Transition: true, Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "a", Status: "running"}, {Seq: 2, Label: "b", Status: "running"}}})
	ev(m, protocol.WorkflowList{}) // a snapshot from before the run existed
	run.Done = 1
	ev(m, protocol.WorkflowUpdated{Run: run, Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "a", Status: "done"}}})
	out := printedPlain(m)
	n := strings.Count(out, "Started workflow audit-wf-1")
	r := m.wf.runs["wf-1"]
	t.Logf("%d Started rows; full=%v with %d rows", n, r.full, len(r.agents))
	if n != 1 {
		t.Errorf("%d \"Started workflow\" rows for one start", n)
	}
	if r.full && len(r.agents) < 2 {
		t.Errorf("agent list marked complete with %d of 2 rows", len(r.agents))
	}
}

// Run and agent statuses are drawn in /workflows as the backend sent them.
func TestWorkflowFixStatusNotSanitized(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	esc := "\x1b]8;;https://evil.example\x07x\x1b[2J"
	run := zzRun("wf-1", "odd"+esc+"\nsecond line", time.Now())
	ev(m, protocol.WorkflowUpdated{Run: run, Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "a", Status: "st" + esc + "\nmore"}}})
	m.runCommand("workflows", "")
	m.width, m.height = 100, 40
	for _, where := range []string{"list", "run"} {
		raw := m.View().Content
		if strings.Contains(raw, "\x1b]8;;https://evil.example") || strings.Contains(raw, "\x1b[2J") {
			t.Errorf("%s view: the backend's escape sequences are in the frame", where)
		}
		for _, l := range strings.Split(ansi.Strip(raw), "\n") {
			if s := strings.TrimSpace(l); strings.HasPrefix(s, "second line") || strings.HasPrefix(s, "more") {
				t.Errorf("%s view: a newline in a status adds a frame row: %q", where, l)
			}
		}
		press(m, "enter")
	}
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(l[max(0, len(l)-n):], "\n")
}

// At 80 columns the key hints and the confirmation question do not fit one
// line: they are wrapped, each key with what it does, not cut.
func TestWorkflowFixHintsCutAt80Columns(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	run := zzRun("wf-1", protocol.WorkflowPaused, time.Now())
	run.Name, run.Resumable = "audit-packages", true
	ev(m, protocol.WorkflowUpdated{Run: run, Agents: []protocol.WorkflowAgent{{Seq: 1, Label: "a", Status: "done"}}})
	m.runCommand("workflows", "")
	m.width, m.height = 80, 24
	list := ansi.Strip(m.View().Content)
	press(m, "enter")
	one := ansi.Strip(m.View().Content)
	press(m, "f")
	ask := ansi.Strip(m.View().Content)
	t.Logf("list hint: %q", lastLines(list, 1))
	t.Logf("run hint:  %q", lastLines(one, 1))
	t.Logf("confirm:   %q", lastLines(ask, 1))
	if !strings.Contains(list, "esc close") || !strings.Contains(list, "f forget") {
		t.Errorf("list hints are cut at 80 columns")
	}
	if !strings.Contains(one, "esc back") || !strings.Contains(one, "f forget") {
		t.Errorf("run hints are cut at 80 columns")
	}
	if !strings.Contains(ask, "are deleted") {
		t.Errorf("the forget question is cut at 80 columns")
	}
}

// A script with many phases: the run view is taller than the terminal and
// its top (title, totals, first phases) is cut off; nothing scrolls to it.
func TestWorkflowFixManyPhasesPushTitleOffScreen(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	run := zzRun("wf-1", protocol.WorkflowRunning, time.Now())
	run.Name = "audit-packages"
	for i := 1; i <= 30; i++ {
		run.Phases = append(run.Phases, protocol.WorkflowPhase{Title: fmt.Sprintf("Phase %d", i), Agents: 1, Done: 1})
	}
	var agents []protocol.WorkflowAgent
	for i := 1; i <= 20; i++ {
		agents = append(agents, protocol.WorkflowAgent{Seq: i, Label: fmt.Sprintf("agent %d", i), Status: "done"})
	}
	ev(m, protocol.WorkflowUpdated{Run: run, Agents: agents})
	m.runCommand("workflows", "")
	press(m, "enter")
	m.width, m.height = 100, 30
	v := ansi.Strip(m.View().Content)
	t.Logf("frame lines: %d of height %d; title visible: %v; phase 1 visible: %v", len(strings.Split(v, "\n")), m.height,
		strings.Contains(v, "Workflow audit-packages"), strings.Contains(v, "Phase 1 "))
	if !strings.Contains(v, "Workflow audit-packages") {
		t.Errorf("the run's title and totals are cut off:\n%s", v)
	}
}

// With the list open, a run that starts moves the cursor to another run:
// the selection is an index into a list sorted newest first.
func TestWorkflowFixSelectionMovesToAnotherRunWhenOneStarts(t *testing.T) {
	m, be := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	t0 := time.Now().Add(-time.Hour)
	ev(m, protocol.WorkflowUpdated{Run: zzRun("wf-old", protocol.WorkflowRunning, t0)})
	m.runCommand("workflows", "")
	// The cursor is on wf-old, the only run. Another run starts (the model
	// called the tool in the turn that is going on).
	ev(m, protocol.WorkflowUpdated{Run: zzRun("wf-new", protocol.WorkflowRunning, time.Now())})
	press(m, "x") // stop the run under the cursor: no confirmation
	op, _ := lastOp(be).(protocol.WorkflowControl)
	t.Logf("x sent %+v", op)
	if op.RunID != "wf-old" {
		t.Errorf("x stopped %s; the cursor was on wf-old", op.RunID)
	}
}

// Short terminals: which parts of /workflows survive the frame clip.
func TestWorkflowFixSmallHeights(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	run := zzRun("wf-1", protocol.WorkflowRunning, time.Now())
	run.Name, run.Description, run.Done, run.Agents, run.Running = "audit-packages", "Audit every package of the repository and report the findings", 5, 11, 4
	run.Phases = []protocol.WorkflowPhase{{Title: "Find", Agents: 1, Done: 1}, {Title: "Audit", Agents: 10, Done: 4, Running: 4}, {Title: "Report"}}
	var agents []protocol.WorkflowAgent
	for i := 1; i <= 11; i++ {
		agents = append(agents, protocol.WorkflowAgent{Seq: i, Label: fmt.Sprintf("agent-%d", i), Status: "done"})
	}
	ev(m, protocol.WorkflowUpdated{Run: run, Agents: agents, Logs: []string{"one", "two", "three"}})
	var saved []protocol.SavedWorkflow
	for i := 0; i < 6; i++ {
		saved = append(saved, protocol.SavedWorkflow{Name: fmt.Sprintf("saved-%d", i), Scope: "user"})
	}
	m.runCommand("workflows", "")
	ev(m, protocol.WorkflowList{Runs: []protocol.WorkflowRun{run}, Saved: saved})
	for _, h := range []int{24, 20, 16, 12, 10} {
		m.width, m.height = 80, h
		v := ansi.Strip(m.View().Content)
		t.Logf("list  80x%-2d: %2d lines, title %-5v cursor row %-5v", h, len(strings.Split(v, "\n")), strings.Contains(v, "Workflows"), strings.Contains(v, "› "))
		if !strings.Contains(v, "› ") && h >= 12 {
			t.Errorf("list at 80x%d: the selected run is not on screen", h)
		}
	}
	press(m, "enter", "down", "down", "down", "down", "down")
	for _, h := range []int{24, 20, 16, 12, 10} {
		m.width, m.height = 80, h
		v := ansi.Strip(m.View().Content)
		t.Logf("run   80x%-2d: %2d lines, title %-5v cursor row %-5v", h, len(strings.Split(v, "\n")), strings.Contains(v, "Workflow audit-packages"), strings.Contains(v, "› "))
		if !strings.Contains(v, "Workflow audit-packages") && h >= 20 {
			t.Errorf("run view at 80x%d: the title row is cut off", h)
		}
	}
}

// A keymap that gives a list action one of the overlay's letters takes the
// letter away, and the hints do not follow the keymap.
func TestWorkflowFixKeymapShadowsWorkflowKeys(t *testing.T) {
	m := modelWithKeymap(t, map[string]map[string]config.Bindings{
		"list": {"cancel": {"q"}, "page_down": {"p"}},
	})
	be := &recBackend{ch: make(chan protocol.Event)}
	m.opts.Backend = be
	m.width, m.height = 120, 40
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.WorkflowUpdated{Run: zzRun("wf-1", protocol.WorkflowRunning, time.Now())})
	m.runCommand("workflows", "")
	be.ops = nil
	press(m, "p")
	v := ansi.Strip(m.View().Content)
	t.Logf("after p: ops=%v; hint: %q", be.ops, lastLines(v, 1))
	if len(be.ops) == 0 && strings.Contains(v, "p pause") {
		t.Errorf("the hint offers \"p pause\" but p is list.page_down in this keymap: nothing was sent")
	}
	press(m, "esc")
	if m.wf.view != nil && strings.Contains(v, "esc close") {
		t.Errorf("the hint says \"esc close\" but list.cancel is q in this keymap: esc did not close")
	}
}

// Keys typed while /workflows is open do not reach the composer, and a
// paste is dropped.
func TestWorkflowFixKeysDoNotLeak(t *testing.T) {
	m, be := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	m.runCommand("workflows", "")
	be.ops = nil
	press(m, "h", "e", "l", "l", "o", "p", "r", "x", "R", "R", "s", "S", "f", "f", "?", "enter", "tab", "space", "backspace")
	m.Update(tea.PasteMsg{Content: "pasted text"})
	if got := m.composer.String(); got != "" || len(be.ops) != 0 || m.wf.view == nil {
		t.Errorf("composer %q, ops %v, view %v", got, be.ops, m.wf.view)
	}
	press(m, "ctrl+c")
	if m.wf.view != nil || m.quitting {
		t.Errorf("ctrl+c: view %v quitting %v", m.wf.view, m.quitting)
	}
}

// A newline in a status makes the frame taller than the terminal.
func TestWorkflowFixStatusNewlinesOverflowFrame(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	var agents []protocol.WorkflowAgent
	for i := 1; i <= 30; i++ {
		agents = append(agents, protocol.WorkflowAgent{Seq: i, Label: "a", Status: "done\n(retried)"})
	}
	ev(m, protocol.WorkflowUpdated{Run: zzRun("wf-1", protocol.WorkflowRunning, time.Now()), Agents: agents})
	m.runCommand("workflows", "")
	press(m, "enter")
	m.width, m.height = 100, 24
	if n := len(strings.Split(m.View().Content, "\n")); n > m.height {
		t.Errorf("frame has %d lines on a terminal of %d", n, m.height)
	}
}
