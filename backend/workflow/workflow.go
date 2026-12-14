// Package workflow runs dynamic workflows: a JavaScript script, written by
// the model at run time, that orchestrates many subagents (the design of
// Claude Code's dynamic workflows).
//
// The package is independent of the TUI and of the wire protocol. It needs
// one thing from the harness, a Spawner that runs a subagent and returns
// its result, and it reports progress through Config.OnEvent. Everything
// else lives here: the script runtime (goja, in process), the script API
// (agent, parallel, pipeline, phase, log, args), limits, the per-run
// journal that makes pause and resume work, and saved workflows.
//
//	eng, _ := workflow.Open(workflow.Config{Spawner: mySpawner, Dir: dir})
//	run, err := eng.Start(workflow.StartRequest{Script: src})
//	final, _ := eng.Wait(ctx, run.ID)
//
// A script has no file, network, shell or module access. Only the agents
// it spawns do real work, through the harness, under the harness's own
// permission checks. This is capability omission, not a security sandbox:
// a hostile script can still use memory and CPU until it is stopped.
package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Spawner runs one subagent to completion. The harness implements it.
//
// Spawn must return soon after ctx is cancelled (a pause, a stop, a
// timeout or a stalled agent): the engine waits for it, and so do Pause,
// Close and the next Resume. What it returns then is thrown away, error
// or not, so a half-written answer does no harm.
//
// Spawn is called from many goroutines at once, up to
// Config.MaxConcurrent per run.
type Spawner interface {
	Spawn(ctx context.Context, req AgentRequest) (AgentResult, error)
}

// SpawnerFunc adapts a function to Spawner.
type SpawnerFunc func(ctx context.Context, req AgentRequest) (AgentResult, error)

func (f SpawnerFunc) Spawn(ctx context.Context, req AgentRequest) (AgentResult, error) {
	return f(ctx, req)
}

// AgentRequest is one agent() call of a script.
type AgentRequest struct {
	RunID    string // the run that asks
	Workflow string // its meta.name
	Seq      int    // 1-based call number within this execution of the run
	Label    string // short name for progress rows
	Phase    string // the phase the call belongs to ("" before any phase())
	Prompt   string
	// Schema is a JSON Schema the agent's output must satisfy, or nil for
	// plain text. With a schema the harness should make the agent answer
	// in JSON and return it in AgentResult.Output; the engine validates it
	// and asks again (Attempt, Feedback) when it does not fit.
	Schema json.RawMessage
	// Options are the agent() options the engine does not interpret
	// (model, cwd, tools, …), passed through for the harness.
	Options map[string]any
	// Attempt counts spawns of this call, from 1. Feedback says what was
	// wrong with the previous attempt's output.
	Attempt  int
	Feedback string
	// Started tells the engine which thread runs this agent, so a UI can
	// link the progress row to the agent's transcript. Optional.
	Started func(threadID string)
	// Heartbeat reports that the agent is making progress (a model
	// delta, a tool call starting or ending). The engine restarts an
	// agent that stays silent longer than its stall timeout. A harness
	// that never calls Heartbeat gets no stall detection: the engine
	// starts watching once any agent has called it.
	Heartbeat func()
}

// Instructions is the whole prompt for an agent that can only answer in
// text: Prompt, then, when the call has a Schema, how to answer (one JSON
// value that fits it) and what was wrong with the previous attempt. The
// engine finds the JSON in AgentResult.Text and validates it.
//
// A harness with a stricter way to get structured output, such as a final
// tool call whose input schema is Schema, should use Prompt, Schema and
// Feedback directly and return the value in AgentResult.Output.
func (r AgentRequest) Instructions() string {
	if len(r.Schema) == 0 {
		return r.Prompt
	}
	var b strings.Builder
	b.WriteString(r.Prompt)
	b.WriteString("\n\nWhen you are done, end with your answer as a single JSON value that matches this JSON Schema, and nothing after it:\n")
	b.Write(r.Schema)
	if r.Feedback != "" {
		b.WriteString("\n\nYour previous answer was not accepted: ")
		b.WriteString(r.Feedback)
	}
	return b.String()
}

// AgentResult is what an agent produced.
type AgentResult struct {
	// Text is the agent's final message.
	Text string
	// Output is the structured answer when the request had a Schema. When
	// it is empty the engine looks for JSON in Text.
	Output json.RawMessage
	// Tokens the agent used, for the run's total. Optional.
	Tokens int64
}

// RateLimitError is returned by a Spawner that hit a usage limit. The
// engine waits RetryAfter (30s when zero) and spawns the agent again,
// without counting a failure, for as long as the limit lasts: a harness
// that wants to give up returns another error.
type RateLimitError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("usage limit reached, retry in %s", e.RetryAfter)
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// Config configures an Engine. Zero limits mean the defaults.
type Config struct {
	Spawner Spawner
	// Dir holds one folder per run (script, state, journal). Required.
	Dir string
	// ProjectDir and UserDir hold saved workflows (<name>.js); a project
	// workflow wins over a user one of the same name. Either may be "".
	// ProjectDir is the default: a harness whose conversations work in
	// different directories names the folder per call (Caller.ProjectDir,
	// StartRequest.ProjectDir).
	ProjectDir string
	UserDir    string
	// Reserved are names a saved workflow may not have, because /name
	// already means something: the harness's own slash commands and the
	// UI's.
	Reserved []string

	MaxConcurrent  int // agents running at once per run (16)
	MaxAgents      int // agent() calls per execution (1000)
	MaxFanout      int // items per parallel()/pipeline() call (4096)
	SchemaAttempts int // spawns per call until its output fits the schema (5)

	// StallTimeout restarts an agent that sent no Heartbeat for this long
	// (0: never). A call's stallMs option overrides it.
	StallTimeout  time.Duration
	StallRestarts int // restarts per call before it fails (2)
	// AgentTimeout fails an agent that runs longer than this (0: no
	// limit). A call's timeoutMs option overrides it.
	AgentTimeout time.Duration
	// LargeRun is the number of agents after which a run sends one
	// warning event (25; negative: never).
	LargeRun int

	// OnEvent receives progress, in order, from one goroutine. It may
	// call the Engine.
	OnEvent func(Event)
	// Now is the clock (time.Now).
	Now func() time.Time
}

const (
	defaultMaxConcurrent  = 16
	defaultMaxAgents      = 1000
	defaultMaxFanout      = 4096
	defaultSchemaAttempts = 5
	defaultStallRestarts  = 2
	defaultLargeRun       = 25
)

// Caller says on whose behalf a call is made.
type Caller struct {
	// Owner is the conversation (a session id, say): it owns the runs it
	// starts, and may continue only its own.
	Owner string
	// ProjectDir is that conversation's folder of project workflows ("":
	// Config.ProjectDir).
	ProjectDir string
}

// Status is the state of a run.
type Status string

const (
	StatusRunning   Status = "running"
	StatusPaused    Status = "paused"    // stopped on request, finished agents kept
	StatusStopped   Status = "stopped"   // cancelled; can still be resumed
	StatusCompleted Status = "completed" // the script returned
	StatusFailed    Status = "failed"    // the script threw or a limit was hit
)

// Live reports whether a run in this state has agents or a script
// running.
func (s Status) Live() bool { return s == StatusRunning }

// AgentStatus is the state of one agent() call.
type AgentStatus string

const (
	AgentQueued      AgentStatus = "queued"      // waiting for a free slot
	AgentRunning     AgentStatus = "running"     //
	AgentWaiting     AgentStatus = "waiting"     // waiting out a usage limit
	AgentDone        AgentStatus = "done"        //
	AgentFailed      AgentStatus = "failed"      // agent() resolved to null
	AgentInterrupted AgentStatus = "interrupted" // the run was paused or stopped
)

// RunState is a snapshot of a run.
type RunState struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Status      Status `json:"status"`
	// Halting is set while a running run is being paused or stopped: the
	// status it will have once its agents have returned.
	Halting Status `json:"halting,omitempty"`
	// Owner is the StartRequest's Owner: the conversation the run
	// belongs to, in whatever form the harness names one.
	Owner string `json:"owner,omitempty"`
	// Error says why a run failed.
	Error string `json:"error,omitempty"`
	// Result is the script's return value as JSON, once completed.
	Result json.RawMessage `json:"result,omitempty"`
	// Reported is set by the harness (MarkReported) once the model has
	// been given the outcome of this execution. It is stored with the
	// run, so an outcome that was not delivered before the program closed
	// can be delivered after the next start (Unreported).
	Reported bool            `json:"reported,omitempty"`
	Args     json.RawMessage `json:"args,omitempty"`

	Phases []PhaseState `json:"phases,omitempty"`
	// Agent counts of the current execution.
	Agents   int   `json:"agents"`             // agent() calls so far
	Running  int   `json:"running,omitempty"`  // running or waiting
	Queued   int   `json:"queued,omitempty"`   //
	Done     int   `json:"done,omitempty"`     // finished, replayed ones included
	Failed   int   `json:"failed,omitempty"`   //
	Replayed int   `json:"replayed,omitempty"` // answered from the journal
	Tokens   int64 `json:"tokens,omitempty"`

	// Execution counts starts of this run: 1, then +1 for each resume or
	// restart.
	Execution int `json:"execution"`
	// Restarted says that the current execution began with an empty
	// journal after an earlier one (Restart), not from its finished agents.
	Restarted  bool      `json:"restarted,omitempty"`
	ScriptPath string    `json:"script_path,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// Logs are the last log() lines and engine notices.
	Logs []string `json:"logs,omitempty"`
}

// Unreported reports whether the run has an outcome the model has not
// been given: it completed or failed, and MarkReported was not called.
func (r RunState) Unreported() bool {
	return !r.Reported && (r.Status == StatusCompleted || r.Status == StatusFailed)
}

// Resumable reports whether Resume can continue the run from its journal.
func (r RunState) Resumable() bool {
	return r.Status == StatusPaused || r.Status == StatusStopped || r.Status == StatusFailed
}

// PhaseState is one phase of a run with its agent counts.
type PhaseState struct {
	Title   string `json:"title"`
	Detail  string `json:"detail,omitempty"`
	Agents  int    `json:"agents"`
	Running int    `json:"running,omitempty"`
	Done    int    `json:"done,omitempty"`
	Failed  int    `json:"failed,omitempty"`
}

// AgentState is a snapshot of one agent() call.
type AgentState struct {
	Seq    int         `json:"seq"`
	Label  string      `json:"label"`
	Phase  string      `json:"phase,omitempty"`
	Status AgentStatus `json:"status"`
	// Replayed marks a result taken from the journal of an earlier
	// execution: no agent ran for it this time.
	Replayed bool `json:"replayed,omitempty"`
	// ThreadID is the thread the harness runs the agent on, if it said.
	ThreadID string `json:"thread_id,omitempty"`
	// Prompt is the start of the prompt.
	Prompt     string    `json:"prompt,omitempty"`
	Error      string    `json:"error,omitempty"`
	Attempt    int       `json:"attempt,omitempty"`
	Tokens     int64     `json:"tokens,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// EventKind says what an Event is about.
type EventKind string

const (
	// EventRun: the run's status, phases or counts changed.
	EventRun EventKind = "run"
	// EventAgent: Agent changed (Run carries the counts after it).
	EventAgent EventKind = "agent"
	// EventLog: the script called log(), or the engine has a notice.
	EventLog EventKind = "log"
	// EventWarning: something the user should see, such as a large run.
	EventWarning EventKind = "warning"
)

// Event is one progress report.
type Event struct {
	Kind    EventKind
	Run     RunState
	Agent   *AgentState
	Message string
}

// Errors returned by the Engine.
var (
	ErrNoRun      = errors.New("workflow: no such run")
	ErrNotRunning = errors.New("workflow: the run is not running")
	ErrRunning    = errors.New("workflow: the run is still running")
	ErrStopping   = errors.New("workflow: agents of the stopped run are still alive, try again in a moment")
	ErrElsewhere  = errors.New("workflow: the run is running in another process, which controls it")
	ErrNoSaved    = errors.New("workflow: no saved workflow of that name")
	ErrClosed     = errors.New("workflow: the engine is closed")
)
