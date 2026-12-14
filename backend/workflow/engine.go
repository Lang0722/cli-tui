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
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlclark/regexp2/v2"
)

// Engine runs workflows and keeps their state. Its methods are safe for
// concurrent use.
//
// Several engines may share one Dir, in one process or in several (the
// app open in two terminals). A run is executed by one engine at a time:
// the others see it as running and cannot control it until it ends.
type Engine struct {
	cfg Config

	mu     sync.Mutex
	runs   map[string]*run
	closed bool

	// Events are queued under the run's lock, so they are in the order
	// the state changed, and delivered by one goroutine with no lock
	// held, so OnEvent may call back into the Engine.
	evMu     sync.Mutex
	evCond   *sync.Cond
	evQueue  []Event
	evClosed bool
	evDone   chan struct{}
	evGoid   atomic.Int64 // the goroutine that calls OnEvent

	// beats is set once the harness has called a Heartbeat: only then
	// does an agent's silence mean a stall.
	beats atomic.Bool
}

// run is one workflow run: its state and, while it is alive, the
// execution that advances it.
//
// Lock order: run.mu, then Engine.mu. Nothing takes them the other way.
type run struct {
	mu     sync.Mutex
	st     RunState
	agents []*AgentState // of the current execution, by Seq-1
	rows   bool          // agents is filled (false: not read from the journal yet)
	script *Script       // as last parsed; nil until the run is launched here
	dir    string
	exec   *execution    // non-nil until the execution has fully ended
	ended  chan struct{} // closed when exec ends; replaced on each launch
	lock   *os.File      // held while exec is alive: see lockRun
	gone   bool          // forgotten
	stamp  fileStamp     // run.json as this engine last read or wrote it
}

// fileStamp tells whether a file changed since it was last looked at.
type fileStamp struct {
	mod  time.Time
	size int64
}

func stampOf(dir string) (fileStamp, bool) {
	info, err := os.Stat(filepath.Join(dir, stateFile))
	if err != nil {
		return fileStamp{}, false
	}
	return fileStamp{info.ModTime(), info.Size()}, true
}

// saveLocked writes run.json.
func (r *run) saveLocked() error {
	err := saveState(r.dir, r.st)
	r.stamp, _ = stampOf(r.dir)
	return err
}

// regexTimeout bounds one regular expression match in a script. goja runs
// expressions with lookarounds or backreferences on regexp2, which
// backtracks: a careless pattern would otherwise spin where neither Stop
// nor Pause can reach it. The script sees a RangeError.
const regexTimeout = 2 * time.Second

func init() {
	// A process-wide setting of regexp2, left alone when the program has
	// already chosen one.
	if regexp2.DefaultMatchTimeout > time.Hour {
		regexp2.DefaultMatchTimeout = regexTimeout
	}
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
	e := &Engine{cfg: cfg, runs: map[string]*run{}, evDone: make(chan struct{})}
	e.evCond = sync.NewCond(&e.evMu)
	e.scan()
	go e.dispatch()
	return e, nil
}

// scan loads the runs in Dir that this engine does not know: all of them
// at Open, later the ones another engine started there.
func (e *Engine) scan() {
	entries, _ := os.ReadDir(e.cfg.Dir)
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		e.mu.Lock()
		_, known := e.runs[id]
		e.mu.Unlock()
		if known {
			continue
		}
		dir := filepath.Join(e.cfg.Dir, id)
		st, err := loadState(dir)
		if err != nil || st.ID != id {
			continue
		}
		ended := make(chan struct{})
		close(ended)
		st.ScriptPath = filepath.Join(dir, scriptFile) // Dir may have moved
		r := &run{st: st, dir: dir, ended: ended}
		r.stamp, _ = stampOf(dir)
		r.mu.Lock()
		e.adoptLocked(r)
		r.mu.Unlock()
		e.mu.Lock()
		if _, known := e.runs[id]; !known && !e.closed {
			e.runs[id] = r
		}
		e.mu.Unlock()
	}
}

// adoptLocked settles a run that its state file calls running while no
// execution of this engine runs it: either another engine does, and it
// stays as it is, or its engine went away, and it becomes paused.
func (e *Engine) adoptLocked(r *run) {
	if r.exec != nil || r.st.Status != StatusRunning {
		return
	}
	lock, err := lockRun(r.dir)
	if err != nil {
		return // held: it runs elsewhere
	}
	defer lock.Close()
	// Nobody may have changed it between the read and the lock.
	if st, err := loadState(r.dir); err == nil && st.ID == r.st.ID {
		st.ScriptPath = r.st.ScriptPath
		r.st = st
		if st.Status != StatusRunning {
			r.stamp, _ = stampOf(r.dir)
			return
		}
	}
	st := &r.st
	// The state file is written when the status changes: its counts are
	// from the start of the execution. The journal has the rest.
	if jd, err := readJournal(r.dir); err == nil && jd.exec == st.Execution {
		recount(st, jd.rows)
		r.agents, r.rows = jd.rows, true
	}
	st.Status, st.Halting = StatusPaused, ""
	st.Running, st.Queued = 0, 0
	for i := range st.Phases {
		st.Phases[i].Running = 0
	}
	st.Logs = appendLog(st.Logs, "The engine went away while this run was running. Resume continues it from its finished agents.")
	r.saveLocked()
}

// recount sets a run's counts from the agent rows of its execution.
func recount(st *RunState, rows []*AgentState) {
	st.Agents, st.Running, st.Queued, st.Done, st.Failed, st.Replayed, st.Tokens = len(rows), 0, 0, 0, 0, 0, 0
	for i := range st.Phases {
		p := &st.Phases[i]
		p.Agents, p.Running, p.Done, p.Failed = 0, 0, 0, 0
	}
	phase := func(title string) *PhaseState {
		for i := range st.Phases {
			if st.Phases[i].Title == title {
				return &st.Phases[i]
			}
		}
		st.Phases = append(st.Phases, PhaseState{Title: title})
		return &st.Phases[len(st.Phases)-1]
	}
	for _, a := range rows {
		st.Tokens += a.Tokens
		var p *PhaseState
		if a.Phase != "" {
			p = phase(a.Phase)
			p.Agents++
		}
		switch a.Status {
		case AgentDone:
			st.Done++
			if a.Replayed {
				st.Replayed++
			}
			if p != nil {
				p.Done++
			}
		case AgentFailed:
			st.Failed++
			if p != nil {
				p.Failed++
			}
		}
	}
}

// syncLocked brings a run that is not executing here up to date with its
// folder, which another engine may have changed. It reports false when
// the run is gone.
func (e *Engine) syncLocked(r *run) bool {
	if r.gone {
		return false
	}
	if r.exec != nil || r.stamp == (fileStamp{}) {
		return true
	}
	now, ok := stampOf(r.dir)
	if !ok {
		r.gone = true // forgotten by another engine
		return false
	}
	if now != r.stamp {
		if st, err := loadState(r.dir); err == nil && st.ID == r.st.ID {
			st.ScriptPath = r.st.ScriptPath
			r.st, r.stamp = st, now
			r.agents, r.rows = nil, false
		}
	}
	e.adoptLocked(r)
	return true
}

// get returns the run of that id, up to date, or nil.
func (e *Engine) get(id string) *run {
	r := e.lookup(id)
	if r == nil {
		e.scan()
		if r = e.lookup(id); r == nil {
			return nil
		}
	}
	r.mu.Lock()
	ok := e.syncLocked(r)
	r.mu.Unlock()
	if !ok {
		e.drop(id, r)
		return nil
	}
	return r
}

func (e *Engine) drop(id string, r *run) {
	e.mu.Lock()
	if e.runs[id] == r {
		delete(e.runs, id)
	}
	e.mu.Unlock()
}

// StartRequest starts a run, or continues one.
type StartRequest struct {
	// Script is the script source. With ResumeFrom it replaces the run's
	// script (an edited script: calls it no longer makes are dropped, new
	// or changed ones run).
	Script string
	// Name runs a saved workflow instead (Script empty). ProjectDir is
	// the folder of project workflows to look in ("": Config.ProjectDir).
	Name       string
	ProjectDir string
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
	if len(req.Args) > 0 && !json.Valid(req.Args) {
		return RunState{}, errors.New("workflow: args must be JSON")
	}
	src := req.Script
	if src == "" && req.Name != "" {
		s, err := e.loadSaved(req.Name, req.ProjectDir)
		if err != nil {
			return RunState{}, err
		}
		src = s
	}
	if req.ResumeFrom != "" {
		return e.relaunch(req.ResumeFrom, src, req.Args, req.Owner, false)
	}
	if src == "" {
		return RunState{}, errors.New("workflow: a script or the name of a saved workflow is required")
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
	r := &run{dir: dir, script: script, ended: ended, rows: true, st: RunState{
		ID: id, Name: script.Meta.Name, Description: script.Meta.Description,
		Owner: req.Owner, Args: req.Args, StartedAt: now, UpdatedAt: now,
		ScriptPath: filepath.Join(dir, scriptFile),
	}}
	e.runs[id] = r
	e.mu.Unlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	var lock *os.File
	if err = os.MkdirAll(dir, 0o755); err == nil {
		if err = os.WriteFile(r.st.ScriptPath, []byte(src), 0o644); err == nil {
			lock, err = lockRun(dir)
		}
	}
	var st RunState
	if err == nil {
		st, err = e.launchLocked(r, lock, false)
	}
	if err != nil {
		r.gone = true
		e.drop(id, r)
		os.RemoveAll(dir)
		return RunState{}, err
	}
	return st, nil
}

func (e *Engine) newIDLocked() string {
	for {
		var b [3]byte
		rand.Read(b[:])
		id := "wf-" + e.cfg.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
		if _, taken := e.runs[id]; taken {
			continue
		}
		if _, err := os.Stat(filepath.Join(e.cfg.Dir, id)); err == nil {
			continue // another engine's
		}
		return id
	}
}

// Resume continues a paused, stopped or failed run: the script runs again
// from the top, finished agents answer from the journal, the rest run.
// The script is read from the run's script.js, so an edit made there
// counts. Resuming a completed run replays it.
func (e *Engine) Resume(id string) (RunState, error) { return e.relaunch(id, "", nil, "", false) }

// Restart runs a run again from scratch, with the same script and args
// and an empty journal. A running run is stopped first.
func (e *Engine) Restart(id string) (RunState, error) {
	r := e.get(id)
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
	r := e.get(id)
	if r == nil {
		return RunState{}, ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return RunState{}, ErrNoRun
	}
	if r.exec != nil {
		if r.exec.haltTo == "" {
			return RunState{}, ErrRunning
		}
		return RunState{}, ErrStopping
	}
	lock, err := lockRun(r.dir)
	if err != nil {
		if err == errLocked {
			return RunState{}, ErrElsewhere
		}
		return RunState{}, err
	}
	fail := func(err error) (RunState, error) {
		lock.Close()
		return RunState{}, err
	}
	// With the lock held nobody else changes the folder: what it says now
	// is what this execution continues.
	if !e.syncLocked(r) {
		return fail(ErrNoRun)
	}
	path := filepath.Join(r.dir, scriptFile)
	given := src != ""
	if !given {
		data, err := os.ReadFile(path)
		if err != nil {
			return fail(fmt.Errorf("workflow: the run's script is gone: %w", err))
		}
		src = string(data)
	}
	script := r.script
	if script == nil || script.Source != src {
		if script, err = Parse(src); err != nil {
			return fail(err)
		}
	}
	if given {
		if data, err := os.ReadFile(path); err != nil || string(data) != src {
			if err := writeFileAtomic(path, []byte(src)); err != nil {
				return fail(err)
			}
		}
	}
	r.script = script
	r.st.Name, r.st.Description = script.Meta.Name, script.Meta.Description
	if len(args) > 0 {
		r.st.Args = args
	}
	if owner != "" {
		r.st.Owner = owner
	}
	return e.launchLocked(r, lock, fresh)
}

// launchLocked starts an execution of r. The caller holds r.mu and the
// run's lock, which the execution keeps until it ends; on an error the
// lock is released.
func (e *Engine) launchLocked(r *run, lock *os.File, fresh bool) (RunState, error) {
	fail := func(err error) (RunState, error) {
		lock.Close()
		return RunState{}, err
	}
	// Checked under r.mu: Close either sees this execution and pauses it,
	// or has set closed before this point.
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return fail(ErrClosed)
	}
	if fresh {
		if err := rotateJournal(r.dir); err != nil {
			return fail(err)
		}
	}
	jd, err := readJournal(r.dir)
	if err != nil {
		return fail(err)
	}
	j, err := openJournal(r.dir)
	if err != nil {
		return fail(err)
	}
	now := e.cfg.Now()
	st := &r.st
	st.Status, st.Halting, st.Error, st.Result, st.Reported = StatusRunning, "", "", nil, false
	st.Agents, st.Running, st.Queued, st.Done, st.Failed, st.Replayed, st.Tokens = 0, 0, 0, 0, 0, 0, 0
	st.Execution = max(st.Execution, jd.exec) + 1
	st.Restarted = fresh && st.Execution > 1
	st.UpdatedAt, st.FinishedAt = now, time.Time{}
	if st.Execution == 1 {
		st.StartedAt = now
	}
	st.Phases = nil
	for _, p := range r.script.Meta.Phases {
		st.Phases = append(st.Phases, PhaseState{Title: p.Title, Detail: p.Detail})
	}
	r.agents, r.rows = nil, true
	r.lock = lock
	r.ended = make(chan struct{})
	x := newExecution(e, r, jd.results, j)
	j.onError = func(err error) {
		x.note("The run's journal could not be written (" + err.Error() + "). Agents that finish from here on will run again after a pause.")
	}
	r.exec = x
	if err := r.saveLocked(); err != nil {
		st.Logs = appendLog(st.Logs, "The run's state could not be saved: "+err.Error())
	}
	e.emitLocked(r, EventRun, nil, "")
	go x.run()
	return r.snapshotLocked(), nil
}

// Pause stops a running run and keeps what its agents finished: running
// agents are interrupted and start over on Resume.
func (e *Engine) Pause(id string) error { return e.halt(id, StatusPaused) }

// Stop cancels a running run. Its journal stays, so it can still be
// resumed. Stopping a paused run only marks it stopped.
func (e *Engine) Stop(id string) error { return e.halt(id, StatusStopped) }

func (e *Engine) halt(id string, to Status) error {
	r := e.get(id)
	if r == nil {
		return ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec != nil {
		r.exec.haltLocked(to)
		return nil
	}
	if r.gone {
		return ErrNoRun
	}
	if r.st.Status == StatusRunning {
		return ErrElsewhere
	}
	if to == StatusStopped && r.st.Status == StatusPaused {
		lock, err := lockRun(r.dir)
		if err != nil {
			return ErrElsewhere
		}
		defer lock.Close()
		r.st.Status, r.st.UpdatedAt = StatusStopped, e.cfg.Now()
		r.saveLocked()
		e.emitLocked(r, EventRun, nil, "")
		return nil
	}
	return ErrNotRunning
}

// MarkReported records that the model has been given the outcome of a
// run that ended (RunState.Reported).
func (e *Engine) MarkReported(id string) error {
	r := e.get(id)
	if r == nil {
		return ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec != nil {
		return ErrRunning
	}
	if r.gone {
		return ErrNoRun
	}
	if r.st.Reported {
		return nil
	}
	lock, err := lockRun(r.dir)
	if err != nil {
		return ErrElsewhere
	}
	defer lock.Close()
	r.st.Reported = true
	return r.saveLocked()
}

// Wait returns when the run's current execution in this engine has ended
// (completed, failed, paused or stopped), with its state.
func (e *Engine) Wait(ctx context.Context, id string) (RunState, error) {
	r := e.get(id)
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
	r := e.get(id)
	if r == nil {
		return RunState{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(), true
}

// Runs lists every run, most recently started first.
func (e *Engine) Runs() []RunState {
	e.scan()
	e.mu.Lock()
	rs := make([]*run, 0, len(e.runs))
	for _, r := range e.runs {
		rs = append(rs, r)
	}
	e.mu.Unlock()
	out := make([]RunState, 0, len(rs))
	for _, r := range rs {
		r.mu.Lock()
		ok := e.syncLocked(r)
		if ok {
			out = append(out, r.snapshotLocked())
		}
		r.mu.Unlock()
		if !ok {
			e.drop(r.st.ID, r)
		}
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
// order. For a run that last ran in another engine (before a restart of
// the program, say) the rows come from the journal, without the times.
func (e *Engine) Agents(id string) []AgentState {
	r := e.get(id)
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.rows && r.exec == nil {
		if jd, err := readJournal(r.dir); err == nil {
			if jd.exec == r.st.Execution {
				r.agents = jd.rows
			}
			r.rows = true
		}
	}
	out := make([]AgentState, len(r.agents))
	for i, a := range r.agents {
		out[i] = *a
	}
	return out
}

// Script returns the source of a run's script.
func (e *Engine) Script(id string) (string, error) {
	r := e.get(id)
	if r == nil {
		return "", ErrNoRun
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec != nil {
		return r.script.Source, nil // what is running, whatever the file says now
	}
	data, err := os.ReadFile(filepath.Join(r.dir, scriptFile))
	return string(data), err
}

// Forget removes a run that is not running, with its folder.
func (e *Engine) Forget(id string) error {
	r := e.get(id)
	if r == nil {
		return ErrNoRun
	}
	r.mu.Lock()
	if r.exec != nil {
		r.mu.Unlock()
		return ErrRunning
	}
	if r.gone {
		r.mu.Unlock()
		return ErrNoRun
	}
	lock, err := lockRun(r.dir)
	if err != nil {
		r.mu.Unlock()
		if err == errLocked {
			return ErrElsewhere
		}
		return err
	}
	// From here no Resume can start it: launches check gone under r.mu.
	r.gone = true
	dir := r.dir
	r.mu.Unlock()
	e.drop(id, r)
	err = os.RemoveAll(dir)
	lock.Close()
	if err != nil {
		err = os.RemoveAll(dir) // where an open file cannot be removed
	}
	return err
}

// Close pauses every running run, waits for their agents to return and
// delivers the remaining events. Paused runs can be resumed by the next
// Engine opened on the same Dir. Called from OnEvent, it returns without
// waiting for the events still to come: they are delivered after the
// handler returns.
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
	if g := e.evGoid.Load(); g != 0 && g == goid() {
		return // on the goroutine that would be waited for
	}
	<-e.evDone
}

// goid is the current goroutine's number, read from its stack header
// ("goroutine 12 [running]:"). The runtime offers no other way.
func goid() int64 {
	var buf [64]byte
	s := strings.TrimPrefix(string(buf[:runtime.Stack(buf[:], false)]), "goroutine ")
	if i := strings.IndexByte(s, ' '); i > 0 {
		id, _ := strconv.ParseInt(s[:i], 10, 64)
		return id
	}
	return 0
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
	e.evGoid.Store(goid())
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
