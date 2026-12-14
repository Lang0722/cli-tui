package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var _ = fmt.Sprint
var _ = errors.New
var _ = os.ReadFile
var _ = filepath.Join
var _ = strings.Contains
var _ sync.Mutex
var _ atomic.Int32
var _ = context.Background
var _ = time.Now

// R1: a halt that lands before the loop goroutine has installed the prelude
// is reported as a FAILED run ("workflow: prelude: ...") instead of
// stopped/paused.
func TestReviewStopRightAfterStart(t *testing.T) {
	h := newHarness(t, nil)
	bad := map[string]int{}
	for i := 0; i < 200; i++ {
		st, err := h.e.Start(StartRequest{Script: script("await agent('x')\nreturn 1\n")})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.e.Stop(st.ID); err != nil {
			t.Fatal(err)
		}
		st = h.wait(st.ID)
		if st.Status != StatusStopped {
			bad[string(st.Status)+": "+st.Error]++
		}
	}
	if len(bad) > 0 {
		t.Fatalf("Stop right after Start did not give a stopped run: %v", bad)
	}
}

// R2: the "reuse stops at a failed/changed call" rule is forgotten after one
// more pause. Execution 1: flaky fails, last is done. Execution 2 reruns
// flaky (reuse is now off, so last would run again too) but is paused while
// flaky is running. Execution 3 treats flaky as merely "interrupted", keeps
// reuse on, and replays last from execution 1.
func TestReviewReuseRuleForgottenAfterPause(t *testing.T) {
	h := newHarness(t, nil)
	var mode atomic.Int32 // 0: flaky fails, 1: flaky blocks until cancelled, 2: flaky answers
	started := make(chan struct{}, 8)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if req.Prompt == "flaky" {
			switch mode.Load() {
			case 0:
				return AgentResult{}, errors.New("overloaded")
			case 1:
				started <- struct{}{}
				<-ctx.Done()
				return AgentResult{}, ctx.Err()
			}
		}
		return AgentResult{Text: fmt.Sprintf("%s (flaky mode %d)", req.Prompt, mode.Load())}, nil
	}
	body := `
const a = await agent('steady')
const b = await agent('flaky')
const c = await agent('last')
return [a, b, c]
`
	st := h.run(body)
	eq(t, result(t, st), []any{"steady (flaky mode 0)", nil, "last (flaky mode 0)"})

	mode.Store(1)
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := h.e.Pause(st.ID); err != nil {
		t.Fatal(err)
	}
	h.wait(st.ID)

	mode.Store(2)
	before := h.f.count()
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	t.Logf("result %s, replayed %d, new spawns %d", st.Result, st.Replayed, h.f.count()-before)
	// Without the pause (TestFailedAgentRerunsOnResume) last runs again after
	// flaky. With the pause it is replayed from the execution in which flaky
	// had failed.
	eq(t, result(t, st), []any{"steady (flaky mode 0)", "flaky (flaky mode 2)", "last (flaky mode 2)"})
}

// R3: one failed agent early in a fan-out makes resume run every sibling
// after it again, although they finished. The tool description says of
// resume: "its finished agents are not run again".
func TestReviewFailedSiblingRerunsWholeFanout(t *testing.T) {
	h := newHarness(t, nil)
	var fail atomic.Bool
	fail.Store(true)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if req.Prompt == "item 1" && fail.Load() {
			return AgentResult{}, errors.New("overloaded")
		}
		return AgentResult{Text: "ok"}, nil
	}
	body := `
const items = []
for (let i = 0; i < 50; i++) items.push(i)
const r = await parallel(items.map((i) => () => agent('item ' + i)))
if (args && args.bug) throw new Error('script bug after the fan-out')
return r.filter(Boolean).length
`
	st, err := h.e.Start(StartRequest{Script: script(body), Args: []byte(`{"bug":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if st.Status != StatusFailed || st.Done != 49 {
		t.Fatalf("%+v", st)
	}
	t.Log(ResultText(st))
	fail.Store(false)
	before := h.f.count()
	st, err = h.e.Start(StartRequest{ResumeFrom: st.ID, Args: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	if n := h.f.count() - before; n != 1 {
		t.Fatalf("resume spawned %d agents, want 1 (the failed one); replayed %d of 49 finished", n, st.Replayed)
	}
}

// R4: an agent that finishes while the pause is in progress is journaled as
// done, but its continuation never ran. On resume that continuation's call
// is "unknown", which turns reuse off for every finished call that happens
// to come later in call order: here stage 2 of the other item.
func TestReviewFinishDuringPauseLosesLaterResults(t *testing.T) {
	h := newHarness(t, nil)
	slowStarted := make(chan struct{}, 1)
	letSlowFinish := make(chan struct{})
	var first atomic.Bool
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if req.Prompt == "s1 slow" && first.CompareAndSwap(false, true) {
			slowStarted <- struct{}{}
			<-ctx.Done()    // the pause arrives...
			<-letSlowFinish // ...and the agent finishes its answer anyway
		}
		return AgentResult{Text: "re: " + req.Prompt}, nil
	}
	body := `
return await pipeline(['slow', 'fast'],
  (item) => agent('s1 ' + item),
  (prev, item) => agent('s2 ' + item + ' after ' + prev))
`
	st, err := h.e.Start(StartRequest{Script: script(body)})
	if err != nil {
		t.Fatal(err)
	}
	<-slowStarted
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 2 }) // s1 fast, s2 fast
	if err := h.e.Pause(st.ID); err != nil {
		t.Fatal(err)
	}
	close(letSlowFinish)
	st = h.wait(st.ID)
	// What an agent returns after the pause does not count (see
	// TestReviewPartialAnswerOnCancelIsReused): s1 slow runs again.
	if st.Status != StatusPaused || st.Done != 2 {
		t.Fatalf("%+v", st)
	}
	before := h.f.count()
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	result(t, st)
	// Two calls are finished in the journal, and both are reused: s2 fast
	// too, although it comes after s1 slow in call order.
	if n := h.f.count() - before; n != 2 || st.Replayed != 2 {
		t.Fatalf("resume spawned %d agents (want 2) and replayed %d (want 2): %v", n, st.Replayed, h.f.prompts[before:])
	}
}

// R5: Config.OnEvent "may call the Engine", but Close from OnEvent waits for
// the dispatch goroutine it is running on.
func TestReviewCloseFromOnEvent(t *testing.T) {
	f := &fake{}
	var e *Engine
	ready := make(chan struct{})
	returned := make(chan struct{})
	var once sync.Once
	e, err := Open(Config{Spawner: f, Dir: t.TempDir(), OnEvent: func(ev Event) {
		<-ready
		if ev.Kind == EventRun && ev.Run.Status == StatusCompleted {
			once.Do(func() {
				e.Close() // e.g. a one-shot CLI that shuts down when its run ends
				close(returned)
			})
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	close(ready)
	if _, err := e.Start(StartRequest{Script: script("return 1")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("Engine.Close called from OnEvent never returns (deadlock on evDone)")
	}
}

// R6: Forget and Resume of the same run at the same moment: Forget checks
// "not running", lets go of the lock, and deletes; Resume slips in between.
// The run is then executing (agents are spawned) with no entry in the engine:
// it cannot be paused, stopped or seen, and its folder is gone or half gone.
func TestReviewForgetRacesResume(t *testing.T) {
	h := newHarness(t, nil)
	var live atomic.Int32
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if req.Prompt == "second" {
			live.Add(1)
			defer live.Add(-1)
			select {
			case <-ctx.Done():
				return AgentResult{}, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}
		return AgentResult{Text: "ok"}, nil
	}
	for i := 0; i < 500; i++ {
		st, err := h.e.Start(StartRequest{Script: script("if (args) { await agent('second') }\nreturn 1\n")})
		if err != nil {
			t.Fatal(err)
		}
		h.wait(st.ID)
		var wg sync.WaitGroup
		var ferr, rerr error
		wg.Add(2)
		go func() { defer wg.Done(); ferr = h.e.Forget(st.ID) }()
		go func() {
			defer wg.Done()
			_, rerr = h.e.Start(StartRequest{ResumeFrom: st.ID, Args: []byte(`1`)})
		}()
		wg.Wait()
		_, known := h.e.Run(st.ID)
		if rerr == nil && !known {
			// Resume succeeded and the engine no longer has the run.
			waitFor(t, func() bool { return live.Load() == 1 })
			_, statErr := os.Stat(filepath.Join(h.dir, "runs", st.ID))
			t.Fatalf("iteration %d: Resume returned nil, Forget returned %v; an agent of the run is running; engine knows the run: %v; Pause: %v; folder: %v",
				i, ferr, known, h.e.Pause(st.ID), statErr)
		}
		if known {
			h.e.Stop(st.ID)
			h.wait(st.ID)
		}
	}
}

// R7: Start racing Close: launch checks e.closed, then Close passes over the
// run (not yet executing), then launch starts the execution. Close has
// returned and agents are running.
func TestReviewStartRacesClose(t *testing.T) {
	for i := 0; i < 400; i++ {
		f := &fake{}
		var live atomic.Int32
		f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
			live.Add(1)
			defer live.Add(-1)
			<-ctx.Done()
			return AgentResult{}, ctx.Err()
		}
		e, err := Open(Config{Spawner: f, Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		src := script("await agent('x')\nreturn 1\n")
		var serr error
		done := make(chan struct{})
		go func() { defer close(done); _, serr = e.Start(StartRequest{Script: src}) }()
		time.Sleep(time.Duration(i%40) * 5 * time.Microsecond)
		e.Close()
		<-done
		if serr == nil {
			// Start succeeded. Close has returned, so nothing may be running.
			time.Sleep(20 * time.Millisecond)
			rs := e.Runs()
			if live.Load() > 0 || (len(rs) == 1 && rs[0].Status == StatusRunning) {
				t.Fatalf("iteration %d: after Close returned, run status %s, %d agents alive", i, rs[0].Status, live.Load())
			}
		}
	}
}

// R8: a Spawner that calls req.Started after Spawn returned (a thread that
// is announced late, from another goroutine). The callback of an agent of
// the PREVIOUS execution emits an agent event stamped with the NEW
// execution, so a UI (the Batcher) overwrites the new execution's row of
// the same Seq with the old agent.
func TestReviewLateStartedCorruptsNewExecution(t *testing.T) {
	var mu sync.Mutex
	rows := map[int]AgentState{}
	bt := NewBatcher(5*time.Millisecond, func(b Batch) {
		mu.Lock()
		defer mu.Unlock()
		if b.Reset {
			rows = map[int]AgentState{}
		}
		for _, a := range b.Agents {
			rows[a.Seq] = a
		}
	})
	h := newHarness(t, func(c *Config) { c.OnEvent = bt.Event })
	var lateStarted func(string)
	var exec atomic.Int32
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if exec.Load() == 0 && req.Prompt == "old" {
			lateStarted = req.Started
			<-ctx.Done()
			return AgentResult{}, ctx.Err()
		}
		return AgentResult{Text: "ok"}, nil
	}
	st, err := h.e.Start(StartRequest{Script: script("if (!args) { await agent('old') } else { await agent('new') }\nreturn 1\n")})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Running == 1 })
	h.e.Pause(st.ID)
	h.wait(st.ID)
	exec.Store(1)
	if _, err := h.e.Start(StartRequest{ResumeFrom: st.ID, Args: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	h.wait(st.ID)
	lateStarted("thread-of-the-old-agent")
	h.e.Close()
	bt.Flush()
	mu.Lock()
	defer mu.Unlock()
	want := h.e.Agents(st.ID)[0]
	if got := rows[1]; got.Label != want.Label || got.Status != want.Status {
		t.Fatalf("UI row 1 is %q/%s (thread %q); the engine's agent 1 is %q/%s", got.Label, got.Status, got.ThreadID, want.Label, want.Status)
	}
}

// R9: a journal whose last line is torn (the process died in the write).
// The next execution appends straight after the fragment, so its first
// entry shares the torn line and is lost too.
func TestReviewTornJournalTail(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	st := h.run("const a = await agent('first')\nconst b = await agent('second')\nreturn [a, b]\n")
	result(t, st)
	path := filepath.Join(h.dir, "runs", st.ID, journalFile)
	data, _ := os.ReadFile(path)
	// Cut the journal in the middle of its last line (the "done" of second).
	lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	last := lines[len(lines)-1]
	torn := strings.Join(lines[:len(lines)-1], "") + last[:len(last)/2]
	if err := os.WriteFile(path, []byte(torn), 0o644); err != nil {
		t.Fatal(err)
	}
	// Resume: second runs again (its result was torn) and finishes.
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	result(t, st)
	if st.Replayed != 1 || h.f.count() != 3 {
		t.Fatalf("replayed %d spawns %d", st.Replayed, h.f.count())
	}
	data, _ = os.ReadFile(path)
	bad := 0
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		var e journalEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			bad++
			t.Logf("unreadable line: %.60s ... %s", line, line[max(0, len(line)-60):])
		}
	}
	// The fragment itself stays, on a line of its own.
	if bad != 1 {
		t.Fatalf("%d unreadable journal line(s), want only the torn fragment", bad)
	}
}

// R10: script.js edited on disk between pause and resume. RunState.ScriptPath
// is advertised "so a user can read or edit it before resuming"; the edit
// is honoured only if the process was restarted in between.
func TestReviewEditedScriptFileIgnored(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("old prompt")
	st, err := h.e.Start(StartRequest{Script: script("return await agent('old prompt')\n")})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	h.e.Pause(st.ID)
	st = h.wait(st.ID)
	edited := script("return await agent('new prompt')\n")
	if err := os.WriteFile(st.ScriptPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	g.release("old prompt")
	if _, err := h.e.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	st = h.wait(st.ID)
	eq(t, result(t, st), "re: new prompt")
}

// R11: two engines on one Dir (the TUI started in two terminals). The
// second Open sees the first engine's live run as "the engine went away",
// rewrites its run.json as paused, and can resume it while it is running.
func TestReviewSecondEngineOnSameDir(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("long job")
	st, err := h.e.Start(StartRequest{Script: script("return await agent('long job')\n")})
	if err != nil {
		t.Fatal(err)
	}
	g.waitStarted(t, 1)
	f2 := &fake{answer: g.answer}
	e2, err := Open(Config{Spawner: f2, Dir: filepath.Join(h.dir, "runs")})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	st2, _ := e2.Run(st.ID)
	_, rerr := e2.Resume(st.ID)
	if rerr == nil {
		g.waitStarted(t, 1)
	}
	st1, _ := h.e.Run(st.ID)
	if st2.Status != StatusRunning || rerr == nil {
		t.Fatalf("engine 1 says %s with %d agent(s) running; engine 2 loaded it as %s, Resume error: %v; spawns of 'long job': engine 1 %d, engine 2 %d",
			st1.Status, st1.Running, st2.Status, rerr, h.f.count(), f2.count())
	}
}

// R12: two files in one folder with the same meta.name (a copy made to edit
// it). Saved() lists one file, DeleteSaved removes the other.
func TestReviewSavedNameCollision(t *testing.T) {
	h := newHarness(t, nil)
	dir := filepath.Join(h.dir, "user")
	os.MkdirAll(dir, 0o755)
	src := func(d string) []byte {
		return []byte("export const meta = { name: 'audit', description: '" + d + "' }\nreturn '" + d + "'\n")
	}
	os.WriteFile(filepath.Join(dir, "audit.js"), src("original"), 0o644)
	os.WriteFile(filepath.Join(dir, "audit-copy.js"), src("copy"), 0o644)
	list := h.e.Saved("")
	if len(list) != 1 {
		t.Fatalf("%+v", list)
	}
	listed := list[0].Path
	if err := h.e.DeleteSaved("audit", ScopeUser, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(listed); err == nil {
		left, _ := os.ReadDir(dir)
		t.Fatalf("Saved() listed %s as 'audit'; DeleteSaved('audit') left it and removed the other file (left: %s)", filepath.Base(listed), left[0].Name())
	}
}

// R13: a broken file named <name>.js hides a good workflow of that name.
func TestReviewBrokenFileHidesGood(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.e.SaveScript(script("return 'good'"), ScopeUser, ""); err != nil { // user/test.js
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(h.dir, "project"), 0o755)
	os.WriteFile(filepath.Join(h.dir, "project", "test.js"), []byte("// work in progress\n"), 0o644)
	if _, err := h.e.Start(StartRequest{Name: "test"}); err != nil {
		t.Fatalf("the good user workflow cannot be started: %v", err)
	}
}

// Chaos: random control calls against a fan-out, from several goroutines
// and from OnEvent. Looks for deadlocks, races and panics.
func TestReviewChaos(t *testing.T) {
	var e *Engine
	f := &fake{}
	f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		req.Started("t")
		select {
		case <-ctx.Done():
			return AgentResult{}, ctx.Err()
		case <-time.After(time.Duration(len(req.Prompt)%5) * time.Millisecond):
		}
		if strings.HasSuffix(req.Prompt, "7") {
			return AgentResult{}, &RateLimitError{RetryAfter: time.Millisecond}
		}
		if strings.HasSuffix(req.Prompt, "3") {
			panic("x")
		}
		return AgentResult{Text: "ok", Tokens: 1}, nil
	}
	var n atomic.Int64
	bt := NewBatcher(time.Millisecond, func(b Batch) {
		if n.Add(1)%7 == 0 {
			switch n.Load() % 4 {
			case 0:
				e.Pause(b.Run.ID)
			case 1:
				go e.Restart(b.Run.ID)
			case 2:
				e.Resume(b.Run.ID)
			case 3:
				e.Agents(b.Run.ID)
			}
		}
	})
	var err error
	e, err = Open(Config{Spawner: f, Dir: t.TempDir(), OnEvent: bt.Event, MaxConcurrent: 4})
	if err != nil {
		t.Fatal(err)
	}
	body := `
const items = []
for (let i = 0; i < 40; i++) items.push(i)
const r = await pipeline(items, (i) => agent('a ' + i, { schema: i % 9 == 0 ? { type: 'object' } : undefined, stallMs: 50 }), (p, i) => agent('b ' + i + p))
for (let i = 0; i < 1e5; i++) {}
return r.length
`
	var ids []string
	for i := 0; i < 4; i++ {
		st, err := e.Start(StartRequest{Script: script(body)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, st.ID)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				id := ids[(i+w)%len(ids)]
				switch (i*7 + w) % 9 {
				case 0:
					e.Pause(id)
				case 1:
					e.Stop(id)
				case 2, 3:
					e.Resume(id)
				case 4:
					e.Restart(id)
				case 5:
					e.Runs()
				case 6:
					e.Start(StartRequest{ResumeFrom: id, Script: script(body + "// " + fmt.Sprint(i))})
				case 7:
					e.Save(id, ScopeUser, "")
				case 8:
					ctx, c := context.WithTimeout(context.Background(), time.Millisecond)
					e.Wait(ctx, id)
					c()
				}
				time.Sleep(time.Duration(i%3) * 300 * time.Microsecond)
			}
		}(w)
	}
	time.Sleep(3 * time.Second)
	close(stop)
	done := make(chan struct{})
	go func() { wg.Wait(); e.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		buf := make([]byte, 1<<20)
		t.Fatalf("deadlock:\n%s", buf[:runtime.Stack(buf, true)])
	}
	for _, id := range ids {
		st, _ := e.Run(id)
		if st.Status == StatusRunning || st.Running != 0 || st.Queued != 0 {
			t.Errorf("after Close: %s status %s running %d queued %d error %q", id, st.Status, st.Running, st.Queued, st.Error)
		}
		if st.Status == StatusFailed {
			t.Logf("%s failed: %s", id, st.Error)
		}
	}
}

// R14: a return value that JSON.stringify rejects and that has no string
// form. resultJSON's fallback v.String() panics inside finish, which runs
// in the loop goroutine's deferred function: nothing recovers it.
func TestReviewUnprintableResultCrashesProcess(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run("const o = Object.create(null)\no.self = o\nreturn o\n")
	t.Logf("status %s result %s error %q", st.Status, st.Result, st.Error)
}

// Things expected to hold (these pass).
func TestReviewHolds(t *testing.T) {
	// Concurrency cap with parallel nested in pipeline, and again on resume.
	h := newHarness(t, func(c *Config) { c.MaxConcurrent = 3; c.MaxAgents = 40 })
	var fail atomic.Bool
	fail.Store(true)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		time.Sleep(3 * time.Millisecond)
		if fail.Load() && strings.HasPrefix(req.Prompt, "n 0") {
			return AgentResult{}, errors.New("x")
		}
		return AgentResult{Text: "ok"}, nil
	}
	body := `
const r = await pipeline([0,1,2,3,4,5], (i) => parallel([0,1,2,3,4].map((j) => () => agent('n ' + i + ' ' + j))))
return r.flat().filter(Boolean).length
`
	st := h.run(body)
	eq(t, result(t, st), 25)
	if p := h.f.peak.Load(); p != 3 {
		t.Fatalf("peak %d", p)
	}
	fail.Store(false)
	h.f.peak.Store(0)
	h.e.Resume(st.ID)
	st = h.wait(st.ID)
	eq(t, result(t, st), 30)
	if p := h.f.peak.Load(); p != 3 {
		t.Fatalf("peak on resume %d", p)
	}
	// MaxAgents counts replayed calls too, and cannot be caught from a
	// promise callback either.
	h2 := newHarness(t, func(c *Config) { c.MaxAgents = 5 })
	st = h2.run(`
const out = []
for (let i = 0; i < 5; i++) out.push(await agent('k' + i))
if (args) { try { await Promise.all([1,2,3].map((i) => agent('extra ' + i).then((v) => v, () => 'caught'))) } catch (e) { return 'caught' } }
return out.length
`)
	eq(t, result(t, st), 5)
	st2, err := h2.e.Start(StartRequest{ResumeFrom: st.ID, Args: []byte(`1`)})
	if err != nil {
		t.Fatal(err)
	}
	st2 = h2.wait(st2.ID)
	if st2.Status != StatusFailed || !strings.Contains(st2.Error, "more than 5") || h2.f.count() != 5 {
		t.Fatalf("%+v spawns %d", st2, h2.f.count())
	}
	// A pause during a usage-limit wait interrupts the agent; resume runs it.
	h3 := newHarness(t, nil)
	var limited atomic.Bool
	limited.Store(true)
	h3.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		if limited.Load() {
			return AgentResult{}, &RateLimitError{RetryAfter: time.Hour}
		}
		return AgentResult{Text: "through"}, nil
	}
	st3, _ := h3.e.Start(StartRequest{Script: script("return await agent('q')")})
	waitFor(t, func() bool { a := h3.e.Agents(st3.ID); return len(a) == 1 && a[0].Status == AgentWaiting })
	h3.e.Pause(st3.ID)
	st3 = h3.wait(st3.ID)
	if st3.Status != StatusPaused || h3.e.Agents(st3.ID)[0].Status != AgentInterrupted {
		t.Fatalf("%+v", st3)
	}
	limited.Store(false)
	h3.e.Resume(st3.ID)
	eq(t, result(t, h3.wait(st3.ID)), "through")
	// Identical prompts in a fan-out that finish out of order replay to the
	// same positions.
	h4 := newHarness(t, nil)
	var c atomic.Int32
	h4.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		k := c.Add(1)
		time.Sleep(time.Duration(10-k) * 3 * time.Millisecond) // later calls finish first
		return AgentResult{Text: fmt.Sprint("r", k)}, nil
	}
	st4 := h4.run("return await parallel([1,2,3,4,5].map(() => () => agent('same')))")
	first := string(st4.Result)
	h4.e.Resume(st4.ID)
	st4 = h4.wait(st4.ID)
	if string(st4.Result) != first || st4.Replayed != 5 {
		t.Fatalf("%s then %s", first, st4.Result)
	}
}

// R15: stallMs is a script option, Heartbeat is "optional" for the harness.
// With a harness that never calls Heartbeat, any agent slower than stallMs
// is killed and restarted although it is working.
func TestReviewStallWithoutHeartbeat(t *testing.T) {
	h := newHarness(t, nil)
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		select {
		case <-time.After(100 * time.Millisecond): // working, not stalled
			return AgentResult{Text: "answer"}, nil
		case <-ctx.Done():
			return AgentResult{}, ctx.Err()
		}
	}
	st := h.run("return await agent('q', { stallMs: 40 })")
	if string(st.Result) != `"answer"` {
		t.Fatalf("result %s after %d spawns: %s", st.Result, h.f.count(), h.e.Agents(st.ID)[0].Error)
	}
}

// R16: Stop/Pause only interrupt JavaScript bytecode. A script inside one
// long native call (here a backtracking regular expression) is not stopped,
// and Close would wait for it.
func TestReviewStopDuringNativeCall(t *testing.T) {
	e, err := Open(Config{Spawner: &fake{}, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	st, err := e.Start(StartRequest{Script: script("await agent('x')\nreturn /(?=a)(a+)+b/.test('a'.repeat(40))\n")})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := e.Stop(st.ID); err != nil {
		t.Logf("stop: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.Wait(ctx, st.ID); err != nil {
		got, _ := e.Run(st.ID)
		t.Fatalf("5s after Stop the run is still %s (%v)", got.Status, err)
	}
	got, _ := e.Run(st.ID)
	t.Logf("status %s result %s", got.Status, got.Result)
}

// R17: a cyclic return value "completes" with the result "[object Object]".
func TestReviewCyclicResult(t *testing.T) {
	h := newHarness(t, nil)
	st := h.run("const o = { findings: ['a', 'b'] }\no.self = o\nreturn o\n")
	if st.Status == StatusCompleted && string(st.Result) == `"[object Object]"` {
		t.Fatalf("status %s, result %s: the findings are gone and nothing says why", st.Status, st.Result)
	}
}

// R18: a Spawner that, on cancellation, returns what the agent had written
// so far with a nil error (a common shape for a streaming harness). The
// engine journals the fragment as the finished answer and replays it.
func TestReviewPartialAnswerOnCancelIsReused(t *testing.T) {
	h := newHarness(t, nil)
	started := make(chan struct{}, 4)
	var cancelled atomic.Bool
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			cancelled.Store(true)
			return AgentResult{Text: "The three problems are: 1."}, nil // cut off
		case <-time.After(5 * time.Second):
			return AgentResult{Text: "the full answer"}, nil
		}
	}
	st, err := h.e.Start(StartRequest{Script: script("return await agent('analyse')\n")})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	h.e.Pause(st.ID)
	st = h.wait(st.ID)
	t.Logf("after pause: status %s, done %d, agent %s", st.Status, st.Done, h.e.Agents(st.ID)[0].Status)
	if st.Status == StatusPaused {
		h.e.Resume(st.ID)
		st = h.wait(st.ID)
	}
	if string(st.Result) != `"the full answer"` {
		t.Fatalf("status %s, result %s, replayed %d", st.Status, st.Result, st.Replayed)
	}
}

func TestReviewParseOddities(t *testing.T) {
	for name, src := range map[string]string{
		"multibyte before meta": "// 注释 éé 🎉\nexport const meta = { name: 'a', description: 'd é' }\nreturn 1\n",
		"crlf":                  "export const meta = {\r\n  name: 'a',\r\n  description: 'd'\r\n}\r\nreturn 1\r\n",
		"bom":                   "\ufeffexport const meta = { name: 'a', description: 'd' }\nreturn 1",
		"export in string":      "export const meta = { name: 'a', description: 'd' }\nreturn 'export const meta' + `export default`\n",
		"sourcemap comment":     "export const meta = { name: 'a', description: 'd' }\nreturn 1\n//# sourceMappingURL=/etc/hostname\n",
		"line comment at end":   "export const meta = { name: 'a', description: 'd' }\nreturn 1 // done",
	} {
		s, err := Parse(src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if s.Meta.Name != "a" {
			t.Errorf("%s: meta %+v", name, s.Meta)
		}
	}
	// Error positions.
	_, err := Parse("export const meta = { name: 'a', description: 'd' }; const x = ;\n")
	t.Logf("line 1 error: %v", err)
	_, err = Parse("export const meta = { name: 'a', description: 'd' }\r\n\r\nconst x = ;\r\n")
	t.Logf("crlf line 3 error: %v", err)
}

func TestReviewSchemaOddities(t *testing.T) {
	for name, raw := range map[string]string{
		"draft-07 $schema": `{"$schema":"http://json-schema.org/draft-07/schema#","type":"object"}`,
		"local $ref":       `{"type":"object","properties":{"a":{"$ref":"#/$defs/x"}},"$defs":{"x":{"type":"string"}}}`,
		"remote $ref":      `{"$ref":"https://example.com/s.json"}`,
		"recursive":        `{"type":"object","properties":{"child":{"$ref":"#"}}}`,
		"nullable type":    `{"type":["string","null"]}`,
		"definitions":      `{"type":"object","properties":{"a":{"$ref":"#/definitions/x"}},"definitions":{"x":{"type":"string"}}}`,
	} {
		rs, err := compileSchema([]byte(raw))
		if err != nil {
			t.Logf("%-18s compile error: %v", name, err)
			continue
		}
		_, verr := structured(rs, AgentResult{Text: `{"a":"s","child":{"child":{}}}`})
		t.Logf("%-18s ok; object answer: %v", name, verr)
	}
	for _, text := range []string{
		"Here: {\"a\":1} and also {\"b\":2}",
		"Use {x} as a placeholder. Result: {\"files\":[]}",
		"```js\nconsole.log(1)\n```\nthen\n```json\n{\"files\":[\"a\"]}\n```",
		"{\"note\":\"a } brace\"} trailing words",
		"42",
		"[1,2] and {\"a\":1}",
	} {
		t.Logf("%q -> %s", text, jsonValues(text))
	}
}

// R7b: Resume racing Close, many runs at once to widen the window.
func TestReviewResumeRacesClose(t *testing.T) {
	for i := 0; i < 150; i++ {
		f := &fake{}
		var live atomic.Int32
		f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
			live.Add(1)
			defer live.Add(-1)
			<-ctx.Done()
			return AgentResult{}, ctx.Err()
		}
		dir := t.TempDir()
		e, err := Open(Config{Spawner: f, Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for k := 0; k < 16; k++ {
			st, err := e.Start(StartRequest{Script: script("if (args) await agent('x')\nreturn 1\n")})
			if err != nil {
				t.Fatal(err)
			}
			e.Wait(context.Background(), st.ID)
			ids = append(ids, st.ID)
		}
		var wg sync.WaitGroup
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.Start(StartRequest{ResumeFrom: id, Args: []byte(`1`)})
			}()
		}
		runtime.Gosched()
		e.Close()
		wg.Wait()
		time.Sleep(5 * time.Millisecond)
		for _, st := range e.Runs() {
			if st.Status == StatusRunning {
				t.Fatalf("iteration %d: Close returned, run %s is running with %d agent(s) alive", i, st.ID, live.Load())
			}
		}
	}
}

// A run that was interrupted by the end of the program shows its agents
// and true counts in the next engine: they come from the journal.
func TestAgentsAndCountsAfterReopen(t *testing.T) {
	h := newHarness(t, nil)
	g := newGate()
	h.f.answer = g.answer
	g.hold("c")
	st, err := h.e.Start(StartRequest{Script: script("phase('One')\nconst a = await agent('a', { label: 'first' })\nphase('Two')\nreturn await parallel([() => agent('b'), () => agent('c')])\n")})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return firstRun(h.e, st.ID).Done == 2 })
	// The program dies: run.json still says running, with the counts of
	// the start. (Copy the folder, as this process holds the run's lock.)
	dir2 := filepath.Join(t.TempDir(), "runs")
	if err := os.CopyFS(dir2, os.DirFS(filepath.Join(h.dir, "runs"))); err != nil {
		t.Fatal(err)
	}
	e2, err := Open(Config{Spawner: h.f, Dir: dir2})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	got, _ := e2.Run(st.ID)
	if got.Status != StatusPaused || got.Agents != 3 || got.Done != 2 || got.Running != 0 {
		t.Fatalf("%+v", got)
	}
	if got.ScriptPath != filepath.Join(dir2, st.ID, scriptFile) {
		t.Fatalf("script path %s", got.ScriptPath)
	}
	rows := e2.Agents(st.ID)
	if len(rows) != 3 || rows[0].Label != "first" || rows[0].Status != AgentDone || rows[0].Phase != "One" ||
		rows[1].Status != AgentDone || rows[2].Status != AgentInterrupted || rows[2].Prompt != "c" {
		t.Fatalf("%+v", rows)
	}
	for _, p := range got.Phases {
		if (p.Title == "One" && p.Done != 1) || (p.Title == "Two" && (p.Agents != 2 || p.Done != 1)) {
			t.Fatalf("%+v", got.Phases)
		}
	}
	g.release("c")
	h.e.Stop(st.ID)
}

// A run started by another engine on the same Dir is seen, and one it
// forgot is gone.
func TestEnginesShareADir(t *testing.T) {
	h := newHarness(t, nil)
	e2, err := Open(Config{Spawner: h.f, Dir: filepath.Join(h.dir, "runs")})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	st := h.run("return await agent('q')")
	got, ok := e2.Run(st.ID)
	if !ok || got.Status != StatusCompleted || len(e2.Runs()) != 1 || len(e2.Agents(st.ID)) != 1 {
		t.Fatalf("%v %+v", ok, got)
	}
	// The second engine resumes it; the first sees the new state and
	// continues the numbering.
	if _, err := e2.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	e2.Wait(context.Background(), st.ID)
	if got = firstRun(h.e, st.ID); got.Execution != 2 || got.Replayed != 1 {
		t.Fatalf("%+v", got)
	}
	if st, err = h.e.Resume(st.ID); err != nil || st.Execution != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	h.wait(st.ID)
	if err := e2.Forget(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.e.Run(st.ID); ok || len(h.e.Runs()) != 0 {
		t.Fatal("the forgotten run is still listed by the other engine")
	}
}

// The answer is the JSON value that fits the schema, not the first brace.
func TestStructuredAnswerInProse(t *testing.T) {
	rs, err := compileSchema([]byte(`{"type":"object","properties":{"files":{"type":"array"}},"required":["files"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]string{
		"Use {x} as a placeholder. Result: {\"files\":[]}":                              `{"files":[]}`,
		"The input was {\"a\":1}. My answer:\n```json\n{\"files\":[\"a\"]}\n```\nDone.": `{"files":["a"]}`,
		"{\"files\":[\"}\"]} trailing words":                                            `{"files":["}"]}`,
		"First {\"files\":[1]} then corrected {\"files\":[2]}":                          `{"files":[2]}`,
	} {
		got, err := structured(rs, AgentResult{Text: text})
		if err != nil || string(got) != want {
			t.Errorf("%q: %s %v", text, got, err)
		}
	}
	if _, err := structured(rs, AgentResult{Text: "see {\"a\":1}"}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("%v", err)
	}
	if _, err := structured(rs, AgentResult{Text: "no json here"}); err == nil || !strings.Contains(err.Error(), "no JSON was found") {
		t.Errorf("%v", err)
	}
}

// Positions on the script's first line are the script's own.
func TestFirstLineColumns(t *testing.T) {
	_, err := Parse("export const meta = { name: 'a', description: 'd' }; const x = ;\n")
	if err == nil || !strings.Contains(err.Error(), "Line 1:64") {
		t.Fatalf("%v", err)
	}
	h := newHarness(t, nil)
	st, _ := h.e.Start(StartRequest{Script: "export const meta = { name: 'a', description: 'd' }; null.x\n"})
	if st = h.wait(st.ID); !strings.Contains(st.Error, "workflow.js:1:5") {
		t.Fatalf("%q", st.Error)
	}
}
