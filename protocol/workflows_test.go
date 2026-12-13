package protocol

import (
	"reflect"
	"testing"
	"time"
)

func TestWorkflowRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	run := WorkflowRun{ID: "wf-1", Name: "audit", Description: "d", Status: WorkflowRunning,
		Phases: []WorkflowPhase{{Title: "Find", Agents: 1, Done: 1}, {Title: "Audit", Agents: 3, Running: 2, Failed: 1}},
		Agents: 4, Running: 2, Done: 1, Failed: 1, Replayed: 1, Tokens: 1200, Resumable: true, Execution: 2,
		ScriptPath: "/tmp/wf-1/script.js", StartedAt: at, UpdatedAt: at.Add(time.Second)}
	for _, e := range []Event{
		{Session: "s1", Msg: WorkflowUpdated{Run: run, Reset: true, Logs: []string{"hello"}, Warning: "large",
			Agents: []WorkflowAgent{{Seq: 1, Label: "a.go", Phase: "Audit", Status: WorkflowAgentDone, Replayed: true, ThreadID: "t1"},
				{Seq: 2, Label: "b.go", Status: WorkflowAgentFailed, Error: "refused"}}}},
		{Msg: WorkflowUpdated{Run: WorkflowRun{ID: "wf-2", Name: "x", Status: WorkflowCompleted, Result: `{"ok":true}`, FinishedAt: at}}},
		{Session: "s1", Msg: WorkflowList{Runs: []WorkflowRun{run}, RunID: "wf-1", Logs: []string{"l"},
			Agents: []WorkflowAgent{{Seq: 1, Label: "a", Status: WorkflowAgentQueued}},
			Saved:  []SavedWorkflow{{Name: "audit", Description: "d", Scope: "project", Path: "/p/audit.js"}, {Name: "broken", Scope: "user", Error: "syntax"}}}},
	} {
		b, err := MarshalEvent(e)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalEvent(b)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !reflect.DeepEqual(got, e) {
			t.Errorf("round trip %s:\n got %+v\nwant %+v", b, got, e)
		}
	}
	for _, op := range []Op{
		ListWorkflows{}, ListWorkflows{RunID: "wf-1", SessionID: "s1"},
		WorkflowControl{RunID: "wf-1", Action: WorkflowPause},
		WorkflowControl{RunID: "wf-1", Action: WorkflowSave, Scope: "user", SessionID: "s1"},
	} {
		b, err := MarshalOp(op)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalOp(b)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if !reflect.DeepEqual(got, op) {
			t.Errorf("round trip %s: got %+v", b, got)
		}
	}
	// Workflow ops are session-scoped.
	if op := ForSession(WorkflowControl{RunID: "r", Action: WorkflowStop}, "s9"); OpSession(op) != "s9" {
		t.Errorf("%+v", op)
	}
	if op := ForSession(ListWorkflows{}, "s9"); OpSession(op) != "s9" {
		t.Errorf("%+v", op)
	}
	if Unscoped(WorkflowUpdated{}) || Unscoped(WorkflowList{}) {
		t.Error("workflow events belong to a session")
	}
	// What a backend in another language sends: numbers as strings, a
	// missing agents list.
	e, err := UnmarshalEvent([]byte(`{"session_id":"s1","msg":{"type":"workflow_updated","run":{"id":"wf-3","name":"n","status":"paused","agents":"3","done":2}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if u := e.Msg.(WorkflowUpdated); u.Run.Agents != 3 || u.Run.Done != 2 || e.Session != "s1" {
		t.Errorf("%+v", u)
	}
}
