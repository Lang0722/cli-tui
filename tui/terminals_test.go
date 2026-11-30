package tui

import (
	"fmt"
	"strings"
	"testing"

	"agenttui/protocol"
)

func bgBegin(call, pid, cmd string) protocol.ExecCommandBegin {
	return protocol.ExecCommandBegin{CallID: call, Command: []string{"bash", "-lc", cmd}, Source: protocol.SourceUnifiedExecStartup, ProcessID: pid}
}

func bgEnd(call, pid string, code int, out string) protocol.ExecCommandEnd {
	return protocol.ExecCommandEnd{CallID: call, ExitCode: code, AggregatedOutput: out, Source: protocol.SourceUnifiedExecStartup, ProcessID: pid}
}

// A command still running when the turn ends: its cell is committed as
// "Started", the footer counts it, and its exit prints a "Ran" cell.
func TestBackgroundTerminalLifecycle(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	printedPlain(m)
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "1001", "npm run dev"))
	ev(m, protocol.ExecCommandOutputDelta{CallID: "c1", Chunk: "> dev\n\x1b[32mready\x1b[0m on :3000\n"})
	if v := plainView(m); !strings.Contains(v, "Running npm run dev") || !strings.Contains(v, "ready on :3000") ||
		!strings.Contains(v, "esc to interrupt) · 1 background terminal running · /ps to view · /stop to close") {
		t.Fatalf("live view:\n%s", v)
	}
	ev(m, protocol.AgentMessage{Message: "The dev server is running."})
	ev(m, protocol.TaskComplete{})
	out := printedPlain(m)
	if !strings.Contains(out, "• Started npm run dev") || strings.Contains(out, "ready on") || strings.Contains(out, "Ran") {
		t.Fatalf("scrollback after the turn:\n%s", out)
	}
	v := plainView(m)
	if !strings.Contains(v, "\n  1 background terminal running · /ps to view · /stop to close\n") {
		t.Fatalf("idle footer:\n%s", v)
	}

	// Output keeps coming outside the turn: /ps shows the last lines.
	ev(m, protocol.ExecCommandOutputDelta{CallID: "c1", Chunk: "GET / 200\nGET /a 200\nGET /b 404\nGET /c"})
	m.runCommand("ps", "")
	out = printedPlain(m)
	want := "/ps\nBackground terminals\n\n  • npm run dev\n    ↳ GET /a 200\n      GET /b 404\n      GET /c"
	if !strings.HasSuffix(strings.TrimRight(out, "\n"), want) {
		t.Fatalf("/ps:\n%s\nwant\n%s", out, want)
	}

	// The exit, with no turn running: a cell of its own.
	ev(m, bgEnd("c1", "1001", 1, "boom\n"))
	out = printedPlain(m)
	if !strings.Contains(out, "• Ran npm run dev") || !strings.Contains(out, "boom") {
		t.Fatalf("late exit:\n%s", out)
	}
	if len(m.terminals) != 0 || len(m.execByID) != 0 {
		t.Fatalf("still tracked: %v %v", m.terminals, m.execByID)
	}
	if v := plainView(m); strings.Contains(v, "background terminal") {
		t.Fatalf("footer after the exit:\n%s", v)
	}
	m.runCommand("ps", "")
	if out := printedPlain(m); !strings.Contains(out, "  • No background terminals running.") {
		t.Fatalf("empty /ps:\n%s", out)
	}
	// The committed "Started" cell stays as it was on reflow.
	var started int
	for _, c := range m.committed {
		if strings.Contains(cellsText(m, []Cell{c}), "Started npm run dev") {
			started++
		}
	}
	if started != 1 {
		t.Fatalf("started cells %d", started)
	}
}

// An interrupt fails ordinary commands but leaves background terminals
// running; the next command commits the running one.
func TestBackgroundTerminalSurvivesInterrupt(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "7", "sleep 100"))
	ev(m, protocol.TurnAborted{Reason: "interrupted"})
	out := printedPlain(m)
	if !strings.Contains(out, "• Started sleep 100") || strings.Contains(out, "Ran sleep") {
		t.Fatalf("after the interrupt:\n%s", out)
	}
	if len(m.terminals) != 1 || m.execByID["c1"] == nil {
		t.Fatal("the terminal was forgotten")
	}
	// Next turn: a command ends while another streams its answer.
	ev(m, protocol.TaskStarted{})
	ev(m, protocol.AgentMessageDelta{Delta: "Checking "})
	ev(m, bgEnd("c1", "7", 137, ""))
	if out := printedPlain(m); strings.Contains(out, "Ran sleep") {
		t.Fatalf("the exit cut into the streaming answer:\n%s", out)
	}
	ev(m, protocol.AgentMessage{Message: "Checking it."})
	out = printedPlain(m)
	if i, j := strings.Index(out, "Checking it."), strings.Index(out, "• Ran sleep 100"); i < 0 || j < i {
		t.Fatalf("order:\n%s", out)
	}
}

// A begin outside a turn only counts the terminal (Codex); /stop kills
// them all and forgets them, and their exits still print.
func TestStopTerminals(t *testing.T) {
	m, be := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s", BackgroundTerminals: []protocol.BackgroundTerminal{
		{ProcessID: "5", CallID: "c5", Command: []string{"bash", "-lc", "tail -f log"}, RecentOutput: "a\nb\nc\nd\n"},
	}})
	ev(m, bgBegin("c6", "6", "python -m http.server"))
	if len(m.active) != 0 || len(m.terminals) != 2 {
		t.Fatalf("active %d terminals %d", len(m.active), len(m.terminals))
	}
	m.runCommand("ps", "")
	if out := printedPlain(m); !strings.Contains(out, "  • tail -f log\n    ↳ b\n      c\n      d\n  • python -m http.server") {
		t.Fatalf("/ps:\n%s", out)
	}
	if v := plainView(m); !strings.Contains(v, "2 background terminals running") {
		t.Fatalf("footer:\n%s", v)
	}
	m.runCommand("cd", "/tmp")
	if out := printedPlain(m); !strings.Contains(out, idlePrimaryMsg) {
		t.Fatalf("/cd allowed:\n%s", out)
	}
	m.runCommand("clean", "")
	if out := printedPlain(m); !strings.Contains(out, "• Stopping all background terminals.") {
		t.Fatalf("/stop:\n%s", out)
	}
	if op, ok := be.ops[len(be.ops)-1].(protocol.CleanBackgroundTerminals); !ok || op.SessionID != "s" {
		t.Fatalf("op %#v", be.ops[len(be.ops)-1])
	}
	if len(m.terminals) != 0 {
		t.Fatal("not forgotten")
	}
	ev(m, protocol.ExecCommandEnd{CallID: "c5", ExitCode: 137, Source: protocol.SourceUnifiedExecStartup, ProcessID: "5", Command: []string{"bash", "-lc", "tail -f log"}})
	ev(m, bgEnd("c6", "6", 137, ""))
	out := printedPlain(m)
	if !strings.Contains(out, "• Ran tail -f log") || !strings.Contains(out, "• Ran python -m http.server") {
		t.Fatalf("exits:\n%s", out)
	}
}

// Polls show "Waiting for background terminal" with the command; the
// transcript (not the scrollback) gets the wait and interaction cells.
func TestTerminalInteractions(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "1", "cat"))
	ev(m, bgBegin("c2", "2", "make test"))
	ev(m, protocol.TerminalInteraction{CallID: "c2", ProcessID: "2"})
	v := plainView(m)
	if !strings.Contains(v, "Waiting for background terminal (") || !strings.Contains(v, "  └ make test") {
		t.Fatalf("status:\n%s", v)
	}
	ev(m, protocol.TerminalInteraction{CallID: "c2", ProcessID: "2"}) // the same streak
	ev(m, protocol.TerminalInteraction{CallID: "c1", ProcessID: "1", Stdin: "hello\nworld\n"})
	ev(m, protocol.TerminalInteraction{CallID: "c1", ProcessID: "1"})
	ev(m, protocol.TaskComplete{})
	out := printedPlain(m)
	if strings.Contains(out, "Waited") || strings.Contains(out, "Interacted") {
		t.Fatalf("in scrollback:\n%s", out)
	}
	var tr []string
	for _, c := range m.committed {
		if _, ok := c.(interactionCell); ok {
			tr = append(tr, strings.TrimSpace(sanitize(renderLines(detailLines(c, 80, m.st)))))
		}
	}
	// A write to another process does not end the streak (Codex).
	want := []string{
		"↳ Interacted with background terminal · cat\n  └ hello\n    world",
		"• Waited for background terminal · make test",
		"• Waited for background terminal · cat",
	}
	if strings.Join(tr, "\n--\n") != strings.Join(want, "\n--\n") {
		t.Fatalf("transcript cells:\n%s", strings.Join(tr, "\n--\n"))
	}
	if m.statusHeader == "Waiting for background terminal" {
		t.Fatal("status not restored")
	}
	// Outside a turn interactions are ignored.
	ev(m, protocol.TerminalInteraction{CallID: "c1", ProcessID: "1"})
	if m.wait != nil {
		t.Fatal("a wait outside a turn")
	}
}

func TestPsTruncation(t *testing.T) {
	m, _ := agentModel()
	var procs []psProc
	for i := 0; i < 18; i++ {
		procs = append(procs, psProc{command: strings.Repeat("x", 90)})
	}
	procs[0].command = "printf 'a\nb'"
	lines := psCell{procs: procs}.Lines(40, m.st)
	got := sanitize(renderLines(lines))
	if !strings.Contains(got, "  • printf 'a↵b'\n") || !strings.Contains(got, "  • xxxxxxxxxxxxxxxxxxxxxxxxxxxxxx [...]\n") ||
		!strings.HasSuffix(strings.TrimRight(got, "\n"), "  • ... and 2 more running") {
		t.Fatalf("/ps:\n%s", got)
	}
	for _, l := range lines {
		if l.Width() > 40 {
			t.Fatalf("too wide: %q", l.Plain())
		}
	}
}

// Resuming a session whose command still runs: the history shows it as
// "Started", the list comes from session_configured, and its exit later
// prints the "Ran" cell.
func TestResumeWithBackgroundTerminal(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s2", Resumed: true,
		BackgroundTerminals: []protocol.BackgroundTerminal{{ProcessID: "9", CallID: "c9", Command: []string{"bash", "-lc", "npm run dev"}}},
		InitialMessages: []protocol.EventMsg{
			protocol.UserMessage{Message: "start it"},
			protocol.TaskStarted{},
			bgBegin("c8", "8", "make build"), // an earlier command with the same id space
			bgEnd("c8", "8", 0, "built\n"),
			bgBegin("c9", "9", "npm run dev"),
			protocol.TaskComplete{},
		}})
	out := printedPlain(m)
	if !strings.Contains(out, "• Ran make build") || !strings.Contains(out, "• Started npm run dev") {
		t.Fatalf("replay:\n%s", out)
	}
	if len(m.terminals) != 1 || m.terminals[0].key != "9" {
		t.Fatalf("terminals %+v", m.terminals)
	}
	ev(m, bgEnd("c9", "9", 0, "bye\n"))
	if out := printedPlain(m); !strings.Contains(out, "• Ran npm run dev") || !strings.Contains(out, "bye") {
		t.Fatalf("exit:\n%s", out)
	}
	if len(m.terminals) != 0 {
		t.Fatal("still listed")
	}
}

func transcriptText(m *model) string {
	var b strings.Builder
	for _, c := range m.committed {
		b.WriteString(sanitize(renderLines(detailLines(c, 100, m.st))))
		b.WriteString("\n")
	}
	return b.String()
}

// A wait streak is written out before the answer that follows it
// (Codex's prepare_assistant_message), and dropped on an interrupt.
func TestWaitStreakAroundAnswers(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "1", "make test"))
	ev(m, protocol.TerminalInteraction{CallID: "c1", ProcessID: "1"})
	ev(m, protocol.AgentMessageDelta{Delta: "Still running.\n"})
	ev(m, protocol.AgentMessage{Message: "Still running.\n"})
	ev(m, protocol.TaskComplete{})
	tr := transcriptText(m)
	if w, a := strings.Index(tr, "Waited for background terminal"), strings.Index(tr, "Still running."); w < 0 || a < 0 || w > a {
		t.Fatalf("transcript:\n%s", tr)
	}

	ev(m, protocol.TaskStarted{})
	ev(m, protocol.TerminalInteraction{CallID: "c1", ProcessID: "1"})
	ev(m, protocol.TurnAborted{Reason: "interrupted"})
	if m.wait != nil || m.statusHeader == "Waiting for background terminal" {
		t.Fatal("the wait survived the interrupt")
	}
	if n := strings.Count(transcriptText(m), "Waited for background terminal"); n != 1 {
		t.Fatalf("%d wait cells", n)
	}
}

// A "!" command still running when the turn completes is not failed: its
// end comes later, as a cell of its own.
func TestShellCommandOutlivesTurn(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	printedPlain(m)
	ev(m, protocol.TaskStarted{})
	ev(m, protocol.ExecCommandBegin{CallID: "u1", Command: []string{"bash", "-lc", "sleep 2; echo second"}, Source: protocol.SourceUserShell})
	ev(m, protocol.TaskComplete{})
	if out := printedPlain(m); strings.Contains(out, "(no output)") {
		t.Fatalf("failed at the turn's end:\n%s", out)
	}
	ev(m, protocol.ExecCommandEnd{CallID: "u1", Command: []string{"bash", "-lc", "sleep 2; echo second"}, AggregatedOutput: "second\n", Source: protocol.SourceUserShell})
	out := printedPlain(m)
	if !strings.Contains(out, "sleep 2; echo second") || !strings.Contains(out, "second") || strings.Contains(out, "You ran \n") {
		t.Fatalf("late end:\n%s", out)
	}
	if len(m.execByID) != 0 {
		t.Fatalf("still tracked: %v", m.execByID)
	}
}

func TestPsNarrow(t *testing.T) {
	m, _ := agentModel()
	for _, procs := range [][]psProc{nil, {{command: "npm run dev", recent: []string{"listening on :3000"}}}} {
		for w := 1; w <= 20; w++ {
			for _, l := range (psCell{procs: procs}).Lines(w, m.st) {
				if l.Width() > w {
					t.Fatalf("width %d: %q", w, l.Plain())
				}
			}
		}
	}
}

// A replayed command the backend no longer runs (it died with an earlier
// backend) is not waited for.
func TestReplayForgetsGoneTerminal(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s2", Resumed: true,
		InitialMessages: []protocol.EventMsg{protocol.TaskStarted{}, bgBegin("c9", "9", "npm run dev"), protocol.TaskComplete{}}})
	if len(m.execByID) != 0 || len(m.terminals) != 0 {
		t.Fatalf("tracked %v %v", m.execByID, m.terminals)
	}
}

// Each thread has its own terminals (Codex: a process manager per
// thread, a list per ChatWidget): the footer, /ps and /stop are about the
// thread on screen, process IDs may repeat across threads, and closing a
// subagent forgets its terminals.
func TestTerminalsPerThread(t *testing.T) {
	m, be := agentModel()
	evIn(m, "", protocol.SessionConfigured{Model: "m", SessionID: "s1"})
	evIn(m, "", protocol.TaskStarted{})
	evIn(m, "", bgBegin("c1", "1000", "npm run dev"))
	evIn(m, "", protocol.ThreadStarted{ThreadID: "r1", Nickname: "Robie"})
	evIn(m, "r1", protocol.TaskStarted{})
	evIn(m, "r1", bgBegin("c2", "1000", "cargo watch")) // same id, other manager
	evIn(m, "r1", protocol.TaskComplete{})
	if v := plainView(m); !strings.Contains(v, "1 background terminal running") {
		t.Fatalf("main footer:\n%s", v)
	}
	m.showThread("r1")
	printedPlain(m)
	m.runCommand("ps", "")
	if out := printedPlain(m); !strings.Contains(out, "• cargo watch") || strings.Contains(out, "npm run dev") {
		t.Fatalf("/ps in Robie's thread:\n%s", out)
	}
	m.runCommand("stop", "")
	var stop protocol.CleanBackgroundTerminals
	for _, op := range be.ops {
		if o, ok := op.(protocol.CleanBackgroundTerminals); ok {
			stop = o
		}
	}
	if stop.ThreadID != "r1" || stop.SessionID != "s1" || len(m.terminals) != 0 {
		t.Fatalf("/stop in Robie's thread: %+v, left %d", stop, len(m.terminals))
	}
	m.showThread("")
	if len(m.terminals) != 1 || m.terminals[0].command != "npm run dev" {
		t.Fatal("/stop in Robie's thread touched main's terminals")
	}
	// Main's end does not end Robie's process with the same id.
	evIn(m, "r1", bgBegin("c3", "1000", "sleep 100"))
	evIn(m, "", bgEnd("c1", "1000", 0, ""))
	if len(m.terminals) != 0 || len(m.agents.byID["r1"].convo.terminals) != 1 {
		t.Fatal("an end ended another thread's process")
	}
	evIn(m, "", protocol.ThreadClosed{ThreadID: "r1"})
	if len(m.agents.byID["r1"].convo.terminals) != 0 {
		t.Fatal("a closed thread keeps its terminals")
	}
}

// SessionConfigured lists every thread's terminals; a subagent's join its
// thread when it is announced.
func TestRestoreTerminalsPerThread(t *testing.T) {
	m, _ := agentModel()
	evIn(m, "", protocol.SessionConfigured{Model: "m", SessionID: "s1", BackgroundTerminals: []protocol.BackgroundTerminal{
		{ProcessID: "1", CallID: "a", Command: []string{"npm", "run", "dev"}},
		{ProcessID: "1", CallID: "b", ThreadID: "r1", Command: []string{"cargo", "watch"}},
	}})
	if len(m.terminals) != 1 || m.terminals[0].command != "npm run dev" {
		t.Fatalf("main: %d", len(m.terminals))
	}
	evIn(m, "", protocol.ThreadStarted{ThreadID: "r1", Nickname: "Robie"})
	evIn(m, "r1", bgBegin("b", "1", "cargo watch")) // the catch-up repeats it
	r := m.agents.byID["r1"].convo
	if len(r.terminals) != 1 || r.terminals[0].command != "cargo watch" {
		t.Fatalf("Robie: %d", len(r.terminals))
	}
}

// Only a chunk's last lines are kept, as they would be one by one.
func TestTerminalOutputLastLines(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	ev(m, protocol.TaskStarted{})
	ev(m, bgBegin("c1", "1", "seq"))
	var b strings.Builder
	for i := range 1000 {
		fmt.Fprintf(&b, "line %d\n\n", i)
	}
	ev(m, protocol.ExecCommandOutputDelta{CallID: "c1", Chunk: b.String() + "part"})
	ev(m, protocol.ExecCommandOutputDelta{CallID: "c1", Chunk: "ial\n\x1b[1mlast\x1b[0m"})
	got := m.terminal("1").recentLines()
	if strings.Join(got, "|") != "line 999|partial|last" {
		t.Fatalf("%q", got)
	}
}
