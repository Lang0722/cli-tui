// Package wfproto connects a workflow.Engine to the UI protocol: it turns
// the engine's state into protocol events and carries out the UI's
// workflow ops. A Go backend calls these few functions instead of writing
// the conversions itself; backend/mock is the example.
//
// The engine knows nothing of the protocol. This package is the only one
// that imports both.
package wfproto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"agenttui/backend/workflow"
	"agenttui/protocol"
)

// maxRuns is how many of a session's ended runs are listed. Runs that
// are going are always listed.
const maxRuns = 50

// Run converts a run's state.
func Run(st workflow.RunState) protocol.WorkflowRun {
	run := protocol.WorkflowRun{
		ID: st.ID, Name: st.Name, Description: st.Description, Status: string(st.Status), Halting: string(st.Halting), Error: st.Error,
		Result: cut(string(st.Result), 4000),
		Agents: st.Agents, Running: st.Running, Queued: st.Queued, Done: st.Done, Failed: st.Failed, Replayed: st.Replayed,
		Tokens: st.Tokens, Resumable: st.Resumable(), Execution: st.Execution, Restarted: st.Restarted, ScriptPath: st.ScriptPath,
		StartedAt: st.StartedAt, UpdatedAt: st.UpdatedAt, FinishedAt: st.FinishedAt,
	}
	for _, p := range st.Phases {
		run.Phases = append(run.Phases, protocol.WorkflowPhase{Title: p.Title, Detail: p.Detail, Agents: p.Agents, Running: p.Running, Done: p.Done, Failed: p.Failed})
	}
	return run
}

// Agent converts an agent row.
func Agent(a workflow.AgentState) protocol.WorkflowAgent {
	return protocol.WorkflowAgent{Seq: a.Seq, Label: a.Label, Phase: a.Phase, Status: string(a.Status), Replayed: a.Replayed, ThreadID: a.ThreadID, Error: a.Error}
}

// Updated converts a Batcher batch into the event for the UI.
//
// When its Transition is set the run's status changed: send it, and
// record Recorded(it) in the session's history, since the UI prints a
// transcript row for it and replays that row on resume. Otherwise it is
// progress: send it to whoever is attached and do not record it.
func Updated(batch workflow.Batch) protocol.WorkflowUpdated {
	upd := protocol.WorkflowUpdated{Run: Run(batch.Run), Transition: batch.Transition, Reset: batch.Reset, Logs: batch.Logs, Warning: strings.Join(batch.Warnings, "\n")}
	for _, a := range batch.Agents {
		upd.Agents = append(upd.Agents, Agent(a))
	}
	return upd
}

// Recorded is the copy of a transition to keep in the session's history
// and to replay later: the run as it was, without the agent rows, the
// reset and the log lines, which mean something only at the moment they
// are sent.
func Recorded(upd protocol.WorkflowUpdated) protocol.WorkflowUpdated {
	return protocol.WorkflowUpdated{Run: upd.Run, Transition: upd.Transition, Warning: upd.Warning}
}

// Runs are the runs owned by owner, most recently started first, for
// SessionConfigured.Workflows and WorkflowList.
func Runs(e *workflow.Engine, owner string) []protocol.WorkflowRun {
	var out []protocol.WorkflowRun
	ended := 0
	for _, st := range e.Runs() {
		if st.Owner != owner {
			continue
		}
		if !st.Status.Live() {
			if ended++; ended > maxRuns {
				continue
			}
		}
		out = append(out, Run(st))
	}
	return out
}

// Owns reports whether owner has runs: a harness that drops idle,
// unused sessions must keep one that does, or its runs can no longer be
// reached.
func Owns(e *workflow.Engine, owner string) bool {
	for _, st := range e.Runs() {
		if st.Owner == owner {
			return true
		}
	}
	return false
}

// Unreported are the runs of owner whose outcome the model has not been
// given, oldest first. Give each to the model (workflow.ResultText) when
// the conversation is free, then call Engine.MarkReported. Check when a
// run ends and when a session is loaded: an outcome that could not be
// delivered before the program closed is then delivered after the next
// start.
func Unreported(e *workflow.Engine, owner string) []workflow.RunState {
	var out []workflow.RunState
	for _, st := range e.Runs() {
		if st.Owner == owner && st.Unreported() {
			out = append([]workflow.RunState{st}, out...)
		}
	}
	return out
}

// List answers a ListWorkflows op from the session by.Owner. A run of
// another session is not shown, whatever RunID asks for.
//
// Send the answer in order with the updates: call List and send its
// result under the lock that orders the session's events.
func List(e *workflow.Engine, by workflow.Caller, op protocol.ListWorkflows) protocol.WorkflowList {
	list := protocol.WorkflowList{Runs: Runs(e, by.Owner)}
	for _, s := range e.Saved(by.ProjectDir) {
		list.Saved = append(list.Saved, protocol.SavedWorkflow{Name: s.Name, Description: s.Description, Scope: string(s.Scope), Path: s.Path, Error: s.Error})
	}
	if st, ok := e.Run(op.RunID); ok && op.RunID != "" && st.Owner == by.Owner {
		list.RunID = op.RunID
		for _, a := range e.Agents(op.RunID) {
			list.Agents = append(list.Agents, Agent(a))
		}
		list.Logs = st.Logs
	}
	return list
}

// Outcome says what a Control call did, beyond the events the engine
// sends by itself.
type Outcome struct {
	// Saved is the workflow a save wrote: tell the user where (a
	// BackgroundEvent naming Saved.Path) and advertise the slash commands
	// again (Commands).
	Saved *workflow.Saved
	// Relist says the lists changed (a save or a forget): send a fresh
	// WorkflowList.
	Relist bool
	// Forgot is the run a forget removed: call Batcher.Forget with it.
	Forgot string
}

// Control carries out a WorkflowControl op from the session by.Owner. The
// run's status change arrives as engine events; Outcome says what else
// to do. An error is for the user (send it as an Error event).
//
// A restart has to wait for the run's agents to stop, so it goes on in
// the background: a failure there is reported through late, which may be
// nil.
func Control(e *workflow.Engine, by workflow.Caller, op protocol.WorkflowControl, late func(error)) (Outcome, error) {
	var out Outcome
	st, ok := e.Run(op.RunID)
	if !ok || st.Owner != by.Owner {
		return out, Error(op.Action, workflow.ErrNoRun)
	}
	var err error
	switch op.Action {
	case protocol.WorkflowPause:
		err = e.Pause(op.RunID)
	case protocol.WorkflowStop:
		err = e.Stop(op.RunID)
	case protocol.WorkflowResume:
		_, err = e.Resume(op.RunID)
	case protocol.WorkflowRestart:
		go func() {
			if _, err := e.Restart(op.RunID); err != nil && late != nil {
				late(Error(op.Action, err))
			}
		}()
	case protocol.WorkflowSave:
		scope := workflow.ScopeUser
		if op.Scope == string(workflow.ScopeProject) {
			scope = workflow.ScopeProject
		}
		var s workflow.Saved
		if s, err = e.Save(op.RunID, scope, by.ProjectDir); err == nil {
			out.Saved, out.Relist = &s, true
		}
	case protocol.WorkflowForget:
		if err = e.Forget(op.RunID); err == nil {
			out.Forgot, out.Relist = op.RunID, true
		}
	default:
		err = fmt.Errorf("unknown action %q", op.Action)
	}
	if err != nil {
		return out, Error(op.Action, err)
	}
	return out, nil
}

// Error words a failed action for the user.
func Error(action string, err error) error {
	return errors.New("workflow " + action + ": " + strings.TrimPrefix(err.Error(), "workflow: "))
}

// Commands are the saved workflows as slash commands, to add to the
// backend's own in SlashCommands: the user's and those of projectDir. A
// file that cannot run is left out.
func Commands(e *workflow.Engine, projectDir string) []protocol.CommandInfo {
	var out []protocol.CommandInfo
	for _, s := range e.Saved(projectDir) {
		if s.Error != "" {
			continue
		}
		out = append(out, protocol.CommandInfo{Name: s.Name, Description: "(workflow) " + s.Description, AvailableDuringTask: true})
	}
	return out
}

// IsCommand reports whether name is a saved workflow that can run.
func IsCommand(e *workflow.Engine, projectDir, name string) bool {
	for _, s := range e.Saved(projectDir) {
		if s.Name == name && s.Error == "" {
			return true
		}
	}
	return false
}

// StartCommand runs the saved workflow name for the session by.Owner, as
// its slash command does. text is what the user typed after the name: it
// is the script's args, as JSON when it parses as JSON and as a string
// otherwise.
func StartCommand(e *workflow.Engine, by workflow.Caller, name, text string) (workflow.RunState, error) {
	return e.Start(workflow.StartRequest{Name: name, ProjectDir: by.ProjectDir, Args: Args(text), Owner: by.Owner})
}

// Args turns the text after a slash command into a script's args.
func Args(text string) json.RawMessage {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	raw, _ := json.Marshal(text)
	return raw
}

// cut shortens s to about max bytes, keeping its head and tail.
func cut(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head, tail := s[:max/2], s[len(s)-max/2:]
	head = strings.ToValidUTF8(head, "")
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	return head + fmt.Sprintf("\n… (%d bytes elided)\n", len(s)-len(head)-len(tail)) + tail
}
