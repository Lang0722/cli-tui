package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Engine runs workflows and keeps their state. Its methods are safe for
// concurrent use.
type Engine struct {
	cfg Config

	mu         sync.Mutex
	runs       map[string]*run
	closed     bool
	projectDir string

	// Events are queued under the run's lock, so they are in the order
	// the state changed, and delivered by one goroutine with no lock
	// held, so OnEvent may call back into the Engine.
	evMu     sync.Mutex
	evCond   *sync.Cond
	evQueue  []Event
	evClosed bool
	evDone   chan struct{}
}

// run is one workflow run: its state and, while it is alive, the
// execution that advances it.
type run struct {
	mu     sync.Mutex
	st     RunState
	agents []*AgentState // of the current execution, by Seq-1
	script *Script       // nil for a run loaded from disk, until resumed
	dir    string
	exec   *execution    // non-nil until the execution has fully ended
	ended  chan struct{} // closed when exec ends; replaced on each launch
}

// Open creates an Engine and loads the runs already in cfg.Dir. A run
// that was running when its engine went away is loaded as paused: its
// journal is intact and Resume continues it.
func Open(cfg Config) (*Engine, error) {
	if cfg.Spawner == nil {
		return nil, errors.New("workflow: Config.Spawner is required")
	}
	if cfg.Dir == "" {
		return nil, errors.New("workflow: Config.Dir is required")
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = defaultMaxConcurrent
	}
	if cfg.MaxAgents <= 0 {
		cfg.MaxAgents = defaultMaxAgents
	}
	if cfg.MaxFanout <= 0 {
		cfg.MaxFanout = defaultMaxFanout
	}
	if cfg.SchemaAttempts <= 0 {
		cfg.SchemaAttempts = defaultSchemaAttempts
	}
	if cfg.StallRestarts <= 0 {
		cfg.StallRestarts = defaultStallRestarts
	}
	if cfg.LargeRun == 0 {
		cfg.LargeRun = defaultLargeRun
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, err
	}
	e := &Engine{cfg: cfg, runs: map[string]*run{}, projectDir: cfg.ProjectDir, evDone: make(chan struct{})}
	e.evCond = sync.NewCond(&e.evMu)
	entries, _ := os.ReadDir(cfg.Dir)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dir := filepath.Join(cfg.Dir, ent.Name())
		st, err := loadState(dir)
		if err != nil || st.ID != ent.Name() {
			continue
		}
		if st.Status == StatusRunning {
			st.Status = StatusPaused
			st.Running, st.Queued = 0, 0
			for i := range st.Phases {
				st.Phases[i].Running = 0
			}
			st.Logs = appendLog(st.Logs, "The engine went away while this run was running. Resume continues it from its finished agents.")
			saveState(dir, st)
		}
		ended := make(chan struct{})
		close(ended)
		e.runs[st.ID] = &run{st: st, dir: dir, ended: ended}
	}
	go e.dispatch()
	return e, nil
}

// StartRequest starts a run, or continues one.
type StartRequest struct {
	// Script is the script source. With ResumeFrom it replaces the run's
	// script (an edited script: calls it no longer makes are dropped, new
	// or changed ones run).
	Script string
	// Name runs a saved workflow instead (Script empty).
	Name string
	// Args is the JSON value the script sees as `args`.
	Args json.RawMessage
	// ResumeFrom continues that run from its journal instead of starting
	// a new one. Args and Owner, when given, replace the run's.
	ResumeFrom string
	// Owner tags the run with the conversation it belongs to (a session
	// id, say). The engine only stores it, in RunState.Owner.
	Owner string
}

// Start parses the script and starts the run in the background. Errors in
// the script's shape (syntax, meta) are returned here; everything later
// is reported through events and the run's state.
func (e *Engine) Start(req StartRequest) (RunState, error) {
	if req.ResumeFrom != "" {
		return e.relaunch(req.ResumeFrom, req.Script, req.Args, req.Owner, false)
	}
	src := req.Script
	if src == "" {
		if req.Name == "" {
			return RunState{}, errors.New("workflow: a script or the name of a saved workflow is required")
		}
		s, err := e.loadSaved(req.Name)
		if err != nil {
			return RunState{}, err
		}
		src = s
	}
	if len(req.Args) > 0 && !json.Valid(req.Args) {
		return RunState{}, errors.New("workflow: args must be JSON")
	}
	script, err := Parse(src)
	if err != nil {
		return RunState{}, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return RunState{}, ErrClosed
	}
	id := e.newIDLocked()
	dir := filepath.Join(e.cfg.Dir, id)
	now := e.cfg.Now()
	ended := make(chan struct{})
	close(ended)
	r := &run{dir: dir, script: script, ended: ended, st: RunState{
		ID: id, Name: script.Meta.Name, Description: script.Meta.Description,
		Owner: req.Owner, Args: req.Args, StartedAt: now, UpdatedAt: now,
		ScriptPath: filepath.Join(dir, scriptFile),
	}}
	e.runs[id] = r
	e.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err == nil {
		err = os.WriteFile(r.st.ScriptPath, []byte(src), 0o644)
	}
	if err != nil {
		e.mu.Lock()
		delete(e.runs, id)
		e.mu.Unlock()
		return RunState{}, err
	}
	return e.launch(r, false)
}

func (e *Engine) newIDLocked() string {
	for {
		var b [3]byte
		rand.Read(b[:])
		id := "wf-" + e.cfg.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
		if _, taken := e.runs[id]; !taken {
			return id
		}
	}
}

// Resume continues a paused, stopped or failed run: the script runs again
// from the top, finished agents answer from the journal, the rest run.
// Resuming a completed run replays it.
func (e *Engine) Resume(id string) (RunState, error) { return e.relaunch(id, "", nil, "", false) }

// Restart runs a run again from scratch, with the same script and args
// and an empty journal. A running run is stopped first.
func (e *Engine) Restart(id string) (RunState, error) {
	r := e.lookup(id)
	if r == nil {
		return RunState{}, ErrNoRun
	}
	r.mu.Lock()
	x, ended := r.exec, r.ended
	if x != nil {
		x.haltLocked(StatusStopped)
	}
	r.mu.Unlock()
	<-ended
	return e.relaunch(id, "", nil, "", true)
}

func (e *Engine) relaunch(id, src string, args json.RawMessage, owner string, fresh bool) (RunState, error) {
	r := e.lookup(id)
	if r == nil {
		return RunState{}, ErrNoRun
	}
	if len(args) > 0 && !json.Valid(args) {
		return RunState{}, errors.New("workflow: args must be JSON")
	}
	r.mu.Lock()
	if r.exec != nil {
		live := r.exec.haltTo == ""
		r.mu.Unlock()
		if live {
			return RunState{}, ErrRunning
		}
		return RunState{}, ErrStopping
	}
	path := filepath.Join(r.dir, scriptFile)
	if src == "" && r.script == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			r.mu.Unlock()
			return RunState{}, fmt.Errorf("workflow: the run's script is gone: %w", err)
		}
		src = string(data)
	}
	if src != "" {
		script, err := Parse(src)
		if err != nil {
			r.mu.Unlock()
			return RunState{}, err
		}
		if r.script == nil || r.script.Source != src {
			if err := writeFileAtomic(path, []byte(src)); err != nil {
				r.mu.Unlock()
				return RunState{}, err
			}
		}
		r.script = script
		r.st.Name, r.st.Description = script.Meta.Name, script.Meta.Description
	}
	if len(args) > 0 {
		r.st.Args = args
	}
	if owner != "" {
		r.st.Owner = owner
	}
	r.mu.Unlock()
	return e.launch(r, fresh)
}

// launch starts an execution of r.
func (e *Engine) launch(r *run, fresh bool) (RunState, error) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return RunState{}, ErrClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec != nil {
		return RunState{}, ErrRunning
	}
	if fresh {
		if err := rotateJournal(r.dir); err != nil {
			return RunState{}, err
		}
	}
	before, err := readJournal(r.dir)
	if err != nil {
		return RunState{}, err
	}
	j, err := openJournal(r.dir)
	if err != nil {
		return RunState{}, err
	}
	now := e.cfg.Now()
	st := &r.st
	st.Status, st.Error, st.Result = StatusRunning, "", nil
	st.Agents, st.Running, st.Queued, st.Done, st.Failed, st.Replayed, st.Tokens = 0, 0, 0, 0, 0, 0, 0
	st.Execution++
	st.Restarted = fresh && st.Execution > 1
	st.UpdatedAt, st.FinishedAt = now, time.Time{}
	if st.Execution == 1 {
		st.StartedAt = now
	}
	st.Phases = nil
	for _, p := range r.script.Meta.Phases {
		st.Phases = append(st.Phases, PhaseState{Title: p.Title, Detail: p.Detail})
	}
	r.agents = nil
	r.ended = make(chan struct{})
	r.exec = newExecution(e, r, before, j)
	saveState(r.dir, *st)
	e.emitLocked(r, EventRun, nil, "")
	go r.exec.run()
	return r.snapshotLocked(), nil
}

// Pause stops a running run and keeps what its agents finished: running
// agents are interrupted and start over on Resume.
func (e *Engine) Pause(id string) error { return e.halt(id, StatusPaused) }

// Stop cancels a running run. Its journal stays, so it can still be
// resumed. Stopping a paused run only marks it stopped.
func (e *Engine) Stop(id string) error { return e.halt(id, StatusStopped) }

func (e *Engine) halt(id string, to Status) error {
	r := e.lookup(id)
	if r == nil {
		return ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec == nil {
		if to == StatusStopped && r.st.Status == StatusPaused {
			r.st.Status, r.st.UpdatedAt = StatusStopped, e.cfg.Now()
			saveState(r.dir, r.st)
			e.emitLocked(r, EventRun, nil, "")
			return nil
		}
		return ErrNotRunning
	}
	r.exec.haltLocked(to)
	return nil
}

// Wait returns when the run's current execution has ended (completed,
// failed, paused or stopped), with its state.
func (e *Engine) Wait(ctx context.Context, id string) (RunState, error) {
	r := e.lookup(id)
	if r == nil {
		return RunState{}, ErrNoRun
	}
	r.mu.Lock()
	ended := r.ended
	r.mu.Unlock()
	select {
	case <-ended:
	case <-ctx.Done():
		return RunState{}, ctx.Err()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(), nil
}

// Run returns a run's state.
func (e *Engine) Run(id string) (RunState, bool) {
	r := e.lookup(id)
	if r == nil {
		return RunState{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(), true
}

// Runs lists every run, most recently started first.
func (e *Engine) Runs() []RunState {
	e.mu.Lock()
	rs := make([]*run, 0, len(e.runs))
	for _, r := range e.runs {
		rs = append(rs, r)
	}
	e.mu.Unlock()
	out := make([]RunState, 0, len(rs))
	for _, r := range rs {
		r.mu.Lock()
		out = append(out, r.snapshotLocked())
		r.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// Agents lists the agent() calls of a run's current execution, in call
// order.
func (e *Engine) Agents(id string) []AgentState {
	r := e.lookup(id)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]AgentState, len(r.agents))
	for i, a := range r.agents {
		out[i] = *a
	}
	return out
}

// Script returns the source of a run's script.
func (e *Engine) Script(id string) (string, error) {
	r := e.lookup(id)
	if r == nil {
		return "", ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.script != nil {
		return r.script.Source, nil
	}
	data, err := os.ReadFile(filepath.Join(r.dir, scriptFile))
	return string(data), err
}

// Forget removes a run that is not running, with its folder.
func (e *Engine) Forget(id string) error {
	r := e.lookup(id)
	if r == nil {
		return ErrNoRun
	}
	r.mu.Lock()
	if r.exec != nil {
		r.mu.Unlock()
		return ErrRunning
	}
	dir := r.dir
	r.mu.Unlock()
	e.mu.Lock()
	delete(e.runs, id)
	e.mu.Unlock()
	return os.RemoveAll(dir)
}

// Close pauses every running run, waits for their agents to return and
// delivers the remaining events. Paused runs can be resumed by the next
// Engine opened on the same Dir.
func (e *Engine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	rs := make([]*run, 0, len(e.runs))
	for _, r := range e.runs {
		rs = append(rs, r)
	}
	e.mu.Unlock()
	for _, r := range rs {
		r.mu.Lock()
		ended := r.ended
		if r.exec != nil {
			r.exec.haltLocked(StatusPaused)
		}
		r.mu.Unlock()
		<-ended
	}
	e.evMu.Lock()
	e.evClosed = true
	e.evCond.Broadcast()
	e.evMu.Unlock()
	<-e.evDone
}

func (e *Engine) lookup(id string) *run {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runs[id]
}

// snapshotLocked copies the state so the caller can keep it.
func (r *run) snapshotLocked() RunState {
	st := r.st
	st.Phases = append([]PhaseState(nil), r.st.Phases...)
	st.Logs = append([]string(nil), r.st.Logs...)
	return st
}

// emitLocked queues an event with the run's state as it is now. The
// caller holds r.mu.
func (e *Engine) emitLocked(r *run, kind EventKind, a *AgentState, msg string) {
	if e.cfg.OnEvent == nil {
		return
	}
	ev := Event{Kind: kind, Run: r.snapshotLocked(), Message: msg}
	if a != nil {
		c := *a
		ev.Agent = &c
	}
	e.evMu.Lock()
	if !e.evClosed {
		e.evQueue = append(e.evQueue, ev)
		e.evCond.Signal()
	}
	e.evMu.Unlock()
}

func (e *Engine) dispatch() {
	defer close(e.evDone)
	for {
		e.evMu.Lock()
		for len(e.evQueue) == 0 && !e.evClosed {
			e.evCond.Wait()
		}
		batch := e.evQueue
		e.evQueue = nil
		closed := e.evClosed
		e.evMu.Unlock()
		for _, ev := range batch {
			e.cfg.OnEvent(ev)
		}
		if closed && len(batch) == 0 {
			return
		}
	}
}

const (
	maxLogs    = 200
	maxLogLine = 2000
)

func appendLog(logs []string, line string) []string {
	if r := []rune(line); len(r) > maxLogLine {
		line = string(r[:maxLogLine]) + "…"
	}
	logs = append(logs, line)
	if len(logs) > maxLogs {
		logs = append([]string(nil), logs[len(logs)-maxLogs:]...)
	}
	return logs
}
