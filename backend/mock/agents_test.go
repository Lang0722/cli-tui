package mock

import (
	"context"
	"strings"
	"testing"
	"time"

	"agenttui/protocol"
)

// The "agents" demo spawns two threads, asks for an approval on the
// worker's thread, waits for both and closes one.
func TestAgentsDemo(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	b.Submit(bg, protocol.UserInput{Text: "use subagents"})
	threads := map[string]bool{}
	var collab []protocol.CollabToolCall
	closed := 0
	deadline := time.After(20 * time.Second)
	for {
		select {
		case e := <-b.Events():
			switch m := e.Msg.(type) {
			case protocol.ThreadStarted:
				threads[m.ThreadID] = true
			case protocol.ExecApprovalRequest:
				if e.Thread == "" || !threads[e.Thread] {
					t.Fatalf("approval not on a subagent thread: %q", e.Thread)
				}
				b.Submit(bg, protocol.ExecApproval{CallID: m.CallID, Decision: protocol.DecisionApproved, ThreadID: e.Thread})
			case protocol.CollabToolCall:
				collab = append(collab, m)
			case protocol.ThreadClosed:
				closed++
			case protocol.TaskComplete:
				if e.Thread != "" {
					continue
				}
				if len(threads) != 2 || closed != 1 {
					t.Fatalf("threads=%d closed=%d", len(threads), closed)
				}
				var wait *protocol.CollabToolCall
				for i := range collab {
					if collab[i].Tool == protocol.CollabWait && collab[i].Status == protocol.CollabCompleted {
						wait = &collab[i]
					}
				}
				if wait == nil || len(wait.AgentsStates) != 2 {
					t.Fatalf("wait end: %+v", wait)
				}
				for id, st := range wait.AgentsStates {
					if st.Status != protocol.AgentCompleted || st.Message == "" {
						t.Errorf("%s: %+v", id, st)
					}
				}
				return
			}
		case <-deadline:
			t.Fatalf("demo didn't finish: threads=%v collab=%d", threads, len(collab))
		}
	}
}

// Each helper has its own background terminals (Codex: a process manager
// per thread): their events carry its thread, closing a helper kills its
// terminals before ThreadClosed, /stop on one thread leaves the others'
// alone, and SessionConfigured lists each with its thread.
func TestSubagentTerminalsPerThread(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	bg := context.Background()
	b.Submit(bg, protocol.UserInput{Text: "use subagents"})
	nick := map[string]string{}
	running := map[string]string{} // thread -> process id
	ended := map[string]bool{}     // thread ended its terminal
	var robie, bob string
	next := func(what string, ok func(protocol.Event) bool) {
		t.Helper()
		deadline := time.After(20 * time.Second)
		for {
			select {
			case e := <-b.Events():
				switch m := e.Msg.(type) {
				case protocol.ThreadStarted:
					nick[m.ThreadID] = m.Nickname
					if m.Nickname == "Robie" {
						robie = m.ThreadID
					} else {
						bob = m.ThreadID
					}
				case protocol.ExecApprovalRequest:
					b.Submit(bg, protocol.ExecApproval{CallID: m.CallID, Decision: protocol.DecisionApproved, ThreadID: e.Thread})
				case protocol.ExecCommandBegin:
					if m.Source == protocol.SourceUnifiedExecStartup {
						if e.Thread == "" {
							t.Errorf("a helper's command on the main thread: %v", m.Command)
						}
						running[e.Thread] = m.ProcessID
					}
				case protocol.ExecCommandEnd:
					if m.Source == protocol.SourceUnifiedExecStartup {
						ended[e.Thread] = true
					}
				case protocol.ThreadClosed:
					if m.ThreadID != robie {
						t.Errorf("closed %s", nick[m.ThreadID])
					}
					if !ended[robie] {
						t.Error("Robie closed before his indexer's end was sent")
					}
				}
				if ok(e) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	next("the turn's end", func(e protocol.Event) bool { return e.Thread == "" && is[protocol.TaskComplete](e) })
	if running[robie] == "" || running[bob] == "" {
		t.Fatalf("helpers' terminals: %v", running)
	}
	if ended[bob] {
		t.Fatal("Bob's watcher ended with his task")
	}
	l, _ := b.target("", false)
	b.mu.Lock()
	list := backgroundTerminalsLocked(l)
	b.mu.Unlock()
	if len(list) != 1 || list[0].ThreadID != bob || list[0].ProcessID != running[bob] {
		t.Fatalf("listed: %+v", list)
	}
	// /stop on main leaves Bob's watcher; on Bob's thread it kills it.
	b.Submit(bg, protocol.CleanBackgroundTerminals{})
	time.Sleep(300 * time.Millisecond)
	if ended[bob] {
		t.Fatal("main's /stop killed Bob's watcher")
	}
	b.Submit(bg, protocol.CleanBackgroundTerminals{ThreadID: bob})
	next("Bob's watcher's end", func(e protocol.Event) bool {
		end, ok := e.Msg.(protocol.ExecCommandEnd)
		return ok && e.Thread == bob && end.ProcessID == running[bob]
	})
	// Input to Bob's thread runs the tools on his manager.
	b.Submit(bg, protocol.UserInput{Text: "exec echo from-bob", ThreadID: bob})
	next("Bob's exec", func(e protocol.Event) bool {
		end, ok := e.Msg.(protocol.ExecCommandEnd)
		return ok && e.Thread == bob && strings.Contains(end.AggregatedOutput, "from-bob")
	})
}
