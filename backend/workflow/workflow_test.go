package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fake is a Spawner that answers from a function and records its calls.
type fake struct {
	mu      sync.Mutex
	prompts []string
	reqs    []AgentRequest
	answer  func(ctx context.Context, req AgentRequest) (AgentResult, error)
	running atomic.Int32
	peak    atomic.Int32
}

func (f *fake) Spawn(ctx context.Context, req AgentRequest) (AgentResult, error) {
	n := f.running.Add(1)
	defer f.running.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	f.mu.Lock()
	f.prompts = append(f.prompts, req.Prompt)
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(ctx, req)
	}
	return AgentResult{Text: "re: " + req.Prompt}, nil
}

func (f *fake) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.prompts...)
	sort.Strings(out)
	return out
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

type harness struct {
	t      *testing.T
	e      *Engine
	f      *fake
	dir    string
	mu     sync.Mutex
	events []Event
}

func newHarness(t *testing.T, mod func(*Config)) *harness {
	t.Helper()
	h := &harness{t: t, f: &fake{}, dir: t.TempDir()}
	h.open(mod)
	return h
}

func (h *harness) open(mod func(*Config)) {
	h.t.Helper()
	cfg := Config{Spawner: h.f, Dir: filepath.Join(h.dir, "runs"),
		ProjectDir: filepath.Join(h.dir, "project"), UserDir: filepath.Join(h.dir, "user"),
		OnEvent: func(ev Event) {
			h.mu.Lock()
			h.events = append(h.events, ev)
			h.mu.Unlock()
		}}
	if mod != nil {
		mod(&cfg)
	}
	e, err := Open(cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.e = e
	h.t.Cleanup(e.Close)
}

func (h *harness) wait(id string) RunState {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	st, err := h.e.Wait(ctx, id)
	if err != nil {
		h.t.Fatalf("wait: %v (state %+v)", err, firstRun(h.e, id))
	}
	return st
}

func firstRun(e *Engine, id string) RunState { st, _ := e.Run(id); return st }

// run starts a script and waits for it to end.
func (h *harness) run(body string, args ...string) RunState {
	h.t.Helper()
	req := StartRequest{Script: script(body)}
	if len(args) > 0 {
		req.Args = json.RawMessage(args[0])
	}
	st, err := h.e.Start(req)
	if err != nil {
		h.t.Fatalf("start: %v", err)
	}
	return h.wait(st.ID)
}

func script(body string) string {
	return "export const meta = { name: 'test', description: 'a test', phases: [{ title: 'One' }, { title: 'Two' }] }\n" + body
}

func result(t *testing.T, st RunState) any {
	t.Helper()
	if st.Status != StatusCompleted {
		t.Fatalf("status %s, error %q, logs %v", st.Status, st.Error, st.Logs)
	}
	if len(st.Result) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(st.Result, &v); err != nil {
		t.Fatalf("result %s: %v", st.Result, err)
	}
	return v
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("got  %s\nwant %s", g, w)
	}
}

func TestParse(t *testing.T) {
	ok := "// a comment\n/* another */\nexport const meta = { name: 'a-b_1', description: `d`, phases: [{ title: 'P', detail: 'x' }] }\nreturn 1\n"
	s, err := Parse(ok)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, s.Meta, Meta{Name: "a-b_1", Description: "d", Phases: []MetaPhase{{Title: "P", Detail: "x"}}})

	bad := map[string]string{
		"return 1": "must begin with",
		"const meta = { name: 'a', description: 'd' }":                                           "must begin with",
		"export const meta = { name: 'a b', description: 'd' }":                                  "meta.name",
		"export const meta = { name: 'a' }":                                                      "meta.description",
		"export const meta = { name: 'a', description: 'd', phases: [{}] }":                      "title",
		"export const meta = { name: 'a', description: 'd', phases: [{title:'x'},{title:'x'}] }": "twice",
		"export const meta = { name: n, description: 'd' }":                                      "plain literal",
		"export const meta = { name: f(), description: 'd' }":                                    "plain literal",
		"export const meta = { ...x, name: 'a', description: 'd' }":                              "plain literal",
		"export const meta = { name: `a${1}`, description: 'd' }":                                "plain literal",
		"export const meta = { name: 'a', description: 'd' }\nconst x = ;":                       "syntax error",
		"export const meta = { name: 'a', description: 'd' }\nimport fs from 'fs'":               "syntax error",
		"export const meta = { name: 'a', description: 'd' }\nexport const y = 1":                "syntax error",
		"export const meta = { name: 1, description: 'd' }":                                      "strings",
		"export const meta = 5": "object literal",
		"export const meta = { name: 'a', description: 'd' }\n})(); (async function(){": "",
	}
	for src, want := range bad {
		_, err := Parse(src)
		if err == nil {
			t.Errorf("%q: parsed", src)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %q, want it to mention %q", src, err, want)
		}
	}
	// The line of a syntax error is the script's own line.
	_, err = Parse("export const meta = { name: 'a', description: 'd' }\n\nconst x = ;\n")
	if err == nil || !strings.Contains(err.Error(), "Line 3") {
		t.Errorf("error %v, want Line 3", err)
	}
}

func TestSequentialAndResult(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run(`
phase('One')
const a = await agent('first')
phase('Two')
const b = await agent('second: ' + a, { label: 'B' })
log('done', { n: 2 })
return { a, b, args }
`, `{"k":[1,2]}`)
	eq(t, result(t, st), map[string]any{"a": "re: first", "b": "re: second: re: first", "args": map[string]any{"k": []int{1, 2}}})
	if st.Agents != 2 || st.Done != 2 || st.Failed != 0 || st.Running != 0 || st.Queued != 0 {
		t.Fatalf("counts %+v", st)
	}
	eq(t, st.Phases, []PhaseState{{Title: "One", Agents: 1, Done: 1}, {Title: "Two", Agents: 1, Done: 1}})
	agents := h.e.Agents(st.ID)
	if len(agents) != 2 || agents[0].Label != "first" || agents[1].Label != "B" || agents[1].Phase != "Two" || agents[0].Status != AgentDone {
		t.Fatalf("agents %+v", agents)
	}
	if len(st.Logs) != 1 || st.Logs[0] != `done {"n":2}` {
		t.Fatalf("logs %q", st.Logs)
	}
	if st.FinishedAt.IsZero() || st.Execution != 1 {
		t.Fatalf("state %+v", st)
	}
}

func TestNoResultAndThrow(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run(`await agent('x')`)
	if st.Status != StatusCompleted || st.Result != nil {
		t.Fatalf("%+v", st)
	}
	st = h.run("await agent('x')\nconst o = null\no.field\n")
	if st.Status != StatusFailed || !strings.Contains(st.Error, "TypeError") || !strings.Contains(st.Error, "workflow.js:4") {
		t.Fatalf("status %s error %q", st.Status, st.Error)
	}
	st = h.run(`throw new Error('nope')`)
	if st.Status != StatusFailed || !strings.Contains(st.Error, "nope") {
		t.Fatalf("status %s error %q", st.Status, st.Error)
	}
	st = h.run(`await new Promise(() => {})`)
	if st.Status != StatusFailed || !strings.Contains(st.Error, "nothing will resolve") {
		t.Fatalf("status %s error %q", st.Status, st.Error)
	}
	st = h.run(`undeclared = 1`)
	if st.Status != StatusFailed {
		t.Fatalf("status %s", st.Status)
	}
}

func TestParallelAndPipeline(t *testing.T) {
	h := newHarness(t, nil)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if strings.Contains(req.Prompt, "bad") {
			return AgentResult{}, errors.New("model refused")
		}
		return AgentResult{Text: strings.ToUpper(req.Prompt)}, nil
	}
	st := h.run(`
const p = await parallel([() => agent('a'), agent('b'), 'plain', () => { throw new Error('boom') }, () => agent('bad one')])
const q = await parallel(() => agent('c'), () => agent('d'))
const r = await pipeline(['x', 'bad y', 'z'],
  (item, i) => agent('s1 ' + item, { label: item }),
  (prev, item, i) => prev ? agent('s2 ' + item + ' ' + i) : 'skipped',
  (prev) => { if (prev === 'S2 Z 2') throw new Error('late'); return prev })
return { p, q, r }
`)
	eq(t, result(t, st), map[string]any{
		"p": []any{"A", "B", "plain", nil, nil},
		"q": []any{"C", "D"},
		"r": []any{"S2 X 0", "skipped", nil},
	})
	if st.Failed != 2 || st.Agents != 10 || st.Done != 8 {
		t.Fatalf("counts %+v", st)
	}
	logs := strings.Join(st.Logs, "\n")
	for _, want := range []string{"parallel: item 4 failed: boom", "pipeline: item 3 failed: late", "model refused"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}

func TestSchema(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.SchemaAttempts = 3 })
	var feedback []string
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		switch {
		case strings.HasPrefix(req.Prompt, "output"):
			return AgentResult{Text: "see output", Output: json.RawMessage(`{"files":["a","b"]}`)}, nil
		case strings.HasPrefix(req.Prompt, "fenced"):
			return AgentResult{Text: "Here you go:\n```json\n{\"files\": [\"c\"]}\n```\nDone."}, nil
		case strings.HasPrefix(req.Prompt, "retry"):
			h.f.mu.Lock()
			feedback = append(feedback, req.Feedback)
			h.f.mu.Unlock()
			if req.Attempt < 3 {
				return AgentResult{Text: `{"files": "not a list"}`, Tokens: 10}, nil
			}
			return AgentResult{Text: `{"files": []}`, Tokens: 10}, nil
		}
		return AgentResult{Text: "no json here"}, nil
	}
	st := h.run(`
const S = { type: 'object', properties: { files: { type: 'array', items: { type: 'string' } } }, required: ['files'] }
const a = await agent('output', { schema: S })
const b = await agent('fenced', { schema: S })
const c = await agent('retry', { schema: S })
const d = await agent('never', { schema: S })
return { a: a.files.length, b: b.files[0], c: Array.isArray(c.files), d, m: a.files.map((f) => f + '!') }
`)
	eq(t, result(t, st), map[string]any{"a": 2, "b": "c", "c": true, "d": nil, "m": []string{"a!", "b!"}})
	if len(feedback) != 3 || feedback[0] != "" || !strings.Contains(feedback[1], "does not match the schema") {
		t.Fatalf("feedback %q", feedback)
	}
	if st.Failed != 1 || st.Tokens != 30 {
		t.Fatalf("failed %d tokens %d", st.Failed, st.Tokens)
	}
	agents := h.e.Agents(st.ID)
	if agents[2].Attempt != 3 || agents[3].Status != AgentFailed || !strings.Contains(agents[3].Error, "after 3 attempts") {
		t.Fatalf("agents %+v", agents[2:])
	}
	// A schema that is not one is the script's mistake, and catchable.
	st = h.run(`
try { await agent('x', { schema: { type: 12 } }) } catch (e) { return 'caught: ' + e.message }
`)
	if s, _ := result(t, st).(string); !strings.Contains(s, "caught: ") {
		t.Fatalf("result %v", s)
	}
}

func TestOptionsPassThrough(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run(`
await agent('x', { label: 'L', phase: 'Two', model: 'small', effort: 3, stallMs: 0, timeoutMs: 0 })
try { agent('') } catch (e) { log(e.message) }
try { agent('y', 'opts') } catch (e) { log(e.message) }
try { agent('y', { label: 5 }) } catch (e) { log(e.message) }
try { phase('') } catch (e) { log(e.message) }
`)
	result(t, st)
	req := h.f.reqs[0]
	eq(t, req.Options, map[string]any{"model": "small", "effort": 3})
	if req.Label != "L" || req.Phase != "Two" || req.Seq != 1 || req.Workflow != "test" || req.RunID != st.ID {
		t.Fatalf("req %+v", req)
	}
	if len(st.Logs) != 4 {
		t.Fatalf("logs %q", st.Logs)
	}
}

func TestConcurrencyCap(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.MaxConcurrent = 3 })
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		time.Sleep(15 * time.Millisecond)
		return AgentResult{Text: "ok"}, nil
	}
	st := h.run(`
const items = []
for (let i = 0; i < 20; i++) items.push(i)
const r = await pipeline(items, (i) => agent('item ' + i))
return r.length
`)
	eq(t, result(t, st), 20)
	if p := h.f.peak.Load(); p != 3 {
		t.Fatalf("peak concurrency %d, want 3", p)
	}
}

// Queued agents start in the order the script called agent().
func TestQueueOrder(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.MaxConcurrent = 1 })
	var mu sync.Mutex
	var order []int
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		mu.Lock()
		order = append(order, req.Seq)
		mu.Unlock()
		return AgentResult{Text: "ok"}, nil
	}
	st := h.run(`
const items = []
for (let i = 0; i < 60; i++) items.push(i)
return (await pipeline(items, (i) => agent('item ' + i))).length
`)
	eq(t, result(t, st), 60)
	for i, seq := range order {
		if seq != i+1 {
			t.Fatalf("agents started in the order %v", order)
		}
	}
}

func TestSlots(t *testing.T) {
	s := &slots{free: 1}
	a, b, c := s.request(), s.request(), s.request()
	granted := func(ch chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	if !granted(a) || granted(b) || granted(c) {
		t.Fatal("the first request gets the slot")
	}
	s.abandon(b) // still waiting: leaves the queue
	s.release()
	if !granted(c) || granted(b) {
		t.Fatal("the slot goes to the next request still waiting")
	}
	s.abandon(c) // already granted: the slot comes back
	if d := s.request(); !granted(d) {
		t.Fatal("an abandoned grant is free again")
	}
}

func TestLimits(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.MaxAgents = 5; c.MaxFanout = 4; c.LargeRun = 2 })
	st := h.run(`
const items = [1, 2, 3, 4, 5]
try { await parallel(items.map((i) => () => agent('p' + i))) } catch (e) { log('caught ' + e.message) }
try { await pipeline(items, (i) => agent('q' + i)) } catch (e) { log('caught ' + e.message) }
return 'ok'
`)
	eq(t, result(t, st), "ok")
	if h.f.count() != 0 || len(st.Logs) != 2 || !strings.Contains(st.Logs[0], "5 items, the limit is 4") {
		t.Fatalf("count %d logs %q", h.f.count(), st.Logs)
	}
	// The agent limit cannot be caught: the run fails.
	st = h.run(`
for (let i = 0; i < 10; i++) { try { await agent('n' + i) } catch (e) { log('caught') } }
return 'unreachable'
`)
	if st.Status != StatusFailed || !strings.Contains(st.Error, "more than 5 agent() calls") {
		t.Fatalf("status %s error %q logs %q", st.Status, st.Error, st.Logs)
	}
	if st.Agents != 5 {
		t.Fatalf("agents %d", st.Agents)
	}
	var warned int
	h.e.Close()
	h.mu.Lock()
	for _, ev := range h.events {
		if ev.Kind == EventWarning && ev.Run.ID == st.ID {
			warned++
			if !strings.Contains(ev.Message, "more than 2 agents") {
				t.Errorf("warning %q", ev.Message)
			}
		}
	}
	h.mu.Unlock()
	if warned != 1 {
		t.Fatalf("%d warnings", warned)
	}
}

func TestDeterminismGuards(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run(`
const out = []
for (const f of [() => Date.now(), () => new Date(), () => Date(), () => Math.random()]) {
  try { f(); out.push('ran') } catch (e) { out.push(e.message.includes('not available')) }
}
const d = new Date(86400000)
out.push(d.getUTCDate(), d instanceof Date, Date.UTC(1970, 0, 2), typeof require, typeof setTimeout, typeof console.log, typeof __agent)
return out
`)
	eq(t, result(t, st), []any{true, true, true, true, 2, true, 86400000, "undefined", "undefined", "function", "undefined"})
}

// gate blocks chosen prompts until released.
type gate struct {
	mu      sync.Mutex
	held    map[string]chan struct{}
	started chan string
}

func newGate() *gate { return &gate{held: map[string]chan struct{}{}, started: make(chan string, 256)} }

func (g *gate) hold(prompts ...string) {
	g.mu.Lock()
	for _, p := range prompts {
		g.held[p] = make(chan struct{})
	}
	g.mu.Unlock()
}

func (g *gate) release(prompt string) {
	g.mu.Lock()
	if c, ok := g.held[prompt]; ok {
		close(c)
		delete(g.held, prompt)
	}
	g.mu.Unlock()
}

func (g *gate) answer(ctx context.Context, req AgentRequest) (AgentResult, error) {
	g.mu.Lock()
	c := g.held[req.Prompt]
	g.mu.Unlock()
	g.started <- req.Prompt
	if c != nil {
		select {
		case <-c:
		case <-ctx.Done():
			return AgentResult{}, ctx.Err()
		}
	}
	return AgentResult{Text: "re: " + req.Prompt, Tokens: 1}, nil
}

func (g *gate) waitStarted(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-g.started:
		case <-time.After(10 * time.Second):
			t.Fatalf("only %d of %d agents started", i, n)
		}
	}
}

const resumeBody = `
phase('One')
const first = await parallel(['a', 'b', 'c', 'd'].map((x) => () => agent('one ' + x)))
phase('Two')
const second = await pipeline(first, (r, i) => agent('two ' + i + ' after ' + r))
return { first, second }
`

func TestPauseAndResume(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("one b", "one d")
	st, err := h.e.Start(StartRequest{Script: script(resumeBody)})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 4)
	// a and c finish; b and d are still running when the run is paused.
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 2 })
	if err := h.e.Pause(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Resume(st.ID); !errors.Is(err, ErrRunning) && !errors.Is(err, ErrStopping) && err != nil {
		t.Fatalf("resume while pausing: %v", err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusPaused || st.Done != 2 || st.Running != 0 || st.Queued != 0 || !st.Resumable() {
		t.Fatalf("paused state %+v", st)
	}
	for _, a := range h.e.Agents(st.ID) {
		want := AgentDone
		if a.Label == "one b" || a.Label == "one d" {
			want = AgentInterrupted
		}
		if a.Status != want {
			t.Errorf("agent %s is %s, want %s", a.Label, a.Status, want)
		}
	}
	eq(t, h.f.seen(), []string{"one a", "one b", "one c", "one d"})
	if err := h.e.Pause(st.ID); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("pause of a paused run: %v", err)
	}

	// Resume: a and c come from the journal, b and d run again, then the
	// second phase runs for the first time.
	g.release("one b")
	g.release("one d")
	st, err = h.e.Resume(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Execution != 2 || st.Status != StatusRunning || st.Restarted {
		t.Fatalf("resumed state %+v", st)
	}
	st = h.wait(st.ID)
	eq(t, result(t, st), map[string]any{
		"first": []string{"re: one a", "re: one b", "re: one c", "re: one d"},
		"second": []string{"re: two 0 after re: one a", "re: two 1 after re: one b",
			"re: two 2 after re: one c", "re: two 3 after re: one d"},
	})
	if st.Replayed != 2 || st.Agents != 8 || st.Done != 8 {
		t.Fatalf("counts %+v", st)
	}
	// 4 + 2 reruns + 4 new: a and c ran once.
	if n := h.f.count(); n != 10 {
		t.Fatalf("%d spawns, want 10: %v", n, h.f.seen())
	}
	agents := h.e.Agents(st.ID)
	if !agents[0].Replayed || agents[1].Replayed || !agents[2].Replayed {
		t.Fatalf("replayed flags %+v", agents[:3])
	}
	// Replayed tokens count towards the run: 2 replayed + 6 live.
	if st.Tokens != 8 {
		t.Fatalf("tokens %d", st.Tokens)
	}

	// Resuming the completed run replays everything.
	before := h.f.count()
	if _, err = h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusCompleted || st.Replayed != 8 || h.f.count() != before {
		t.Fatalf("replay of a completed run: %+v, %d new spawns", st, h.f.count()-before)
	}

	// Restart starts from nothing.
	if _, err = h.e.Restart(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusCompleted || st.Replayed != 0 || h.f.count() != before+8 || st.Execution != 4 || !st.Restarted {
		t.Fatalf("restart: %+v, %d new spawns", st, h.f.count()-before)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestResumeAfterReopenAndEditedScript(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("one c")
	st, err := h.e.Start(StartRequest{Script: script(resumeBody), Args: json.RawMessage(`7`)})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 4)
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 3 })
	// The engine goes away mid-run (Close pauses), and a new one opens
	// the same folder.
	h.e.Close()
	h.open(nil)
	got, ok := h.e.Run(st.ID)
	if !ok || got.Status != StatusPaused || got.Name != "test" || string(got.Args) != "7" {
		t.Fatalf("reloaded run %+v", got)
	}
	if len(h.e.Runs()) != 1 {
		t.Fatalf("runs %v", h.e.Runs())
	}
	g.release("one c")
	// Resume with an edited script: the second phase asks differently.
	edited := strings.Replace(script(resumeBody), "'two '", "'TWO '", 1)
	st, err = h.e.Start(StartRequest{ResumeFrom: st.ID, Script: edited})
	if err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	v := result(t, st).(map[string]any)
	eq(t, v["second"].([]any)[3], "re: TWO 3 after re: one d")
	if st.Replayed != 3 {
		t.Fatalf("replayed %d", st.Replayed)
	}
	src, _ := h.e.Script(st.ID)
	if src != edited {
		t.Fatal("the edited script was not kept")
	}
	data, _ := os.ReadFile(filepath.Join(h.dir, "runs", st.ID, scriptFile))
	if string(data) != edited {
		t.Fatal("the edited script was not written")
	}
}

// A changed prompt ends reuse for the calls after it; an interrupted call
// does not.
func TestReuseEndsAtChange(t *testing.T) {
	h := newHarness(t, nil)
	body := func(second string) string {
		return `
const a = await agent('first')
const b = await agent('` + second + `')
const c = await agent('third')
return [a, b, c]
`
	}
	st := h.run(body("second"))
	result(t, st)
	if h.f.count() != 3 {
		t.Fatal(h.f.seen())
	}
	st2, err := h.e.Start(StartRequest{ResumeFrom: st.ID, Script: script(body("second, reworded"))})
	if err != nil {
		t.Fatal(err)
	}
	st2 = h.wait(st2.ID)
	eq(t, result(t, st2), []string{"re: first", "re: second, reworded", "re: third"})
	// first is replayed; the reworded call and third (after it) run.
	if st2.Replayed != 1 || h.f.count() != 5 {
		t.Fatalf("replayed %d, spawns %d", st2.Replayed, h.f.count())
	}
}

// A failed agent runs again on resume, and so does what follows it.
func TestFailedAgentRerunsOnResume(t *testing.T) {
	h := newHarness(t, nil)
	var fail atomic.Bool
	fail.Store(true)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if req.Prompt == "flaky" && fail.Load() {
			return AgentResult{}, errors.New("overloaded")
		}
		return AgentResult{Text: "ok " + req.Prompt}, nil
	}
	body := `
const a = await agent('steady')
const b = await agent('flaky')
const c = await agent('last')
return [a, b, c]
`
	st := h.run(body)
	eq(t, result(t, st), []any{"ok steady", nil, "ok last"})
	fail.Store(false)
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	eq(t, result(t, st), []any{"ok steady", "ok flaky", "ok last"})
	if st.Replayed != 1 || h.f.count() != 5 {
		t.Fatalf("replayed %d, spawns %d", st.Replayed, h.f.count())
	}
}

// Identical prompts are told apart by how many came before.
func TestIdenticalPromptsReplay(t *testing.T) {
	h := newHarness(t, nil)
	var n atomic.Int32
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		return AgentResult{Text: fmt.Sprint("answer ", n.Add(1))}, nil
	}
	body := `
const a = await agent('same')
const b = await agent('same')
const c = await agent('same', { schema: null, label: 'other label' })
return [a, b, c]
`
	st := h.run(body)
	eq(t, result(t, st), []string{"answer 1", "answer 2", "answer 3"})
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	eq(t, result(t, st), []string{"answer 1", "answer 2", "answer 3"})
	if st.Replayed != 3 {
		t.Fatalf("replayed %d", st.Replayed)
	}
}

func TestStop(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("blocked")
	// A script stuck in a loop is interrupted.
	st, err := h.e.Start(StartRequest{Script: script("await agent('free')\nwhile (true) {}\n")})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 1 })
	time.Sleep(20 * time.Millisecond)
	if err := h.e.Stop(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusStopped || !st.Resumable() {
		t.Fatalf("%+v", st)
	}
	// An agent that is running is cancelled.
	st, err = h.e.Start(StartRequest{Script: script("await agent('blocked')\nreturn 1\n")})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	if err := h.e.Pause(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusPaused {
		t.Fatalf("%+v", st)
	}
	if err := h.e.Stop(st.ID); err != nil {
		t.Fatal(err)
	}
	if got := firstRun(h.e, st.ID); got.Status != StatusStopped {
		t.Fatalf("%+v", got)
	}
	if err := h.e.Stop("nope"); !errors.Is(err, ErrNoRun) {
		t.Fatal(err)
	}
	// A stopped run can be forgotten.
	if err := h.e.Forget(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.e.Run(st.ID); ok {
		t.Fatal("still there")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "runs", st.ID)); !os.IsNotExist(err) {
		t.Fatal("folder still there")
	}
}

// Agents the script does not wait for are cancelled when it returns.
func TestUnawaitedAgents(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("slow")
	st := h.run("agent('slow')\nreturn await agent('quick')\n")
	eq(t, result(t, st), "re: quick")
	if st.Running != 0 || st.Done != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestStallTimeoutAndRateLimit(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.StallRestarts = 1 })
	var limited atomic.Int32
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		switch req.Prompt {
		case "stalls once":
			if req.Attempt == 1 {
				<-ctx.Done()
				return AgentResult{}, ctx.Err()
			}
			return AgentResult{Text: "second try"}, nil
		case "beats":
			for i := 0; i < 8; i++ {
				time.Sleep(10 * time.Millisecond)
				req.Heartbeat()
			}
			req.Started("thread-9")
			return AgentResult{Text: "alive"}, nil
		case "always stalls", "slow":
			<-ctx.Done()
			return AgentResult{}, ctx.Err()
		case "limited":
			if limited.Add(1) < 3 {
				return AgentResult{}, &RateLimitError{RetryAfter: 10 * time.Millisecond}
			}
			return AgentResult{Text: "through"}, nil
		}
		return AgentResult{Text: "ok"}, nil
	}
	st := h.run(`
return await parallel([
  () => agent('stalls once', { stallMs: 30 }),
  () => agent('beats', { stallMs: 40 }),
  () => agent('always stalls', { stallMs: 20 }),
  () => agent('slow', { timeoutMs: 30 }),
  () => agent('limited'),
])
`)
	eq(t, result(t, st), []any{"second try", "alive", nil, nil, "through"})
	agents := h.e.Agents(st.ID)
	if agents[0].Attempt != 2 || agents[1].ThreadID != "thread-9" {
		t.Fatalf("%+v", agents[:2])
	}
	if !strings.Contains(agents[2].Error, "stalled 2 times") || !strings.Contains(agents[3].Error, "timed out after 30ms") {
		t.Fatalf("errors %q / %q", agents[2].Error, agents[3].Error)
	}
	if agents[4].Attempt != 3 || limited.Load() != 3 {
		t.Fatalf("rate limited agent %+v", agents[4])
	}
}

func TestSpawnerPanic(t *testing.T) {
	h := newHarness(t, nil)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) { panic("kaboom") }
	st := h.run(`return await agent('x')`)
	eq(t, result(t, st), nil)
	if a := h.e.Agents(st.ID)[0]; !strings.Contains(a.Error, "kaboom") {
		t.Fatalf("%+v", a)
	}
}

func TestSaved(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run(`return 'v1 ' + (args || 'none')`)
	s, err := h.e.Save(st.ID, ScopeUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "test" || s.Scope != ScopeUser || filepath.Base(s.Path) != "test.js" || len(s.Phases) != 2 {
		t.Fatalf("%+v", s)
	}
	// A project workflow of the same name wins.
	if _, err := h.e.SaveScript(strings.Replace(script(`return 'project ' + args`), "a test", "the project one", 1), ScopeProject, ""); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(h.dir, "user", "broken.js"), []byte("nonsense"), 0o644)
	os.WriteFile(filepath.Join(h.dir, "user", "notes.txt"), []byte("x"), 0o644)
	list := h.e.Saved("")
	if len(list) != 2 || list[0].Name != "broken" || list[0].Error == "" || list[1].Scope != ScopeProject || list[1].Description != "the project one" {
		t.Fatalf("%+v", list)
	}
	run, err := h.e.Start(StartRequest{Name: "test", Args: json.RawMessage(`"x"`)})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, result(t, h.wait(run.ID)), "project x")
	if _, err := h.e.Start(StartRequest{Name: "broken"}); err == nil || !strings.Contains(err.Error(), "cannot run") {
		t.Fatal(err)
	}
	if _, err := h.e.Start(StartRequest{Name: "missing"}); !errors.Is(err, ErrNoSaved) {
		t.Fatal(err)
	}
	if err := h.e.DeleteSaved("test", ScopeProject, ""); err != nil {
		t.Fatal(err)
	}
	run, _ = h.e.Start(StartRequest{Name: "test"})
	eq(t, result(t, h.wait(run.ID)), "v1 none")
	// Each conversation has its own project folder.
	elsewhere := filepath.Join(h.dir, "elsewhere")
	if _, err := h.e.Save(run.ID, ScopeProject, elsewhere); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "test.js")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(elsewhere, "test.js"), []byte(script("return 'elsewhere'")), 0o644)
	run, _ = h.e.Start(StartRequest{Name: "test", ProjectDir: elsewhere})
	eq(t, result(t, h.wait(run.ID)), "elsewhere")
	run, _ = h.e.Start(StartRequest{Name: "test"})
	eq(t, result(t, h.wait(run.ID)), "v1 none")
	if n := len(h.e.Saved(elsewhere)); n != 2 { // test (project), broken (user)
		t.Fatalf("%+v", h.e.Saved(elsewhere))
	}
}

// A workflow cannot take the name of a command.
func TestReservedNames(t *testing.T) {
	h := newHarness(t, func(c *Config) { c.Reserved = []string{"compact", "test"} })
	if _, err := h.e.SaveScript(script("return 1"), ScopeUser, ""); err == nil || !strings.Contains(err.Error(), "already a command") {
		t.Fatal(err)
	}
	// A file put there by hand is listed with the reason and does not run.
	os.MkdirAll(filepath.Join(h.dir, "user"), 0o755)
	os.WriteFile(filepath.Join(h.dir, "user", "compact.js"), []byte(strings.Replace(script("return 1"), "'test'", "'compact'", 1)), 0o644)
	list := h.e.Saved("")
	if len(list) != 1 || !strings.Contains(list[0].Error, "command of the app") {
		t.Fatalf("%+v", list)
	}
	if _, err := h.e.Start(StartRequest{Name: "compact"}); err == nil {
		t.Fatal("started")
	}
}

// The harness records that a run's outcome reached the model, and the
// record survives the engine.
func TestReported(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("x")
	st, _ := h.e.Start(StartRequest{Script: script("return await agent('x')")})
	g.waitStarted(t, 1)
	if err := h.e.MarkReported(st.ID); !errors.Is(err, ErrRunning) {
		t.Fatal(err)
	}
	h.e.Pause(st.ID)
	if st = h.wait(st.ID); st.Unreported() {
		t.Fatal("a paused run has no outcome to report")
	}
	g.release("x")
	h.e.Resume(st.ID)
	if st = h.wait(st.ID); !st.Unreported() {
		t.Fatalf("%+v", st)
	}
	if err := h.e.MarkReported(st.ID); err != nil {
		t.Fatal(err)
	}
	h.e.Close()
	e2, err := Open(Config{Spawner: h.f, Dir: filepath.Join(h.dir, "runs")})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	if st, _ = e2.Run(st.ID); st.Unreported() || st.Status != StatusCompleted {
		t.Fatalf("%+v", st)
	}
	// A new execution has a new outcome.
	e2.Resume(st.ID)
	st, _ = e2.Wait(context.Background(), st.ID)
	if !st.Unreported() {
		t.Fatalf("%+v", st)
	}
}

func TestTool(t *testing.T) {
	h := newHarness(t, nil)
	spec := h.e.Tool()
	if spec.Name != "workflow" || !json.Valid(spec.InputSchema) {
		t.Fatalf("%+v", spec)
	}
	in, _ := json.Marshal(ToolInput{Script: script(`return (await agent('q')) + args.x`), Args: json.RawMessage(`{"x":"!"}`)})
	text, st, err := h.e.CallTool(Caller{Owner: "s1"}, in)
	if err != nil || !strings.Contains(text, st.ID) || !strings.Contains(text, "started") || st.Owner != "s1" {
		t.Fatalf("%q %v", text, err)
	}
	st = h.wait(st.ID)
	if got := ResultText(st); !strings.Contains(got, `completed: 1 agents`) || !strings.Contains(got, `"re: q!"`) {
		t.Fatalf("%q", got)
	}
	in, _ = json.Marshal(ToolInput{ResumeFromRunID: st.ID})
	text, st, err = h.e.CallTool(Caller{Owner: "s1"}, in)
	if err != nil || !strings.Contains(text, "resumed") {
		t.Fatalf("%q %v", text, err)
	}
	h.wait(st.ID)
	// Another conversation cannot take the run over by its ID.
	if _, _, err := h.e.CallTool(Caller{Owner: "s2"}, in); !errors.Is(err, ErrNoRun) {
		t.Fatalf("resume by another owner: %v", err)
	}
	if got, _ := h.e.Run(st.ID); got.Owner != "s1" || got.Execution != 2 {
		t.Fatalf("%+v", got)
	}
	for _, bad := range []string{`{}`, `{"script":"return 1"}`, `{"name":"nope"}`, `{"resumeFromRunId":"nope"}`, `[`, `{"script":"x","args":`} {
		if _, _, err := h.e.CallTool(Caller{Owner: "s1"}, json.RawMessage(bad)); err == nil {
			t.Errorf("%s: no error", bad)
		}
	}
	failed := h.run(`throw new Error('bad plan')`)
	if got := ResultText(failed); !strings.Contains(got, "failed: Error: bad plan") || !strings.Contains(got, "resumeFromRunId") {
		t.Fatalf("%q", got)
	}
}

// The example in the guide runs as written.
func TestGuideExample(t *testing.T) {
	h := newHarness(t, nil)
	g := h.e.Guide()
	if strings.Contains(g, "{{") {
		t.Fatal("unfilled placeholder in the guide")
	}
	i := strings.Index(g, "## Example")
	var src strings.Builder
	for _, line := range strings.Split(g[i:], "\n")[1:] {
		src.WriteString(strings.TrimPrefix(line, "    ") + "\n")
	}
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		switch {
		case strings.HasPrefix(req.Prompt, "List every file"):
			return AgentResult{Output: json.RawMessage(`{"files":["a.go","b.go","c.go"]}`)}, nil
		case strings.HasPrefix(req.Prompt, "Read a.go"):
			return AgentResult{Output: json.RawMessage(`{"findings":[{"line":3,"problem":"no check"}]}`)}, nil
		case strings.HasPrefix(req.Prompt, "Read c.go"):
			return AgentResult{}, errors.New("unreadable")
		case strings.HasPrefix(req.Prompt, "Read"):
			return AgentResult{Output: json.RawMessage(`{"findings":[]}`)}, nil
		case strings.HasPrefix(req.Prompt, "Verify"):
			return AgentResult{Output: json.RawMessage(`{"findings":[{"problem":"no check"}]}`)}, nil
		}
		return AgentResult{Text: "the report"}, nil
	}
	st, err := h.e.Start(StartRequest{Script: src.String()})
	if err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	eq(t, result(t, st), map[string]any{"report": "the report", "files": 3, "flagged": 2})
	eq(t, st.Phases, []PhaseState{{Title: "Find", Agents: 1, Done: 1}, {Title: "Audit", Agents: 4, Done: 3, Failed: 1}, {Title: "Report", Agents: 1, Done: 1}})
}

// Events arrive in order and end with the final state.
func TestEvents(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run("phase('Extra')\nawait agent('x')\nlog('hello')\nreturn 1\n")
	h.e.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	var kinds []string
	for _, ev := range h.events {
		k := string(ev.Kind)
		if ev.Agent != nil {
			k += ":" + string(ev.Agent.Status)
		}
		if ev.Kind == EventRun {
			k += ":" + string(ev.Run.Status)
		}
		kinds = append(kinds, k)
	}
	want := []string{"run:running", "run:running", "agent:queued", "agent:running", "agent:running", "agent:done", "log", "run:completed"}
	eq(t, kinds, want)
	last := h.events[len(h.events)-1].Run
	if last.ID != st.ID || string(last.Result) != "1" || len(last.Phases) != 3 {
		t.Fatalf("%+v", last)
	}
}

func TestOpenErrors(t *testing.T) {
	if _, err := Open(Config{Dir: t.TempDir()}); err == nil {
		t.Fatal("no spawner accepted")
	}
	if _, err := Open(Config{Spawner: &fake{}}); err == nil {
		t.Fatal("no dir accepted")
	}
	h := newHarness(t, nil)
	h.e.Close()
	if _, err := h.e.Start(StartRequest{Script: script("return 1")}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	h.e.Close() // twice is fine
}

func TestBatcherAndOwner(t *testing.T) {
	var mu sync.Mutex
	var batches []Batch
	bt := NewBatcher(20*time.Millisecond, func(b Batch) {
		mu.Lock()
		batches = append(batches, b)
		mu.Unlock()
	})
	h := newHarness(t, func(c *Config) { c.OnEvent = bt.Event })
	g := newGate()
	h.f.answer = g.answer
	g.hold("one b")
	st, err := h.e.Start(StartRequest{Script: script(resumeBody), Owner: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 4)
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 3 })
	h.e.Pause(st.ID)
	st = h.wait(st.ID)
	if st.Owner != "session-1" {
		t.Fatalf("owner %q", st.Owner)
	}
	g.release("one b")
	if _, err := h.e.Start(StartRequest{ResumeFrom: st.ID, Owner: "session-2"}); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	h.e.Close()
	bt.Flush()
	mu.Lock()
	defer mu.Unlock()
	if st.Owner != "session-2" {
		t.Fatalf("owner %q", st.Owner)
	}
	// Far fewer batches than events, transitions in order, one reset.
	var trans []Status
	rows := map[int]AgentState{}
	resets := 0
	for _, b := range batches {
		if b.Transition {
			trans = append(trans, b.Run.Status)
		}
		if b.Reset {
			resets++
			rows = map[int]AgentState{}
		}
		for i, a := range b.Agents {
			if i > 0 && b.Agents[i-1].Seq >= a.Seq {
				t.Fatalf("rows out of order: %+v", b.Agents)
			}
			rows[a.Seq] = a
		}
	}
	eq(t, trans, []Status{StatusRunning, StatusPaused, StatusRunning, StatusCompleted})
	if resets != 1 || len(rows) != 8 {
		t.Fatalf("%d resets, %d rows", resets, len(rows))
	}
	for seq, a := range rows {
		if a.Status != AgentDone {
			t.Errorf("row %d is %s", seq, a.Status)
		}
	}
	last := batches[len(batches)-1]
	if last.Run.Status != StatusCompleted || last.Run.Done != 8 {
		t.Fatalf("last batch %+v", last.Run)
	}
	if len(batches) > 30 {
		t.Errorf("%d batches", len(batches))
	}
}
