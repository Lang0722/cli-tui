package wfproto

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agenttui/backend/workflow"
	"agenttui/protocol"
)

const src = `export const meta = { name: 'two-steps', description: 'Two agents', phases: ['One'] }
phase('One')
const a = await agent('first', { label: 'a' })
const b = await agent(args || 'second', { label: 'b' })
return a + b`

func engine(t *testing.T, hold chan struct{}) (*workflow.Engine, chan workflow.Batch) {
	t.Helper()
	dir := t.TempDir()
	batches := make(chan workflow.Batch, 256)
	batcher := workflow.NewBatcher(5*time.Millisecond, func(b workflow.Batch) { batches <- b })
	e, err := workflow.Open(workflow.Config{
		Dir: filepath.Join(dir, "runs"), UserDir: filepath.Join(dir, "user"), ProjectDir: filepath.Join(dir, "project"),
		OnEvent: batcher.Event,
		Spawner: workflow.SpawnerFunc(func(ctx context.Context, req workflow.AgentRequest) (workflow.AgentResult, error) {
			req.Started("thread-" + req.Label)
			if req.Label == "b" && hold != nil {
				select {
				case <-hold:
				case <-ctx.Done():
					return workflow.AgentResult{}, ctx.Err()
				}
			}
			return workflow.AgentResult{Text: req.Prompt, Tokens: 10}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e, batches
}

func wait(t *testing.T, e *workflow.Engine, id string) workflow.RunState {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := e.Wait(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestBridge(t *testing.T) {
	hold := make(chan struct{})
	e, batches := engine(t, hold)
	st, err := e.Start(workflow.StartRequest{Script: src, Owner: "s1"})
	if err != nil {
		t.Fatal(err)
	}

	// The first batch is the start: a transition, converted whole.
	first := <-batches
	upd := Updated(first)
	if !first.Transition || upd.Run.ID != st.ID || upd.Run.Name != "two-steps" || upd.Run.Status != protocol.WorkflowRunning ||
		upd.Run.Execution != 1 || len(upd.Run.Phases) != 1 || upd.Run.Phases[0].Title != "One" {
		t.Fatalf("first update %+v (transition %v)", upd, first.Transition)
	}

	// Another session sees nothing of it and cannot touch it.
	if runs := Runs(e, "s2"); len(runs) != 0 {
		t.Fatalf("s2 sees %+v", runs)
	}
	if l := List(e, workflow.Caller{Owner: "s2"}, protocol.ListWorkflows{RunID: st.ID}); len(l.Runs) != 0 || l.RunID != "" || len(l.Agents) != 0 {
		t.Fatalf("s2 lists %+v", l)
	}
	for _, action := range []string{protocol.WorkflowPause, protocol.WorkflowStop, protocol.WorkflowRestart, protocol.WorkflowSave, protocol.WorkflowForget} {
		if _, err := Control(e, workflow.Caller{Owner: "s2"}, protocol.WorkflowControl{RunID: st.ID, Action: action}, nil); err == nil || !strings.Contains(err.Error(), "workflow "+action+": ") {
			t.Fatalf("s2 %s: %v", action, err)
		}
	}
	if got, _ := e.Run(st.ID); got.Status != workflow.StatusRunning {
		t.Fatalf("another session changed the run: %s", got.Status)
	}

	// Its own session: the run with its agents, their threads included.
	deadline := time.Now().Add(5 * time.Second)
	var list protocol.WorkflowList
	for {
		list = List(e, workflow.Caller{Owner: "s1"}, protocol.ListWorkflows{RunID: st.ID})
		if len(list.Agents) == 2 && list.Agents[1].ThreadID != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(list.Runs) != 1 || list.RunID != st.ID || len(list.Agents) != 2 || list.Agents[0].Status != protocol.WorkflowAgentDone ||
		list.Agents[0].ThreadID != "thread-a" || list.Agents[1].Status != protocol.WorkflowAgentRunning {
		t.Fatalf("list %+v", list)
	}

	// Pause, then actions that do not apply.
	if _, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st.ID, Action: protocol.WorkflowPause}, nil); err != nil {
		t.Fatal(err)
	}
	if got := wait(t, e, st.ID); got.Status != workflow.StatusPaused {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st.ID, Action: protocol.WorkflowPause}, nil); err == nil {
		t.Fatal("pausing a paused run: no error")
	}
	if _, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st.ID, Action: "explode"}, nil); err == nil || !strings.Contains(err.Error(), `unknown action "explode"`) {
		t.Fatalf("%v", err)
	}

	// Save: the workflow is a slash command now.
	out, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st.ID, Action: protocol.WorkflowSave, Scope: "project"}, nil)
	if err != nil || out.Saved == nil || out.Saved.Name != "two-steps" || out.Saved.Scope != workflow.ScopeProject || !out.Relist {
		t.Fatalf("save: %+v %v", out, err)
	}
	if cmds := Commands(e, ""); len(cmds) != 1 || cmds[0].Name != "two-steps" || !cmds[0].AvailableDuringTask || !IsCommand(e, "", "two-steps") || IsCommand(e, "", "nope") {
		t.Fatalf("commands %+v", cmds)
	}

	// Resume finishes it; the result is in the converted run.
	close(hold)
	if _, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st.ID, Action: protocol.WorkflowResume}, nil); err != nil {
		t.Fatal(err)
	}
	done := Run(wait(t, e, st.ID))
	if done.Status != protocol.WorkflowCompleted || done.Result != `"firstsecond"` || done.Replayed != 1 || done.Execution != 2 || done.Resumable || done.Tokens != 20 { // reused agents count in the total
		t.Fatalf("done %+v", done)
	}

	// Its outcome is owed to the model until the harness says it was given.
	if un := Unreported(e, "s1"); len(un) != 1 || un[0].ID != st.ID || len(Unreported(e, "s2")) != 0 || !Owns(e, "s1") || Owns(e, "s2") {
		t.Fatalf("unreported %+v", un)
	}
	if err := e.MarkReported(st.ID); err != nil || len(Unreported(e, "s1")) != 0 {
		t.Fatalf("still unreported: %v", err)
	}
	// What is kept in the history is the transition alone.
	rec := Recorded(protocol.WorkflowUpdated{Run: done, Transition: true, Reset: true, Agents: []protocol.WorkflowAgent{{Seq: 1}}, Logs: []string{"x"}})
	if !rec.Transition || rec.Reset || rec.Agents != nil || rec.Logs != nil || rec.Run.ID != st.ID {
		t.Fatalf("recorded %+v", rec)
	}

	// The saved command, with its args.
	st2, err := StartCommand(e, workflow.Caller{Owner: "s1"}, "two-steps", "  other  ")
	if err != nil {
		t.Fatal(err)
	}
	if got := Run(wait(t, e, st2.ID)); got.Result != `"firstother"` {
		t.Fatalf("command result %s", got.Result)
	}
	if runs := Runs(e, "s1"); len(runs) != 2 || runs[0].ID != st2.ID {
		t.Fatalf("runs %+v", runs)
	}

	// Restart goes on in the background; forget removes the run.
	late := make(chan error, 1)
	if _, err := Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st2.ID, Action: protocol.WorkflowRestart}, func(err error) { late <- err }); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if got, _ := e.Run(st2.ID); got.Execution == 2 && got.Status == workflow.StatusCompleted {
			if !Run(got).Restarted {
				t.Fatal("not marked restarted")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the restart did not run")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-late:
		t.Fatalf("restart: %v", err)
	default:
	}
	out, err = Control(e, workflow.Caller{Owner: "s1"}, protocol.WorkflowControl{RunID: st2.ID, Action: protocol.WorkflowForget}, nil)
	if err != nil || out.Forgot != st2.ID || !out.Relist || len(Runs(e, "s1")) != 1 {
		t.Fatalf("forget: %+v %v", out, err)
	}
}

func TestArgs(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "   ": "", `{"n": 3}`: `{"n": 3}`, "[1,2]": "[1,2]", "42": "42", "true": "true",
		"src/routes": `"src/routes"`, `say "hi"`: `"say \"hi\""`, "{broken": `"{broken"`,
	} {
		if got := string(Args(in)); got != want {
			t.Errorf("Args(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestCutKeepsValidText(t *testing.T) {
	long := strings.Repeat("日本語", 3000)
	got := cut(long, 4000)
	if len(got) > 4100 || !strings.Contains(got, "bytes elided") || strings.ToValidUTF8(got, "") != got {
		t.Fatalf("cut: %d bytes, valid %v", len(got), strings.ToValidUTF8(got, "") == got)
	}
}
