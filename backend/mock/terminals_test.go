package mock

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"agenttui/protocol"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newLoggedWatcher(t *testing.T) (*watcher, *syncBuffer) {
	t.Helper()
	log := &syncBuffer{}
	b, err := NewWithOptions(t.TempDir(), Options{Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.closeTerminals() })
	w := &watcher{t: t, b: b}
	w.until(is[protocol.SessionConfigured], 2*time.Second)
	return w, log
}

func lastMessage(evs []protocol.Event) string {
	for i := len(evs) - 1; i >= 0; i-- {
		if m, ok := evs[i].Msg.(protocol.AgentMessage); ok {
			return m.Message
		}
	}
	return ""
}

func endFor(processID string) func(protocol.Event) bool {
	return func(e protocol.Event) bool {
		end, ok := e.Msg.(protocol.ExecCommandEnd)
		return ok && end.ProcessID == processID
	}
}

// The background demo: two commands outlive the turn; one exits later
// (its end event arrives on its own), the next turn polls both, and
// /stop kills the one left. A session attached later lists it.
func TestBackgroundTerminals(t *testing.T) {
	w, log := newLoggedWatcher(t)
	a := w.attachedID()
	mark := w.mark()
	w.submit(protocol.UserInput{Text: "start the dev server in the background"})
	if !w.until(endOf(a), 20*time.Second) {
		t.Fatal("the turn did not end")
	}
	var begins []protocol.ExecCommandBegin
	for _, e := range w.since(mark) {
		if b, ok := e.Msg.(protocol.ExecCommandBegin); ok {
			begins = append(begins, b)
		}
	}
	if len(begins) != 2 || begins[0].Source != protocol.SourceUnifiedExecStartup || begins[0].ProcessID == "" || begins[1].ProcessID == "" {
		t.Fatalf("begins %+v", begins)
	}
	server, tests := begins[0].ProcessID, begins[1].ProcessID
	msg := lastMessage(w.evs)
	if !strings.Contains(msg, "session `"+server+"`") || !strings.Contains(msg, "session `"+tests+"`") {
		t.Fatalf("final message %q", msg)
	}
	for _, e := range w.since(mark) {
		if is[protocol.ExecCommandEnd](e) {
			t.Fatalf("a command ended within the turn: %+v", e.Msg)
		}
	}
	// The tests finish after the turn: their end event comes by itself.
	if !w.until(endFor(tests), 15*time.Second) {
		t.Fatal("the tests never ended")
	}
	end := w.evs[len(w.evs)-1].Msg.(protocol.ExecCommandEnd)
	if end.ExitCode != 0 || !strings.Contains(end.AggregatedOutput, "PASS (12 tests)") || end.Source != protocol.SourceUnifiedExecStartup {
		t.Fatalf("tests end %+v", end)
	}

	// Another session, then back: the dev server is listed.
	w.submit(protocol.SlashCommand{Name: "new"})
	w.until(is[protocol.SessionConfigured], 2*time.Second)
	w.submit(protocol.ResumeSession{ID: a})
	w.until(func(e protocol.Event) bool {
		sc, ok := e.Msg.(protocol.SessionConfigured)
		return ok && sc.SessionID == a
	}, 2*time.Second)
	sc := w.evs[len(w.evs)-1].Msg.(protocol.SessionConfigured)
	if len(sc.BackgroundTerminals) != 1 || sc.BackgroundTerminals[0].ProcessID != server ||
		!strings.Contains(sc.BackgroundTerminals[0].RecentOutput, "Server listening") || sc.BackgroundTerminals[0].OSPid == 0 {
		t.Fatalf("background terminals %+v", sc.BackgroundTerminals)
	}

	// The next turn sees both in <command_sessions> and polls them.
	mark = w.mark()
	w.submit(protocol.UserInput{Text: "check on them"})
	if !w.until(endOf(a), 20*time.Second) {
		t.Fatal("the check turn did not end")
	}
	var polls []protocol.TerminalInteraction
	for _, e := range w.since(mark) {
		if p, ok := e.Msg.(protocol.TerminalInteraction); ok {
			polls = append(polls, p)
		}
	}
	// Only the poll of the running server is an interaction: collecting
	// an exited process is not.
	if len(polls) != 1 || polls[0].ProcessID != server || polls[0].Stdin != "" || polls[0].CallID != begins[0].CallID {
		t.Fatalf("interactions %+v", polls)
	}
	msg = lastMessage(w.evs)
	if !strings.Contains(msg, "session `"+tests+"` **exited with code 0**") || !strings.Contains(msg, "PASS (12 tests)") ||
		!strings.Contains(msg, "session `"+server+"` is **still running**") {
		t.Fatalf("check message %q", msg)
	}
	logged := log.String()
	for _, want := range []string{
		"<command_sessions>", server + ": running\n", tests + ": exited; poll to collect",
		"Process running with session ID " + server, "Process exited with code 0",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("log lacks %q:\n%s", want, logged)
		}
	}

	// /stop
	w.submit(protocol.CleanBackgroundTerminals{SessionID: a})
	if !w.until(endFor(server), 5*time.Second) {
		t.Fatal("the server was not stopped")
	}
	if end := w.evs[len(w.evs)-1].Msg.(protocol.ExecCommandEnd); end.ExitCode != 137 {
		t.Fatalf("server end %+v", end)
	}
}

// exec / write / poll call the tools directly.
func TestTerminalToolCommands(t *testing.T) {
	w, _ := newLoggedWatcher(t)
	a := w.attachedID()
	w.submit(protocol.UserInput{Text: "exec tty yield=300 cat"})
	if !w.until(endOf(a), 10*time.Second) {
		t.Fatal("exec turn")
	}
	var id string
	for _, e := range w.evs {
		if b, ok := e.Msg.(protocol.ExecCommandBegin); ok {
			id = b.ProcessID
		}
	}
	if msg := lastMessage(w.evs); id == "" || !strings.Contains(msg, "Process running with session ID "+id) {
		t.Fatalf("exec reply %q", msg)
	}
	w.submit(protocol.UserInput{Text: `write ` + id + ` hello\n`})
	if !w.until(endOf(a), 10*time.Second) {
		t.Fatal("write turn")
	}
	if msg := lastMessage(w.evs); !strings.Contains(msg, "hello") || !strings.Contains(msg, "Process running with session ID "+id) {
		t.Fatalf("write reply %q", msg)
	}
	w.submit(protocol.UserInput{Text: `write ` + id + ` \x04`})
	if !w.until(endOf(a), 10*time.Second) {
		t.Fatal("eof turn")
	}
	if msg := lastMessage(w.evs); !strings.Contains(msg, "Process exited with code 0") {
		t.Fatalf("eof reply %q", msg)
	}
	w.submit(protocol.UserInput{Text: "poll " + id})
	if !w.until(endOf(a), 10*time.Second) {
		t.Fatal("poll turn")
	}
	if msg := lastMessage(w.evs); !strings.Contains(msg, "write_stdin failed: Unknown process id "+id) {
		t.Fatalf("poll reply %q", msg)
	}
	// An interrupted exec leaves its command running.
	w.submit(protocol.UserInput{Text: "exec sleep 30"})
	w.until(is[protocol.ExecCommandBegin], 5*time.Second)
	id = w.evs[len(w.evs)-1].Msg.(protocol.ExecCommandBegin).ProcessID
	w.submit(protocol.Interrupt{})
	if !w.until(is[protocol.TurnAborted], 5*time.Second) {
		t.Fatal("not interrupted")
	}
	w.b.mu.Lock()
	running := backgroundTerminalsLocked(w.b.attached)
	w.b.mu.Unlock()
	if len(running) != 1 || running[0].ProcessID != id {
		t.Fatalf("running %+v", running)
	}
	w.submit(protocol.TerminateBackgroundTerminal{ProcessID: id})
	if !w.until(endFor(id), 5*time.Second) {
		t.Fatal("not terminated")
	}
}

// A "!" command started during a turn is interrupted with it; one
// started outside a turn by an interrupt of its own.
func TestShellInterrupt(t *testing.T) {
	w, log := newLoggedWatcher(t)
	a := w.attachedID()
	aborted := func(e protocol.Event) bool {
		end, ok := e.Msg.(protocol.ExecCommandEnd)
		return ok && end.Source == protocol.SourceUserShell
	}
	w.submit(protocol.UserInput{Text: "investigate the flaky test"})
	w.until(is[protocol.TaskStarted], 5*time.Second)
	w.submit(protocol.ShellCommand{Command: "sleep 30"})
	w.until(func(e protocol.Event) bool {
		b, ok := e.Msg.(protocol.ExecCommandBegin)
		return ok && b.Source == protocol.SourceUserShell
	}, 5*time.Second)
	w.submit(protocol.Interrupt{})
	if !w.until(aborted, 5*time.Second) {
		t.Fatal("the shell command survived the interrupt")
	}
	if end := w.evs[len(w.evs)-1].Msg.(protocol.ExecCommandEnd); end.ExitCode != -1 || end.AggregatedOutput != "command aborted by user" {
		t.Fatalf("end %+v", end)
	}
	w.until(endOf(a), 5*time.Second)

	// Outside a turn a "!" command is a turn of its own (Codex
	// StandaloneTurn): interrupting it aborts that turn.
	mark := w.mark()
	w.submit(protocol.ShellCommand{Command: "sleep 30"})
	w.until(is[protocol.ExecCommandBegin], 5*time.Second)
	if evs := w.since(mark); len(evs) < 2 || !is[protocol.TaskStarted](evs[0]) {
		t.Fatalf("no turn around the command: %+v", evs)
	}
	w.submit(protocol.Interrupt{})
	if !w.until(aborted, 5*time.Second) {
		t.Fatal("the standalone shell command survived the interrupt")
	}
	if !w.until(is[protocol.TurnAborted], 5*time.Second) {
		t.Fatal("its turn was not aborted")
	}
	w.submit(protocol.ShellCommand{Command: "echo hi"})
	if !w.until(aborted, 5*time.Second) {
		t.Fatal("echo")
	}
	if !w.until(is[protocol.TaskComplete], 5*time.Second) {
		t.Fatal("echo's turn did not complete")
	}
	if !strings.Contains(log.String(), "<user_shell_command>\n<command>\necho hi\n</command>\n<result>\nExit code: 0\nDuration: ") {
		t.Fatalf("log:\n%s", log.String())
	}
}
