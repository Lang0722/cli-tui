package protocol

import "time"

// Dynamic workflows (Claude Code's /workflows): the model writes a script
// that orchestrates many subagents, and the backend runs it in the
// background while the conversation stays usable. The UI shows progress
// (a footer line, rows in the transcript when a run starts and ends, and
// the /workflows view) and sends pause, resume, stop, restart and save.
//
// The script runtime lives in the backend (package backend/workflow is
// one, ready to import). Each agent a run starts is an ordinary subagent
// thread: announce it with ThreadStarted (a Path, so it is parent-owned)
// and tag its events with the thread id. The UI then lets the user open
// an agent's transcript from its row.
//
//   - WorkflowUpdated belongs to the session that started the run
//     (Event.Session). Send one with Transition set when a run's status
//     changes (it starts, is paused, resumed, stopped, completes or
//     fails): the UI writes a row in the transcript for exactly these, so
//     record them in the session's history too, without Agents, Reset
//     and Logs. Between status changes, send one whenever phases, counts
//     or agents change. Agents carries the rows that changed since the
//     previous update, so a run with hundreds of agents stays cheap:
//     batch a few updates a second.
//   - SessionConfigured.Workflows lists the session's runs as they are
//     when the UI attaches. Agents are not in it: the UI asks for a run's
//     rows (ListWorkflows with RunID) when the user opens the run.
//   - ListWorkflows asks for the session's runs, old ones included, and
//     for the saved workflows. Reply with WorkflowList, in order with the
//     updates: take the list and send it under the lock that orders the
//     session's events, so that it never says less than an update sent
//     before it.
//   - Saved workflows are slash commands: advertise each with
//     SlashCommands, and run it when its SlashCommand op arrives (Args is
//     the text after the name; pass it to the script as its args).

// Workflow run statuses.
const (
	WorkflowRunning   = "running"
	WorkflowPaused    = "paused"    // stopped on request; finished agents are kept
	WorkflowStopped   = "stopped"   // cancelled; can still be resumed
	WorkflowCompleted = "completed" // the script returned
	WorkflowFailed    = "failed"    // the script threw, or a limit was hit
)

// Workflow agent statuses.
const (
	WorkflowAgentQueued      = "queued"      // waiting for a free slot
	WorkflowAgentRunning     = "running"     //
	WorkflowAgentWaiting     = "waiting"     // waiting out a usage limit
	WorkflowAgentDone        = "done"        //
	WorkflowAgentFailed      = "failed"      //
	WorkflowAgentInterrupted = "interrupted" // the run was paused or stopped
)

// WorkflowRun is the state of one run.
type WorkflowRun struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"` // one of the Workflow run statuses
	// Halting is set while a running run is being paused or stopped (its
	// agents are still returning): the status it is about to have.
	Halting string `json:"halting,omitempty"`
	// Error says why a failed run failed.
	Error string `json:"error,omitempty"`
	// Result is the script's return value (JSON text), once completed.
	// Long results may be cut: it is for display. The model gets the
	// result from the backend, not from here.
	Result string `json:"result,omitempty"`

	Phases []WorkflowPhase `json:"phases,omitempty"`
	// Agent counts. Done includes Replayed, the agents whose results a
	// resumed run took from its journal without running them again.
	Agents   int   `json:"agents"`
	Running  int   `json:"running,omitempty"`
	Queued   int   `json:"queued,omitempty"`
	Done     int   `json:"done,omitempty"`
	Failed   int   `json:"failed,omitempty"`
	Replayed int   `json:"replayed,omitempty"`
	Tokens   int64 `json:"tokens,omitempty"`

	// Resumable says that WorkflowResume can continue the run from its
	// finished agents.
	Resumable bool `json:"resumable,omitempty"`
	// Execution counts starts of the run: 1, then +1 per resume or
	// restart.
	Execution int `json:"execution,omitempty"`
	// Restarted says that the current start began from scratch (a restart)
	// and not from the finished agents of an earlier one (a resume).
	Restarted bool `json:"restarted,omitempty"`
	// ScriptPath is where the run's script is kept, for the user to read
	// or edit.
	ScriptPath string    `json:"script_path,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	UpdatedAt  time.Time `json:"updated_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// WorkflowPhase is one phase of a run with its agent counts.
type WorkflowPhase struct {
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	Agents  int    `json:"agents"`
	Running int    `json:"running,omitempty"`
	Done    int    `json:"done,omitempty"`
	Failed  int    `json:"failed,omitempty"`
}

// WorkflowAgent is one agent of a run. Seq numbers the run's agents from
// 1 in the order the script started them and identifies the row.
type WorkflowAgent struct {
	Seq    int    `json:"seq"`
	Label  string `json:"label"`
	Phase  string `json:"phase,omitempty"`
	Status string `json:"status"` // one of the Workflow agent statuses
	// Replayed marks a result taken from the run's journal.
	Replayed bool `json:"replayed,omitempty"`
	// ThreadID is the agent's subagent thread, when it has one.
	ThreadID string `json:"thread_id,omitempty"`
	Error    string `json:"error,omitempty"`
}

// WorkflowUpdated reports a run.
type WorkflowUpdated struct {
	Run WorkflowRun `json:"run"`
	// Transition says that the run's status changed with this update (it
	// started, was paused, resumed, stopped, completed or failed): the UI
	// writes a transcript row for it. These are the updates to record in
	// the session's history.
	Transition bool `json:"transition,omitempty"`
	// Agents are the rows that changed. Reset says that the run's agent
	// list starts over with Agents (a resume or a restart runs the script
	// again from the top), so rows not in it are gone.
	Agents []WorkflowAgent `json:"agents,omitempty"`
	Reset  bool            `json:"reset,omitempty"`
	// Logs are new lines from the script's log() and from the runtime.
	Logs []string `json:"logs,omitempty"`
	// Warning is a notice the user should see in the transcript, such as
	// a run that has grown large.
	Warning string `json:"warning,omitempty"`
}

// ListWorkflows asks for the session's runs and the saved workflows. With
// RunID it also asks for all the agents and the recent logs of that run,
// which must belong to the session.
type ListWorkflows struct {
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// WorkflowList answers ListWorkflows: all of the session's runs, most
// recently started first, whether or not the op named one. A run the UI
// knows as ended and that is not listed has been forgotten.
type WorkflowList struct {
	Runs  []WorkflowRun   `json:"runs"`
	Saved []SavedWorkflow `json:"saved,omitempty"`
	// For a ListWorkflows naming a run: its id, agents and recent logs.
	RunID  string          `json:"run_id,omitempty"`
	Agents []WorkflowAgent `json:"agents,omitempty"`
	Logs   []string        `json:"logs,omitempty"`
}

// SavedWorkflow is a script saved to run again as /name.
type SavedWorkflow struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Scope is "project" (kept with the repository) or "user".
	Scope string `json:"scope"`
	Path  string `json:"path,omitempty"`
	// Error says why the file cannot run.
	Error string `json:"error,omitempty"`
}

// Workflow control actions.
const (
	WorkflowPause   = "pause"   // interrupt running agents, keep finished ones
	WorkflowResume  = "resume"  // continue from the finished agents
	WorkflowStop    = "stop"    // cancel the run
	WorkflowRestart = "restart" // run again from scratch
	WorkflowSave    = "save"    // save the run's script (Scope) as /name
	WorkflowForget  = "forget"  // drop an ended run from the list
)

// WorkflowControl acts on a run. The backend answers with a
// WorkflowUpdated for the run (or a BackgroundEvent for save, naming the
// file), or with an Error when the action does not apply.
type WorkflowControl struct {
	RunID  string `json:"run_id"`
	Action string `json:"action"` // one of the Workflow control actions
	// Scope is where WorkflowSave writes: "project" or "user".
	Scope     string `json:"scope,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

func (WorkflowUpdated) eventType() string { return "workflow_updated" }
func (WorkflowList) eventType() string    { return "workflow_list" }
func (ListWorkflows) opType() string      { return "list_workflows" }
func (WorkflowControl) opType() string    { return "workflow_control" }
