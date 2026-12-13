package mock

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agenttui/backend/workflow"
	"agenttui/protocol"
)

func init() { wfDelay = 4 * time.Millisecond }

// until reads events until done says so, and returns them.
func until(t *testing.T, b *Backend, what string, done func(e protocol.Event) bool) []protocol.Event {
	t.Helper()
	var seen []protocol.Event
	deadline := time.After(30 * time.Second)
	for {
		select {
		case e, ok := <-b.Events():
			if !ok {
				t.Fatalf("%s: events closed", what)
			}
			seen = append(seen, e)
			if done(e) {
				return seen
			}
		case <-deadline:
			var kinds []string
			for _, e := range seen {
				kinds = append(kinds, protocol.EventType(e.Msg))
			}
			t.Fatalf("%s: not reached. Saw: %s", what, strings.Join(kinds, " "))
		}
	}
}

func workflowStatus(status string) func(protocol.Event) bool {
	return func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		return ok && u.Run.Status == status
	}
}

func mainTurnDone(e protocol.Event) bool {
	_, ok := e.Msg.(protocol.TaskComplete)
	return ok && e.Thread == ""
}

// "workflow" runs the audit script on the real engine: a tool call, a
// run whose agents are parent-owned threads, and a turn with the result.
func TestWorkflowDemo(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	bg := context.Background()
	b.Submit(bg, protocol.UserInput{Text: "audit this with a workflow"})
	evs := until(t, b, "the run completes", workflowStatus(protocol.WorkflowCompleted))
	evs = append(evs, until(t, b, "the result turn", func(e protocol.Event) bool {
		m, ok := e.Msg.(protocol.AgentMessage)
		return ok && e.Thread == "" && strings.Contains(m.Message, "workflow finished")
	})...)

	var call *protocol.ToolCallBegin
	var callEnd *protocol.ToolCallEnd
	threads, closed := map[string]protocol.ThreadStarted{}, 0
	rows := map[int]protocol.WorkflowAgent{}
	var statuses []string
	var last protocol.WorkflowRun
	var report string
	for _, e := range evs {
		switch m := e.Msg.(type) {
		case protocol.ToolCallBegin:
			call = &m
		case protocol.ToolCallEnd:
			callEnd = &m
		case protocol.ThreadStarted:
			threads[m.ThreadID] = m
		case protocol.ThreadClosed:
			closed++
		case protocol.WorkflowUpdated:
			if e.Session == "" {
				t.Fatal("a workflow update without its session")
			}
			if len(statuses) == 0 || statuses[len(statuses)-1] != m.Run.Status {
				statuses = append(statuses, m.Run.Status)
			}
			for _, a := range m.Agents {
				rows[a.Seq] = a
			}
			last = m.Run
		case protocol.AgentMessage:
			if e.Thread == "" {
				report = m.Message
			}
		}
	}
	if call == nil || call.Tool != workflow.ToolName || callEnd == nil || callEnd.IsError {
		t.Fatalf("tool call %+v / %+v", call, callEnd)
	}
	var in workflow.ToolInput
	if json.Unmarshal([]byte(call.Arguments), &in) != nil || !strings.Contains(in.Script, "audit-packages") {
		t.Fatalf("tool arguments %q", call.Arguments)
	}
	if strings.Join(statuses, " ") != "running completed" {
		t.Fatalf("statuses %v", statuses)
	}
	// 1 finder, 6 audits, a verify for each audit with findings, 1 report.
	if last.Agents < 8 || last.Done != last.Agents || last.Failed != 0 || last.Running != 0 || last.Name != "audit-packages" {
		t.Fatalf("final run %+v", last)
	}
	if len(last.Phases) != 3 || last.Phases[0].Done != 1 || last.Phases[1].Agents < 6 || last.Phases[2].Done != 1 {
		t.Fatalf("phases %+v", last.Phases)
	}
	if !strings.Contains(last.Result, `"packages":6`) || last.Tokens == 0 || last.ScriptPath == "" {
		t.Fatalf("result %q tokens %d", last.Result, last.Tokens)
	}
	if len(rows) != last.Agents || len(threads) != last.Agents || closed != last.Agents {
		t.Fatalf("%d rows, %d threads, %d closed for %d agents", len(rows), len(threads), closed, last.Agents)
	}
	for seq, a := range rows {
		st, ok := threads[a.ThreadID]
		if a.Status != protocol.WorkflowAgentDone || !ok {
			t.Errorf("row %d: %+v", seq, a)
			continue
		}
		if !strings.HasPrefix(st.Path, "/root/audit-packages/") || st.AcceptsInput == nil || *st.AcceptsInput {
			t.Errorf("thread of row %d is not parent-owned: %+v", seq, st)
		}
	}
	if rows[2].Label != "backend/mock" || rows[2].Phase != "Audit" {
		t.Errorf("row 2 %+v", rows[2])
	}
	if !strings.Contains(report, "Audit report") {
		t.Fatalf("report turn said %q", report)
	}
	until(t, b, "the result turn ends", mainTurnDone)

	// The run is in the session's history and in what an attach reports.
	b.Submit(bg, protocol.ResumeSession{ID: last.ID}) // no such session: an error, not a crash
	b.Submit(bg, protocol.ListWorkflows{})
	list := until(t, b, "the list", func(e protocol.Event) bool { _, ok := e.Msg.(protocol.WorkflowList); return ok })
	wl := list[len(list)-1].Msg.(protocol.WorkflowList)
	if len(wl.Runs) != 1 || wl.Runs[0].ID != last.ID || wl.Runs[0].Status != protocol.WorkflowCompleted {
		t.Fatalf("list %+v", wl)
	}
}

// Pause keeps finished agents, resume replays them, and the UI can ask
// for a run's rows.
func TestWorkflowPauseResumeSave(t *testing.T) {
	old := wfDelay
	wfDelay = 40 * time.Millisecond
	defer func() { wfDelay = old }()
	dir := t.TempDir()
	b, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	b.Submit(bg, protocol.UserInput{Text: "run a large workflow"})
	var id, session string
	var warned bool
	until(t, b, "some agents done", func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		if ok {
			id, session = u.Run.ID, e.Session
			warned = warned || u.Warning != ""
		}
		return ok && u.Run.Done >= 6
	})
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowPause})
	evs := until(t, b, "paused", workflowStatus(protocol.WorkflowPaused))
	for _, e := range evs {
		if u, ok := e.Msg.(protocol.WorkflowUpdated); ok {
			warned = warned || u.Warning != ""
		}
	}
	paused := evs[len(evs)-1].Msg.(protocol.WorkflowUpdated).Run
	if !paused.Resumable || paused.Running != 0 || paused.Done < 6 || paused.Done >= paused.Agents {
		t.Fatalf("paused run %+v", paused)
	}
	if !warned {
		t.Error("no large-run warning for 41 agents")
	}

	// The rows of the paused run.
	b.Submit(bg, protocol.ListWorkflows{RunID: id})
	evs = until(t, b, "the run's rows", func(e protocol.Event) bool { _, ok := e.Msg.(protocol.WorkflowList); return ok })
	wl := evs[len(evs)-1].Msg.(protocol.WorkflowList)
	if wl.RunID != id || len(wl.Agents) != paused.Agents {
		t.Fatalf("list for the run: %d rows for %d agents", len(wl.Agents), paused.Agents)
	}
	interrupted := 0
	for _, a := range wl.Agents {
		if a.Status == protocol.WorkflowAgentInterrupted {
			interrupted++
		}
	}
	if interrupted == 0 {
		t.Error("no interrupted rows in a paused run")
	}

	// Controls that do not apply are refused with an error.
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowPause})
	until(t, b, "an error", func(e protocol.Event) bool {
		m, ok := e.Msg.(protocol.Error)
		return ok && strings.Contains(m.Message, "not running")
	})
	b.Submit(bg, protocol.WorkflowControl{RunID: "wf-nope", Action: protocol.WorkflowStop})
	until(t, b, "an error", func(e protocol.Event) bool {
		m, ok := e.Msg.(protocol.Error)
		return ok && strings.Contains(m.Message, "no such run")
	})

	// The backend goes away and comes back: the session's attach lists
	// the run, still paused, and it resumes from its finished agents.
	b.Close()
	b, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.Submit(bg, protocol.ResumeSession{ID: session})
	evs = until(t, b, "attach", func(e protocol.Event) bool {
		sc, ok := e.Msg.(protocol.SessionConfigured)
		return ok && sc.SessionID == session
	})
	sc := evs[len(evs)-1].Msg.(protocol.SessionConfigured)
	if len(sc.Workflows) != 1 || sc.Workflows[0].ID != id || sc.Workflows[0].Status != protocol.WorkflowPaused {
		t.Fatalf("workflows on attach: %+v", sc.Workflows)
	}
	var history []string
	for _, m := range sc.InitialMessages {
		if u, ok := m.(protocol.WorkflowUpdated); ok {
			history = append(history, u.Run.Status)
		}
	}
	if strings.Join(history, " ") != "running paused" {
		t.Fatalf("status changes in the history: %v", history)
	}

	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowResume})
	evs = until(t, b, "completed", workflowStatus(protocol.WorkflowCompleted))
	var reset bool
	rows := map[int]protocol.WorkflowAgent{}
	for _, e := range evs {
		if u, ok := e.Msg.(protocol.WorkflowUpdated); ok {
			if u.Reset {
				reset = true
				rows = map[int]protocol.WorkflowAgent{}
			}
			for _, a := range u.Agents {
				rows[a.Seq] = a
			}
		}
	}
	done := evs[len(evs)-1].Msg.(protocol.WorkflowUpdated).Run
	if !reset || done.Replayed < 6 || done.Agents != 41 || done.Done != 41 || done.Execution != 2 {
		t.Fatalf("resumed run %+v (reset %v)", done, reset)
	}
	replayed := 0
	for _, a := range rows {
		if a.Replayed {
			replayed++
		}
	}
	if len(rows) != 41 || replayed != done.Replayed {
		t.Fatalf("%d rows, %d replayed, run says %d", len(rows), replayed, done.Replayed)
	}
	until(t, b, "the result turn ends", mainTurnDone)

	// Save it: a slash command appears, and running it starts a new run.
	b.Submit(bg, protocol.WorkflowControl{RunID: id, Action: protocol.WorkflowSave, Scope: "user"})
	until(t, b, "the command is advertised", func(e protocol.Event) bool {
		sc, ok := e.Msg.(protocol.SlashCommands)
		if !ok {
			return false
		}
		for _, c := range sc.Commands {
			if c.Name == "survey-items" && strings.HasPrefix(c.Description, "(workflow) ") {
				return true
			}
		}
		return false
	})
	b.Submit(bg, protocol.SlashCommand{Name: "survey-items", Args: "quickly"})
	evs = until(t, b, "the saved workflow starts", func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		return ok && u.Run.ID != id && u.Run.Status == protocol.WorkflowRunning
	})
	second := evs[len(evs)-1].Msg.(protocol.WorkflowUpdated).Run.ID
	b.Submit(bg, protocol.WorkflowControl{RunID: second, Action: protocol.WorkflowStop})
	until(t, b, "stopped", func(e protocol.Event) bool {
		u, ok := e.Msg.(protocol.WorkflowUpdated)
		return ok && u.Run.ID == second && u.Run.Status == protocol.WorkflowStopped
	})
	b.Submit(bg, protocol.WorkflowControl{RunID: second, Action: protocol.WorkflowForget})
	evs = until(t, b, "forgotten", func(e protocol.Event) bool { _, ok := e.Msg.(protocol.WorkflowList); return ok })
	wl = evs[len(evs)-1].Msg.(protocol.WorkflowList)
	if len(wl.Runs) != 1 || wl.Runs[0].ID != id || len(wl.Saved) != 1 || wl.Saved[0].Name != "survey-items" {
		t.Fatalf("after forget: %+v", wl)
	}
}
