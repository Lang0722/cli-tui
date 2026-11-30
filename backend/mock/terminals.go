package mock

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"agenttui/backend/unifiedexec"
	"agenttui/protocol"
)

// Background terminals (protocol/terminals.go): the mock agent's
// exec_command and write_stdin tools run real commands with
// backend/unifiedexec, one Manager per session. Commands that outlive
// their first wait keep running after the turn; the next turn sees them
// in the <command_sessions> snapshot (written to the -log file, as the
// mock's "model request") and polls them, which is how Codex's model
// learns that they finished.

// terminals is a session's unified exec state.
type terminals struct {
	m *unifiedexec.Manager
	// sent is the last <command_sessions> snapshot "sent to the model";
	// nil before the first request.
	sent *unifiedexec.CommandSessions
}

// execEvents turns the manager's events into the session's events.
type execEvents struct {
	b *Backend
	l *live
}

func pid(id int) string { return strconv.Itoa(id) }

func (e execEvents) Begin(x unifiedexec.Begin) {
	e.b.send(e.l, "", protocol.ExecCommandBegin{CallID: x.CallID, Command: x.Command, Cwd: x.Cwd,
		Source: protocol.SourceUnifiedExecStartup, ProcessID: pid(x.ProcessID)})
}

func (e execEvents) Output(x unifiedexec.Output) {
	e.b.send(e.l, "", protocol.ExecCommandOutputDelta{CallID: x.CallID, Stream: "stdout", Chunk: string(x.Chunk)})
}

func (e execEvents) End(x unifiedexec.End) {
	// The end is saved in the session: up to 256 KiB of the output, as
	// for "!" commands (the manager keeps up to 1 MiB).
	e.b.send(e.l, "", protocol.ExecCommandEnd{CallID: x.CallID, ExitCode: x.ExitCode, AggregatedOutput: capText(x.Output, maxShellOutput),
		DurationMs: x.Duration.Milliseconds(), Source: protocol.SourceUnifiedExecStartup, ProcessID: pid(x.ProcessID), Command: x.Command})
}

func (e execEvents) Interaction(x unifiedexec.Interaction) {
	e.b.send(e.l, "", protocol.TerminalInteraction{CallID: x.CallID, ProcessID: pid(x.ProcessID), Stdin: x.Stdin})
}

// execFor returns l's manager, creating it on first use.
func (b *Backend) execFor(l *live) *unifiedexec.Manager {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l.term == nil {
		cwd := l.f.Meta.Cwd
		if cwd == "" {
			cwd = b.cwd
		}
		id := l.id()
		l.term = &terminals{m: unifiedexec.New(unifiedexec.Config{
			Shell:  "bash",
			Cwd:    cwd,
			Events: execEvents{b, l},
			// The push alternative to polling: the mock only logs it.
			OnExit: func(e unifiedexec.End) {
				if e.Uncollected {
					b.logf("[%s] session %d exited with code %d; the model learns it when it polls", id, e.ProcessID, e.ExitCode)
				}
			},
		})}
	}
	return l.term.m
}

// backgroundTerminalsLocked lists l's running commands for
// SessionConfigured.
func backgroundTerminalsLocked(l *live) []protocol.BackgroundTerminal {
	if l.term == nil {
		return nil
	}
	var out []protocol.BackgroundTerminal
	for _, p := range l.term.m.List() {
		out = append(out, protocol.BackgroundTerminal{ProcessID: pid(p.ProcessID), CallID: p.CallID,
			Command: p.Command, Cwd: p.Cwd, OSPid: p.PID, RecentOutput: p.Output})
	}
	return out
}

func (b *Backend) cleanTerminals(sessionID string) {
	l, err := b.target(sessionID, false)
	if err != nil {
		return
	}
	b.mu.Lock()
	term := l.term
	b.mu.Unlock()
	if term != nil {
		n := term.m.CleanAll()
		b.logf("[%s] /stop: killed %d background terminal(s)", l.id(), n)
	}
}

func (b *Backend) terminateTerminal(sessionID, processID string) {
	l, err := b.target(sessionID, false)
	id, perr := strconv.Atoi(processID)
	if err != nil || perr != nil {
		return
	}
	b.mu.Lock()
	term := l.term
	b.mu.Unlock()
	if term != nil {
		term.m.Terminate(id)
	}
}

// closeTerminals kills every session's commands (shutdown).
// Close stops everything the backend runs: turns (and their "!"
// commands), standalone "!" commands, every background terminal, then the
// MCP servers. It is what Shutdown does; a program embedding the mock
// calls it before exiting, since processes run in their own sessions and
// would outlive it. Safe to call more than once.
func (b *Backend) Close() {
	b.closeOnce.Do(func() {
		b.mu.Lock()
		for _, l := range b.sessions {
			if l.cancel != nil {
				l.cancel()
			}
			for _, stop := range l.shellStops {
				stop()
			}
		}
		b.mu.Unlock()
		b.closeTerminals()
		b.closeMcp()
	})
}

func (b *Backend) closeTerminals() {
	b.mu.Lock()
	var ms []*unifiedexec.Manager
	for _, l := range b.sessions {
		if l.term != nil {
			ms = append(ms, l.term.m)
		}
	}
	b.mu.Unlock()
	for _, m := range ms {
		m.Close()
	}
}

func (b *Backend) logf(format string, args ...any) {
	if b.log != nil {
		fmt.Fprintf(b.log, format+"\n", args...)
	}
}

// The mock agent's side.

// step is the start of a "model request": the <command_sessions>
// snapshot, sent (logged) when it changed. It returns the snapshot.
func (t *turn) step() unifiedexec.CommandSessions {
	m := t.b.execFor(t.l)
	snap := m.Snapshot()
	t.b.mu.Lock()
	term := t.l.term
	changed := term.sent == nil || !term.sent.Equal(snap)
	if changed {
		term.sent = &snap
	}
	t.b.mu.Unlock()
	if changed {
		t.b.logf("[%s] model request with developer message:\n%s", t.l.id(), snap.Fragment())
	}
	return snap
}

var callSeq int64

func (t *turn) callID() string {
	t.b.mu.Lock()
	defer t.b.mu.Unlock()
	callSeq++
	return fmt.Sprintf("ue%d", callSeq)
}

// execCommand is an exec_command call. ok is false when the turn was
// interrupted.
func (t *turn) execCommand(r unifiedexec.ExecRequest) (unifiedexec.Result, string, bool) {
	t.step()
	r.CallID = t.callID()
	start := time.Now()
	res, err := t.b.execFor(t.l).Exec(t.ctx, r)
	text := res.Text()
	if err != nil {
		text = unifiedexec.ToolError(unifiedexec.ToolExecCommand, err, time.Since(start))
	}
	t.b.logf("[%s] exec_command %s {cmd: %q} ->\n%s", t.l.id(), r.CallID, r.Cmd, text)
	if err != nil {
		res = unifiedexec.Result{}
	}
	return res, text, !errors.Is(err, unifiedexec.ErrAborted)
}

// writeStdin is a write_stdin call (chars "" polls).
func (t *turn) writeStdin(id int, chars string, yield time.Duration) (unifiedexec.Result, string, bool) {
	t.step()
	r := unifiedexec.WriteRequest{CallID: t.callID(), ProcessID: id, Chars: chars, YieldTime: yield}
	start := time.Now()
	res, err := t.b.execFor(t.l).WriteStdin(t.ctx, r)
	text := res.Text()
	if err != nil {
		text = unifiedexec.ToolError(unifiedexec.ToolWriteStdin, err, time.Since(start))
	}
	t.b.logf("[%s] write_stdin %s {session_id: %d, chars: %q} ->\n%s", t.l.id(), r.CallID, id, chars, text)
	if err != nil {
		res = unifiedexec.Result{}
	}
	return res, text, !errors.Is(err, unifiedexec.ErrAborted)
}

// Scripted commands. They are real: bash runs them in the session's
// directory, and they only print.
const (
	devServerCmd = `echo "> mock-app@1.0.0 dev"; echo "Server listening on http://localhost:3000"; ` +
		`i=0; while :; do sleep 4; i=$((i+1)); echo "GET /health 200 in $((i % 7 + 1))ms"; done`
	testsCmd = `echo "running 12 tests"; for i in 1 2 3 4 5 6; do sleep 1; echo "ok   example/pkg$i  0.$((i * 7))s"; done; echo "PASS (12 tests)"`
)

// backgroundDemo starts a dev server and a test run that both outlive
// their first wait (and the turn); the tests finish a few seconds later.
func (t *turn) backgroundDemo() bool {
	if !t.stream("**Starting the dev server**", true) || !t.sleep(300*time.Millisecond) {
		return false
	}
	if !t.say("I'll start the dev server, and run the tests while it comes up.") {
		return false
	}
	server, _, ok := t.execCommand(unifiedexec.ExecRequest{Cmd: devServerCmd, YieldTime: 1500 * time.Millisecond})
	if !ok {
		return false
	}
	tests, _, ok := t.execCommand(unifiedexec.ExecRequest{Cmd: testsCmd, YieldTime: time.Second})
	if !ok {
		return false
	}
	var b strings.Builder
	b.WriteString("Both are running in the background:\n\n")
	for _, r := range []struct {
		what string
		res  unifiedexec.Result
	}{{"the dev server", server}, {"the tests", tests}} {
		if r.res.Running() {
			fmt.Fprintf(&b, "- %s: session `%d`\n", r.what, r.res.ProcessID)
		} else if r.res.ExitCode != nil {
			fmt.Fprintf(&b, "- %s: already exited with code %d\n", r.what, *r.res.ExitCode)
		}
	}
	b.WriteString("\nThey keep running after this turn: `/ps` lists them and `/stop` stops them. " +
		"The tests finish in a few seconds. Ask me to **check** on them, and I'll poll them " +
		"(`poll <id>`, `write <id> <text>` and `exec <cmd>` call the tools directly).")
	if !t.say(b.String()) {
		return false
	}
	t.addTokens(2600)
	return true
}

// checkTerminals is the turn after: the snapshot shows what exists; the
// model polls each session (collecting the ones that exited).
func (t *turn) checkTerminals() bool {
	snap := t.step()
	if len(snap.Sessions) == 0 {
		return t.say("There are no background terminals. Say **background** to start some.")
	}
	if !t.stream("**Checking the background terminals**", true) {
		return false
	}
	var b strings.Builder
	b.WriteString("Here is where things stand:\n\n")
	for _, s := range snap.Sessions {
		res, text, ok := t.writeStdin(s.ID, "", 0)
		if !ok {
			return false
		}
		switch {
		case res.ExitCode != nil:
			fmt.Fprintf(&b, "- session `%d` **exited with code %d**; its last output:\n\n%s\n", s.ID, *res.ExitCode, fence(lastLines(res.Output, 3)))
		case res.Running():
			last := lastLines(res.Output, 2)
			if last == "" {
				last = "(no new output)"
			}
			fmt.Fprintf(&b, "- session `%d` is **still running**:\n\n%s\n", s.ID, fence(last))
		default:
			fmt.Fprintf(&b, "- session `%d`: %s\n", s.ID, text)
		}
	}
	if !t.say(b.String()) {
		return false
	}
	t.addTokens(1800)
	return true
}

// terminalCommand runs one tool call the user spelled out:
//
//	exec [tty] [yield=MS] <cmd>   exec_command
//	poll <id> [yield=MS]          write_stdin, chars ""
//	write <id> <text>             write_stdin (Go escapes: \n, \x03, \x04)
//
// and shows the tool output the model got.
func (t *turn) terminalCommand(text string) (handled, ok bool) {
	fields := strings.Fields(text)
	if len(fields) < 2 {
		return false, false
	}
	verb := strings.ToLower(fields[0])
	switch verb {
	case "exec":
		r := unifiedexec.ExecRequest{}
		rest := strings.TrimSpace(text[len(fields[0]):])
		for {
			opt, after, _ := strings.Cut(rest, " ")
			if opt == "tty" {
				r.TTY = true
			} else if v, isYield := strings.CutPrefix(opt, "yield="); isYield {
				ms, err := strconv.Atoi(v)
				if err != nil {
					return true, t.say("`yield=` takes milliseconds, e.g. `exec yield=2000 make`.")
				}
				r.YieldTime = max(time.Duration(ms)*time.Millisecond, time.Nanosecond)
			} else {
				break
			}
			rest = strings.TrimSpace(after)
		}
		if rest == "" {
			return true, t.say("Say `exec [tty] [yield=MS] <command>`.")
		}
		r.Cmd = rest
		_, out, ok := t.execCommand(r)
		return true, ok && t.say("`exec_command` returned:\n\n"+fence(out))
	case "poll", "write":
		id, err := strconv.Atoi(fields[1])
		if err != nil {
			return false, false
		}
		var chars string
		var yield time.Duration
		if verb == "write" {
			_, after, _ := strings.Cut(text, fields[1])
			chars = unescape(strings.TrimPrefix(after, " "))
			if chars == "" {
				return true, t.say("Say `write <id> <text>`; `\\n` is Enter, `\\x03` Ctrl+C, `\\x04` Ctrl+D.")
			}
		} else if len(fields) > 2 && strings.HasPrefix(fields[2], "yield=") {
			ms, _ := strconv.Atoi(strings.TrimPrefix(fields[2], "yield="))
			yield = max(time.Duration(ms)*time.Millisecond, time.Nanosecond)
		}
		_, out, ok := t.writeStdin(id, chars, yield)
		return true, ok && t.say("`write_stdin` returned:\n\n"+fence(out))
	}
	return false, false
}

func unescape(s string) string {
	if u, err := strconv.Unquote(`"` + strings.ReplaceAll(s, `"`, `\"`) + `"`); err == nil {
		return u
	}
	return s
}

func fence(s string) string {
	s = strings.TrimRight(s, "\n")
	ticks := "```"
	for strings.Contains(s, ticks) {
		ticks += "`"
	}
	return ticks + "text\n" + s + "\n" + ticks
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// hasTerminals reports whether l has commands the model knows of.
func (b *Backend) hasTerminals(l *live) bool {
	b.mu.Lock()
	term := l.term
	b.mu.Unlock()
	return term != nil && len(term.m.Snapshot().Sessions) > 0
}
