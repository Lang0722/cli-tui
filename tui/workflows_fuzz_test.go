package tui

import (
	"fmt"
	"math/rand"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"agenttui/protocol"
)

var wfFuzzNames = []string{"audit", "survey-items", "界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界界", "emoji 🙂🙂👩‍👩‍👧",
	strings.Repeat("long-name-", 30), "", "a\tb", "\x1b[31mred\x1b[m", "x\ny"}

func (f *fuzzer) wfRun() protocol.WorkflowRun {
	r := f.r
	run := protocol.WorkflowRun{ID: f.id("wf"), Name: f.pick(wfFuzzNames), Description: f.pick(fuzzTexts),
		Status: f.pick([]string{protocol.WorkflowRunning, protocol.WorkflowRunning, protocol.WorkflowPaused, protocol.WorkflowStopped, protocol.WorkflowCompleted, protocol.WorkflowFailed, "", "bogus"}),
		Error:  f.pick([]string{"", "", f.pick(fuzzTexts)}),
		Agents: r.Intn(500) - 2, Running: r.Intn(20) - 1, Queued: r.Intn(300), Done: r.Intn(500) - 2, Failed: r.Intn(30) - 1, Replayed: r.Intn(10),
		Tokens:    int64(r.Intn(3e6)),
		Resumable: r.Intn(2) == 0, Execution: r.Intn(4), Restarted: r.Intn(4) == 0,
	}
	if r.Intn(4) > 0 {
		run.StartedAt = time.Now().Add(-time.Duration(r.Intn(1e6)) * time.Second)
		run.UpdatedAt = run.StartedAt.Add(time.Duration(r.Intn(1e5)-100) * time.Second)
		run.FinishedAt = run.StartedAt.Add(time.Duration(r.Intn(1e5)-100) * time.Second)
	}
	for i := r.Intn(40) - 25; i > 0; i-- {
		run.Phases = append(run.Phases, protocol.WorkflowPhase{Title: f.pick(wfFuzzNames), Detail: f.pick(fuzzTexts),
			Agents: r.Intn(50) - 2, Running: r.Intn(5) - 1, Done: r.Intn(60) - 2, Failed: r.Intn(60) - 2})
	}
	return run
}

func (f *fuzzer) wfAgents() []protocol.WorkflowAgent {
	r := f.r
	var out []protocol.WorkflowAgent
	for i := r.Intn(60) - 10; i > 0; i-- {
		out = append(out, protocol.WorkflowAgent{Seq: r.Intn(300) - 2, Label: f.pick(wfFuzzNames), Phase: f.pick(wfFuzzNames),
			Status:   f.pick([]string{protocol.WorkflowAgentQueued, protocol.WorkflowAgentRunning, protocol.WorkflowAgentWaiting, protocol.WorkflowAgentDone, protocol.WorkflowAgentFailed, protocol.WorkflowAgentInterrupted, ""}),
			Replayed: r.Intn(5) == 0, ThreadID: f.pick([]string{"", f.id("t"), "nope"}), Error: f.pick([]string{"", f.pick(fuzzTexts)})})
	}
	return out
}

func (f *fuzzer) wfEvent() (protocol.Event, string) {
	r := f.r
	var e protocol.EventMsg
	switch r.Intn(10) {
	case 0, 1, 2, 3, 4:
		e = protocol.WorkflowUpdated{Run: f.wfRun(), Agents: f.wfAgents(), Reset: r.Intn(5) == 0,
			Logs: strings.Split(strings.Repeat(f.pick(fuzzTexts)+"|", r.Intn(4)), "|"), Warning: f.pick([]string{"", "", "", "big"})}
	case 5, 6:
		var runs []protocol.WorkflowRun
		for i := r.Intn(6); i > 0; i-- {
			runs = append(runs, f.wfRun())
		}
		var saved []protocol.SavedWorkflow
		for i := r.Intn(9); i > 0; i-- {
			saved = append(saved, protocol.SavedWorkflow{Name: f.pick(wfFuzzNames), Description: f.pick(fuzzTexts), Scope: f.pick([]string{"user", "project", ""}), Error: f.pick([]string{"", "bad"})})
		}
		e = protocol.WorkflowList{Runs: runs, Saved: saved, RunID: f.pick([]string{"", f.id("wf")}), Agents: f.wfAgents(), Logs: []string{f.pick(fuzzTexts)}}
	case 7:
		var runs []protocol.WorkflowRun
		for i := r.Intn(4); i > 0; i-- {
			runs = append(runs, f.wfRun())
		}
		e = protocol.SessionConfigured{Model: "gpt-5", Cwd: "/home/u/p", SessionID: f.id("s"), Workflows: runs, Resumed: r.Intn(3) == 0,
			InitialMessages: []protocol.EventMsg{protocol.UserMessage{Message: "earlier"}, protocol.WorkflowUpdated{Run: f.wfRun(), Agents: f.wfAgents(), Reset: true}}}
	case 8:
		e = protocol.ThreadStarted{ThreadID: f.id("t"), Path: "/root/wf/1-a"}
	default:
		e = protocol.ThreadClosed{ThreadID: f.id("t")}
	}
	session := ""
	if r.Intn(8) == 0 {
		session = f.id("s")
	}
	if sc, ok := e.(protocol.SessionConfigured); ok {
		session = sc.SessionID
	}
	return protocol.Event{Session: session, Msg: e}, fmt.Sprintf("event %T %+v", e, e)
}

var wfFuzzKeys = []string{"enter", "enter", "esc", "up", "down", "down", "pgup", "pgdown", "home", "end", "p", "r", "x", "R", "s", "S", "f", "f", "?", "ctrl+c", "tab", "j", "k", "g", "G", "space", "alt+left", "alt+right"}

func TestWorkflowOverlayFuzz(t *testing.T) {
	seeds, steps := 300, 400
	if n, err := strconv.Atoi(os.Getenv("FUZZ_SEEDS")); err == nil {
		seeds = n
	}
	first := int64(1)
	if s, err := strconv.ParseInt(os.Getenv("FUZZ_SEED"), 10, 64); err == nil {
		first, seeds = s, 1
	}
	for s := first; s < first+int64(seeds); s++ {
		wfFuzzOne(t, s, steps)
		if t.Failed() {
			return
		}
	}
}

func wfFuzzOne(t *testing.T, seed int64, steps int) {
	t.Helper()
	f := &fuzzer{t: t, r: rand.New(rand.NewSource(seed)), m: newTestModel()}
	f.m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	f.m.handleEvent(protocol.Event{Msg: protocol.SessionConfigured{Model: "gpt-5", Cwd: "/home/u/p", SessionID: "s0"}})
	defer func() {
		if p := recover(); p != nil {
			tail := f.log
			if len(tail) > 12 {
				tail = tail[len(tail)-12:]
			}
			t.Fatalf("seed %d: panic: %v\nlast steps:\n  %s\n%s", seed, p, strings.Join(tail, "\n  "), debug.Stack())
		}
	}()
	for i := 0; i < steps; i++ {
		var msg tea.Msg
		var desc string
		r := f.r
		switch n := r.Intn(100); {
		case n < 30:
			k := f.pick(wfFuzzKeys)
			msg, desc = keyNamed(k), "key "+k
		case n < 40:
			if f.m.wf.view == nil && r.Intn(2) == 0 {
				f.m.runCommand("workflows", "")
				f.check()
				desc = "open /workflows"
			} else {
				f.typeText("/workflows\n")
				desc = "type /workflows"
			}
		case n < 50:
			w, h := 1+r.Intn(160), 1+r.Intn(60)
			if r.Intn(3) > 0 {
				w, h = 20+r.Intn(140), 8+r.Intn(50)
			}
			msg, desc = tea.WindowSizeMsg{Width: w, Height: h}, fmt.Sprintf("resize %dx%d", w, h)
		case n < 52:
			msg, desc = tea.PasteMsg{Content: "pasted"}, "paste"
		case n < 54:
			msg, desc = tea.MouseWheelMsg{Button: tea.MouseWheelUp}, "wheel"
		case n < 56:
			msg, desc = tickMsg{}, "tick"
		case n < 66:
			e, d := f.event()
			msg, desc = backendMsg{e}, d
		default:
			e, d := f.wfEvent()
			msg, desc = backendMsg{e}, d
		}
		f.log = append(f.log, desc)
		f.apply(msg)
		if t.Failed() {
			t.Logf("seed %d step %d", seed, i)
			return
		}
	}
}
