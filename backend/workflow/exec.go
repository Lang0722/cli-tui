package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/google/jsonschema-go/jsonschema"
)

// execution is one start of a run: a JavaScript runtime, the goroutine
// that owns it, and the agents it has out.
//
// The runtime is single-threaded. The loop goroutine is the only one that
// touches it: agent goroutines hand their results back as jobs.
type execution struct {
	e      *Engine
	r      *run
	script *Script

	ctx    context.Context
	cancel context.CancelFunc
	vm     *goja.Runtime

	jobs     chan func() error
	loopExit chan struct{} // closed when the loop stops taking jobs
	slots    *slots        // agent slots
	wg       sync.WaitGroup
	journal  *journal
	before   map[string]*prior // what earlier executions recorded

	// haltTo is the status a pause or stop asked for ("" while the
	// execution is wanted). Guarded by r.mu.
	haltTo Status

	// Loop goroutine only.
	calls   int             // agent() calls so far
	live    int             // of which not replayed
	pending int             // live calls whose result has not come back
	reuse   bool            // the first stretch: journal results are used
	used    map[string]bool // identities the first stretch called
	occ     map[string]int  // calls so far per content hash
	phase   string          // the current phase() title
	fatal   error           // a limit was hit: the run fails
	parse   goja.Callable   // JSON.parse
	schemas map[string]*jsonschema.Resolved
}

var errHalted = errors.New("workflow: halted")

func newExecution(e *Engine, r *run, before map[string]*prior, j *journal) *execution {
	ctx, cancel := context.WithCancel(context.Background())
	return &execution{
		e: e, r: r, script: r.script, ctx: ctx, cancel: cancel,
		jobs: make(chan func() error), loopExit: make(chan struct{}),
		slots: &slots{free: e.cfg.MaxConcurrent}, journal: j, before: before,
		reuse: true, used: map[string]bool{}, occ: map[string]int{}, schemas: map[string]*jsonschema.Resolved{},
	}
}

// haltLocked asks the execution to stop with the given status. The caller
// holds r.mu.
func (x *execution) haltLocked(to Status) {
	if x.haltTo == "" {
		x.haltTo = to
		// Shown until the agents have returned and the run has its status.
		x.r.st.Halting, x.r.st.UpdatedAt = to, x.e.cfg.Now()
		x.e.emitLocked(x.r, EventRun, nil, "")
		x.cancel()
	}
}

// run is the loop goroutine.
func (x *execution) run() {
	var (
		result  json.RawMessage
		err     error
		settled bool
		main    *goja.Promise // the script's own promise
	)
	defer func() {
		if p := recover(); p != nil {
			result, err, settled = nil, fmt.Errorf("workflow runtime panic: %v", p), true
		}
		x.finish(result, err, settled)
	}()

	x.vm = goja.New()
	x.vm.SetMaxCallStackSize(2000)
	// A script stuck in a loop never returns to the loop below: interrupt
	// it when the execution is halted.
	stopWatch := context.AfterFunc(x.ctx, func() { x.vm.Interrupt(errHalted) })
	defer stopWatch()

	if err = x.install(); err != nil {
		settled = x.ctx.Err() == nil
		return
	}
	fnVal, rerr := x.vm.RunProgram(x.script.program)
	if rerr != nil {
		err, settled = x.scriptError(rerr), x.ctx.Err() == nil
		return
	}
	fn, _ := goja.AssertFunction(fnVal)
	// A promise that rejects with nobody listening (an async helper that
	// was not awaited) would otherwise vanish without a trace.
	unhandled := map[*goja.Promise]bool{}
	x.vm.SetPromiseRejectionTracker(func(p *goja.Promise, op goja.PromiseRejectionOperation) {
		if op == goja.PromiseRejectionReject {
			unhandled[p] = true
		} else {
			delete(unhandled, p)
		}
	})
	defer func() {
		if x.ctx.Err() != nil || x.fatal != nil {
			return // halted: what was cut off is not the script's mistake
		}
		defer func() { recover() }() // a log line must not fail the run
		n := 0
		for p := range unhandled {
			if p == main {
				continue // that is the run's own error
			}
			if n++; n <= 3 {
				x.jsLog("Unhandled rejection in the script: " + x.describe(p.Result()))
			}
		}
		if n > 3 {
			x.jsLog(fmt.Sprintf("… and %d more unhandled rejections", n-3))
		}
	}()
	pv, rerr := fn(goja.Undefined())
	if rerr != nil {
		err, settled = x.scriptError(rerr), x.ctx.Err() == nil || x.fatal != nil
		return
	}
	promise, ok := pv.Export().(*goja.Promise)
	main = promise
	if !ok {
		err, settled = errors.New("workflow: the script did not run as an async function"), true
		return
	}
	x.endFirstStretch(promise.State() == goja.PromiseStatePending)
	for {
		switch promise.State() {
		case goja.PromiseStateFulfilled:
			result, err = x.resultJSON(promise.Result())
			// A halt can cut the writing of the result off, too.
			settled = err == nil || x.ctx.Err() == nil
			return
		case goja.PromiseStateRejected:
			err, settled = errors.New(x.describe(promise.Result())), true
			return
		}
		if x.fatal != nil {
			err, settled = x.fatal, true
			return
		}
		if x.ctx.Err() != nil {
			return // halted, perhaps out of a loop the script was stuck in
		}
		if x.pending == 0 {
			err, settled = errors.New("the script is waiting on a promise that nothing will resolve"), true
			return
		}
		select {
		case job := <-x.jobs:
			if jerr := job(); jerr != nil && x.fatal == nil && x.ctx.Err() == nil {
				err, settled = x.scriptError(jerr), true
				return
			}
		case <-x.ctx.Done():
			return
		}
	}
}

// install sets up the script's globals.
func (x *execution) install() error {
	vm := x.vm
	vm.Set("__agent", x.jsAgent)
	vm.Set("__phase", x.jsPhase)
	vm.Set("__log", x.jsLog)
	vm.Set("__fanout", x.jsFanout)
	if _, err := vm.RunString(prelude); err != nil {
		return fmt.Errorf("workflow: prelude: %w", err)
	}
	x.parse, _ = goja.AssertFunction(vm.GlobalObject().Get("JSON").ToObject(vm).Get("parse"))
	x.r.mu.Lock()
	args := x.r.st.Args
	x.r.mu.Unlock()
	if len(args) > 0 {
		v, err := x.parse(goja.Undefined(), vm.ToValue(string(args)))
		if err != nil {
			return fmt.Errorf("workflow: args: %w", err)
		}
		vm.Set("args", v)
	} else {
		vm.Set("args", goja.Undefined())
	}
	return nil
}

// scriptError words an error that came out of the runtime.
func (x *execution) scriptError(err error) error {
	if x.fatal != nil {
		return x.fatal
	}
	var ex *goja.Exception
	if errors.As(err, &ex) {
		return errors.New(x.describe(ex.Value()))
	}
	return err
}

// describe words a thrown value: "TypeError: x is not a function
// (workflow.js:12:7)".
func (x *execution) describe(v goja.Value) (msg string) {
	if v == nil {
		return "the script failed"
	}
	// An object with no string form (Object.create(null)) panics in
	// String().
	defer func() {
		if recover() != nil {
			msg = "the script threw a value that has no text form"
		}
	}()
	msg = v.String()
	if o, ok := v.(*goja.Object); ok {
		if strings.HasPrefix(msg, "[object ") {
			// throw { code: 7 }: show the object, not "[object Object]".
			if b, err := o.MarshalJSON(); err == nil && len(b) > 2 {
				msg = "the script threw " + preview(string(b), 400)
			}
		}
		if st := o.Get("stack"); st != nil && !goja.IsUndefined(st) {
			for _, line := range strings.Split(st.String(), "\n") {
				line = strings.TrimSpace(line)
				if i := strings.Index(line, "workflow.js:"); i >= 0 {
					pos := strings.TrimRight(line[i:], ")")
					if j := strings.IndexByte(pos, '('); j >= 0 {
						pos = pos[:j]
					}
					msg += " (" + ownColumns(strings.TrimSpace(pos)) + ")"
					break
				}
			}
		}
	}
	return msg
}

// throw raises a JavaScript error the script can catch.
func (x *execution) throw(format string, a ...any) {
	panic(x.vm.NewGoError(fmt.Errorf(format, a...)))
}

// fail ends the run with err: the script cannot catch it.
func (x *execution) fail(err error) {
	if x.fatal == nil {
		x.fatal = err
		x.vm.Interrupt(err)
	}
}

func (x *execution) jsFanout(n int, what string) {
	if max := x.e.cfg.MaxFanout; n > max {
		x.throw("%s(): %d items, the limit is %d per call", what, n, max)
	}
}

func (x *execution) jsLog(msg string) {
	r := x.r
	r.mu.Lock()
	r.st.Logs = appendLog(r.st.Logs, msg)
	r.st.UpdatedAt = x.e.cfg.Now()
	x.e.emitLocked(r, EventLog, nil, msg)
	r.mu.Unlock()
}

func (x *execution) jsPhase(title string) {
	x.phase = title
	r := x.r
	r.mu.Lock()
	n := len(r.st.Phases)
	x.phaseLocked(title)
	if len(r.st.Phases) != n {
		x.e.emitLocked(r, EventRun, nil, "")
	}
	r.mu.Unlock()
}

// phaseLocked returns the phase of that title, adding it when the script
// names one its meta did not list.
func (x *execution) phaseLocked(title string) *PhaseState {
	if title == "" {
		return nil
	}
	st := &x.r.st
	for i := range st.Phases {
		if st.Phases[i].Title == title {
			return &st.Phases[i]
		}
	}
	st.Phases = append(st.Phases, PhaseState{Title: title})
	return &st.Phases[len(st.Phases)-1]
}

// callOptions are the agent() options the engine reads itself.
type callOptions struct {
	label, phase string
	schema       json.RawMessage
	stall        time.Duration
	timeout      time.Duration
	rest         map[string]any
}

func (x *execution) options(raw string) callOptions {
	o := callOptions{stall: x.e.cfg.StallTimeout, timeout: x.e.cfg.AgentTimeout}
	if raw == "" {
		return o
	}
	if err := json.Unmarshal([]byte(raw), &o.rest); err != nil {
		x.throw("agent(): options: %v", err)
	}
	str := func(k string) string {
		v, ok := o.rest[k]
		delete(o.rest, k)
		if !ok || v == nil {
			return ""
		}
		s, ok := v.(string)
		if !ok {
			x.throw("agent(): option %s must be a string", k)
		}
		return s
	}
	ms := func(k string, d time.Duration) time.Duration {
		v, ok := o.rest[k]
		delete(o.rest, k)
		if !ok || v == nil {
			return d
		}
		n, ok := v.(float64)
		if !ok || n < 0 {
			x.throw("agent(): option %s must be a number of milliseconds", k)
		}
		return time.Duration(n * float64(time.Millisecond))
	}
	o.label, o.phase = str("label"), str("phase")
	o.stall, o.timeout = ms("stallMs", o.stall), ms("timeoutMs", o.timeout)
	if v, ok := o.rest["schema"]; ok && v != nil {
		if _, isObj := v.(map[string]any); !isObj {
			x.throw("agent(): option schema must be a JSON Schema object")
		}
		o.schema, _ = json.Marshal(v)
	}
	delete(o.rest, "schema")
	if len(o.rest) == 0 {
		o.rest = nil
	}
	return o
}

func (x *execution) schema(raw json.RawMessage) *jsonschema.Resolved {
	if len(raw) == 0 {
		return nil
	}
	if rs, ok := x.schemas[string(raw)]; ok {
		return rs
	}
	rs, err := compileSchema(raw)
	if err != nil {
		x.throw("agent(): %v", err)
	}
	x.schemas[string(raw)] = rs
	return rs
}

// jsAgent is agent(prompt, options) after the prelude checked the types.
// It returns a promise that resolves to the agent's text, to its
// structured output when a schema was given, or to null when the agent
// failed.
func (x *execution) jsAgent(prompt, rawOptions string) goja.Value {
	cfg := &x.e.cfg
	o := x.options(rawOptions)
	rs := x.schema(o.schema)
	if x.calls >= cfg.MaxAgents {
		x.fail(fmt.Errorf("the script made more than %d agent() calls, the limit for one run", cfg.MaxAgents))
		return goja.Undefined()
	}
	x.calls++
	if o.phase == "" {
		o.phase = x.phase
	}
	if o.label == "" {
		o.label = labelFrom(prompt)
	}
	hash := callHash(prompt, o.schema, o.rest)
	x.occ[hash]++
	key := fmt.Sprintf("%s#%d", hash, x.occ[hash])
	before := x.before[key]

	a := &AgentState{Seq: x.calls, Label: o.label, Phase: o.phase, Status: AgentQueued, Prompt: preview(prompt, 240)}
	promise, resolve, _ := x.vm.NewPromise()
	r := x.r

	if x.reuse && before != nil {
		// Answered from the journal: no agent runs.
		x.used[key] = true
		a.Status, a.Replayed, a.ThreadID, a.Tokens = AgentDone, true, before.entry.Thread, before.entry.Tokens
		r.mu.Lock()
		r.agents = append(r.agents, a)
		r.st.Agents++
		r.st.Done++
		r.st.Replayed++
		r.st.Tokens += a.Tokens // spent on this run, in an earlier execution
		if p := x.phaseLocked(a.Phase); p != nil {
			p.Agents++
			p.Done++
		}
		r.st.UpdatedAt = cfg.Now()
		x.e.emitLocked(r, EventAgent, a, "")
		exec := r.st.Execution
		r.mu.Unlock()
		x.journal.append(journalEntry{T: "use", Key: key, Seq: a.Seq, Exec: exec, Label: a.Label, Phase: a.Phase, Prompt: a.Prompt, Tokens: a.Tokens, Thread: a.ThreadID})
		resolve(x.value(before.entry.Text, before.entry.Output, rs != nil))
		return x.vm.ToValue(promise)
	}

	x.live++
	x.pending++
	r.mu.Lock()
	r.agents = append(r.agents, a)
	r.st.Agents++
	r.st.Queued++
	if p := x.phaseLocked(a.Phase); p != nil {
		p.Agents++
	}
	r.st.UpdatedAt = cfg.Now()
	x.e.emitLocked(r, EventAgent, a, "")
	if cfg.LargeRun > 0 && x.live == cfg.LargeRun+1 {
		msg := fmt.Sprintf("Large workflow: %s has started more than %d agents.", r.st.Name, cfg.LargeRun)
		r.st.Logs = appendLog(r.st.Logs, msg)
		x.e.emitLocked(r, EventWarning, nil, msg)
	}
	exec := r.st.Execution
	r.mu.Unlock()
	x.journal.append(journalEntry{T: "call", Key: key, Seq: a.Seq, Exec: exec, Label: a.Label, Phase: a.Phase, Prompt: a.Prompt})

	req := AgentRequest{
		RunID: r.st.ID, Workflow: x.script.Meta.Name, Seq: a.Seq, Label: a.Label, Phase: a.Phase,
		Prompt: prompt, Schema: o.schema, Options: o.rest,
	}
	// Asked for here, on the loop: agents start in the order the script
	// called agent().
	slot := x.slots.request()
	x.wg.Add(1)
	go x.runAgent(a, key, exec, req, rs, o, slot, resolve)
	return x.vm.ToValue(promise)
}

// value turns a stored result into the JavaScript value agent() resolves
// to.
func (x *execution) value(text string, output json.RawMessage, structured bool) any {
	if structured && len(output) > 0 {
		if v, err := x.parse(goja.Undefined(), x.vm.ToValue(string(output))); err == nil {
			return v
		}
	}
	return text
}

// slots hands out a run's agent slots in the order they were asked for.
// (Goroutines racing for a buffered channel would start the agents of a
// fan-out in any order.)
type slots struct {
	mu    sync.Mutex
	free  int
	queue []chan struct{}
}

// request returns a channel that is closed when the caller has a slot.
func (s *slots) request() chan struct{} {
	ch := make(chan struct{})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.free > 0 && len(s.queue) == 0 {
		s.free--
		close(ch)
	} else {
		s.queue = append(s.queue, ch)
	}
	return ch
}

// release gives a slot back: the longest-waiting request gets it.
func (s *slots) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		s.free++
		return
	}
	close(s.queue[0])
	s.queue = s.queue[1:]
}

// abandon withdraws a request that is no longer wanted.
func (s *slots) abandon(ch chan struct{}) {
	s.mu.Lock()
	for i, q := range s.queue {
		if q == ch {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			s.mu.Unlock()
			return
		}
	}
	s.mu.Unlock()
	s.release() // it was granted in the meantime
}

// outcome is how one agent() call ended.
type outcome struct {
	text   string
	output json.RawMessage
	tokens int64
	err    error
}

// runAgent runs one call on its own goroutine: wait for a slot, spawn,
// check the output, and hand the result to the loop.
func (x *execution) runAgent(a *AgentState, key string, exec int, req AgentRequest, rs *jsonschema.Resolved, o callOptions, slot chan struct{}, resolve func(any) error) {
	defer x.wg.Done()
	select {
	case <-slot:
	case <-x.ctx.Done():
		x.slots.abandon(slot)
		x.setAgent(a, func() { a.Status = AgentInterrupted })
		return
	}
	defer x.slots.release()
	if x.ctx.Err() != nil {
		x.setAgent(a, func() { a.Status = AgentInterrupted })
		return
	}
	x.setAgent(a, func() { a.Status, a.StartedAt = AgentRunning, x.e.cfg.Now() })

	out, interrupted := x.attempts(a, req, rs, o)
	if interrupted {
		x.setAgent(a, func() { a.Status = AgentInterrupted })
		return
	}
	// The journal is written here, not in the loop: the result is on
	// disk before the script can act on it.
	entry := journalEntry{Key: key, Seq: a.Seq, Exec: exec, Text: out.text, Output: out.output, Tokens: out.tokens}
	x.setAgent(a, func() {
		entry.Thread = a.ThreadID
		a.Tokens, a.FinishedAt = out.tokens, x.e.cfg.Now()
		if out.err != nil {
			a.Status, a.Error = AgentFailed, out.err.Error()
		} else {
			a.Status = AgentDone
		}
	})
	if out.err != nil {
		entry.T, entry.Error, entry.Text, entry.Output = "fail", out.err.Error(), "", nil
		x.note(fmt.Sprintf("Agent %d (%s) failed: %v", a.Seq, a.Label, out.err))
	} else {
		entry.T = "done"
	}
	x.journal.append(entry)

	job := func() error {
		x.pending--
		if out.err != nil {
			return resolve(goja.Null())
		}
		return resolve(x.value(out.text, out.output, rs != nil))
	}
	select {
	case x.jobs <- job:
	case <-x.loopExit:
	}
}

// attempts spawns the agent until it gives a usable answer: again after a
// usage limit, after a stall, and while its output does not fit the
// schema.
func (x *execution) attempts(a *AgentState, req AgentRequest, rs *jsonschema.Resolved, o callOptions) (out outcome, interrupted bool) {
	cfg := &x.e.cfg
	var stalls, misfits int
	for {
		req.Attempt++
		x.setAgent(a, func() { a.Attempt = req.Attempt })
		res, err, stalled := x.spawn(a, req, o)
		out.tokens += res.Tokens
		if x.ctx.Err() != nil {
			// The run was paused or stopped while the agent ran. Whatever
			// came back may be cut short, even without an error: it does
			// not count, and the agent runs again on resume.
			return out, true
		}
		if err == nil && !stalled {
			if rs == nil {
				out.text = res.Text
				return out, false
			}
			raw, verr := structured(rs, res)
			if verr == nil {
				out.text, out.output = res.Text, raw
				return out, false
			}
			misfits++
			if misfits >= cfg.SchemaAttempts {
				out.err = fmt.Errorf("no output matching the schema after %d attempts: %v", misfits, verr)
				return out, false
			}
			req.Feedback = verr.Error()
			continue
		}
		var limit *RateLimitError
		switch {
		case stalled:
			stalls++
			if stalls > cfg.StallRestarts {
				out.err = fmt.Errorf("stalled %d times (no progress for %s)", stalls, o.stall)
				return out, false
			}
			x.note(fmt.Sprintf("Agent %d (%s) made no progress for %s: restarting it.", a.Seq, a.Label, o.stall))
		case errors.As(err, &limit):
			wait := limit.RetryAfter
			if wait <= 0 {
				wait = 30 * time.Second
			}
			x.setAgent(a, func() { a.Status = AgentWaiting })
			x.note(fmt.Sprintf("Usage limit reached: agent %d (%s) waits %s.", a.Seq, a.Label, wait.Round(time.Second)))
			select {
			case <-time.After(wait):
			case <-x.ctx.Done():
				return out, true
			}
			x.setAgent(a, func() { a.Status = AgentRunning })
		default:
			out.err = err
			return out, false
		}
	}
}

// spawn calls the harness once, with the stall watchdog and the timeout.
func (x *execution) spawn(a *AgentState, req AgentRequest, o callOptions) (res AgentResult, err error, stalled bool) {
	ctx, cancel := context.WithCancel(x.ctx)
	defer cancel()
	if o.timeout > 0 {
		var c context.CancelFunc
		ctx, c = context.WithTimeout(ctx, o.timeout)
		defer c()
	}
	var (
		mu    sync.Mutex
		over  bool         // Spawn has returned: the callbacks do nothing
		last  = time.Now() // the latest sign of life
		stall bool
	)
	req.Heartbeat = func() {
		x.e.beats.Store(true)
		mu.Lock()
		if !over {
			last = time.Now()
		}
		mu.Unlock()
	}
	req.Started = func(threadID string) {
		mu.Lock()
		ok := !over
		mu.Unlock()
		if ok {
			x.setAgent(a, func() { a.ThreadID = threadID })
		}
	}
	if o.stall > 0 {
		go func() {
			tick := min(max(o.stall/4, 5*time.Millisecond), time.Second)
			t := time.NewTicker(tick)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					mu.Lock()
					// A harness that never sends heartbeats is not watched:
					// its silence says nothing.
					silent := x.e.beats.Load() && time.Since(last) > o.stall
					if silent {
						stall = true
					}
					mu.Unlock()
					if silent {
						cancel()
						return
					}
				}
			}
		}()
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("the harness panicked: %v", p)
			}
		}()
		res, err = x.e.cfg.Spawner.Spawn(ctx, req)
	}()
	mu.Lock()
	over = true
	stalled = stall
	mu.Unlock()
	if x.ctx.Err() != nil {
		return res, err, false // halted: the caller drops it
	}
	if stalled {
		return res, err, true
	}
	if o.timeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// Cut off by the timeout: what came back, if anything, is not
		// the agent's answer.
		return res, fmt.Errorf("timed out after %s", o.timeout), false
	}
	return res, err, false
}

// setAgent changes an agent's state, keeps the run's counts in step and
// reports it.
func (x *execution) setAgent(a *AgentState, change func()) {
	r := x.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.exec != x {
		return // a late call from an execution that is over
	}
	before := *a
	change()
	if a.Status != before.Status {
		st := &r.st
		p := x.phaseLocked(a.Phase)
		count := func(s AgentStatus, d int) {
			switch s {
			case AgentQueued:
				st.Queued += d
			case AgentRunning, AgentWaiting:
				st.Running += d
				if p != nil {
					p.Running += d
				}
			case AgentDone:
				st.Done += d
				if p != nil {
					p.Done += d
				}
			case AgentFailed:
				st.Failed += d
				if p != nil {
					p.Failed += d
				}
			}
		}
		count(before.Status, -1)
		count(a.Status, +1)
	}
	r.st.Tokens += a.Tokens - before.Tokens
	r.st.UpdatedAt = x.e.cfg.Now()
	x.e.emitLocked(r, EventAgent, a, "")
}

// note adds an engine notice to the run's log.
func (x *execution) note(msg string) {
	r := x.r
	r.mu.Lock()
	r.st.Logs = appendLog(r.st.Logs, msg)
	x.e.emitLocked(r, EventLog, nil, msg)
	r.mu.Unlock()
}

// finish ends the execution: agents are cancelled and waited for, then
// the run gets its final status.
func (x *execution) finish(resultJSON json.RawMessage, err error, settled bool) {
	x.cancel()
	close(x.loopExit)
	x.wg.Wait()
	x.journal.close()

	r := x.r
	r.mu.Lock()
	st := &r.st
	now := x.e.cfg.Now()
	switch {
	case settled && err != nil:
		st.Status, st.Error, st.FinishedAt = StatusFailed, err.Error(), now
	case settled:
		st.Status, st.Result, st.FinishedAt = StatusCompleted, resultJSON, now
	case x.haltTo != "":
		st.Status = x.haltTo
	default:
		st.Status, st.Error, st.FinishedAt = StatusFailed, "the run ended unexpectedly", now
	}
	st.UpdatedAt, st.Halting = now, ""
	r.exec = nil
	if r.lock != nil {
		r.lock.Close() // another engine may take the run from here
		r.lock = nil
	}
	if werr := r.saveLocked(); werr != nil {
		st.Logs = appendLog(st.Logs, "The run's state could not be saved: "+werr.Error())
	}
	x.e.emitLocked(r, EventRun, nil, "")
	close(r.ended)
	r.mu.Unlock()
}

// resultJSON is the script's return value as JSON: nil when it returned
// nothing (undefined, or a function), an error when the value has no
// JSON form. The model gets the result as text, so a value that cannot
// be written is a mistake in the script, to correct and resume.
func (x *execution) resultJSON(v goja.Value) (json.RawMessage, error) {
	if v == nil || goja.IsUndefined(v) {
		return nil, nil
	}
	x.vm.ClearInterrupt()
	fn, ok := goja.AssertFunction(x.vm.GlobalObject().Get("JSON").ToObject(x.vm).Get("stringify"))
	if !ok {
		return nil, errors.New("JSON.stringify is gone: the script replaced it")
	}
	s, err := fn(goja.Undefined(), v)
	if err != nil {
		var ex *goja.Exception
		msg := err.Error()
		if errors.As(err, &ex) {
			msg = x.describe(ex.Value())
		}
		return nil, fmt.Errorf("the script's return value cannot be written as JSON (%s). Return plain objects, arrays, strings and numbers", msg)
	}
	if s == nil || goja.IsUndefined(s) {
		return nil, nil
	}
	return json.RawMessage(s.String()), nil
}

// endFirstStretch is called when the script first comes to rest: every
// call the journal could answer has been made, and whatever is still to
// come runs for real. Saved results that were not reached are behind an
// agent that runs now, so they are dropped for good (see journal.go).
// pending says the script is still going.
func (x *execution) endFirstStretch(pending bool) {
	x.reuse = false
	if x.ctx.Err() != nil || x.fatal != nil {
		return // cut off: the journal keeps holding, and discards
	}
	var drop []string
	if pending && x.pending > 0 {
		for key := range x.before {
			if !x.used[key] {
				drop = append(drop, key)
			}
		}
		sort.Strings(drop)
	}
	x.r.mu.Lock()
	exec := x.r.st.Execution
	x.r.mu.Unlock()
	x.journal.release(drop, exec)
}

// labelFrom makes a progress label from a prompt: its first line, cut
// short.
func labelFrom(prompt string) string {
	line := strings.TrimSpace(prompt)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	return preview(line, 48)
}

func preview(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
