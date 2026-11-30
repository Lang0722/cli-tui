package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"

	"agenttui/protocol"
)

// Background terminals (protocol/terminals.go; Codex chatwidget
// command_lifecycle.rs, bottom_pane/unified_exec_footer.rs and
// history_cell/exec.rs).
//
// A command the agent starts with exec_command (ExecCommandBegin with
// Source "unified_exec_startup") counts as a background terminal from its
// begin to its end. The conversation keeps the list: the footer counts
// them ("1 background terminal running · /ps to view · /stop to close",
// or the same text after the status row while a turn runs), /ps lists
// them with their last lines of output and /stop kills them all.
//
// Its cell runs like any other command while the turn shows it. When
// something else is committed after it (the next command, the turn's end)
// it is committed as "• Started cmd", and its exit, whenever it comes,
// adds a "• Ran cmd" cell with the output where the conversation is then.
// An interrupt does not end it.

// bgTerminal is one running background terminal.
type bgTerminal struct {
	key     string // process id (call id if the backend sent none)
	callID  string
	command string // display form
	recent  []string
	pending string // the line being written
}

const (
	bgRecentLines   = 3  // Codex MAX_RECENT_CHUNKS
	psMaxProcesses  = 16 // /ps lists at most this many
	psMaxGraphemes  = 80
	bgPendingMaxLen = 4096
)

// waitStreak is a run of polls of one process (Codex
// UnifiedExecWaitStreak): one "Waited for background terminal" cell for
// all of them, added when the streak ends.
type waitStreak struct {
	processID string
	command   string
}

func isBackground(source string) bool { return source == protocol.SourceUnifiedExecStartup }

func (m *model) terminal(key string) *bgTerminal {
	for _, t := range m.terminals {
		if t.key == key {
			return t
		}
	}
	return nil
}

// trackTerminal notes a background terminal's begin.
func (m *model) trackTerminal(e protocol.ExecCommandBegin) {
	key := e.ProcessID
	if key == "" {
		key = e.CallID
	}
	cmd := displayCommand(e.Command)
	if t := m.terminal(key); t != nil {
		t.callID, t.command, t.recent, t.pending = e.CallID, cmd, nil, ""
		return
	}
	m.terminals = append(m.terminals, &bgTerminal{key: key, callID: e.CallID, command: cmd})
}

// untrackTerminal forgets a background terminal at its end.
func (m *model) untrackTerminal(callID, processID string) {
	key := processID
	if key == "" {
		key = callID
	}
	for i, t := range m.terminals {
		if t.key == key {
			m.terminals = append(m.terminals[:i:i], m.terminals[i+1:]...)
			return
		}
	}
}

// restoreTerminals replaces the list with the backend's (SessionConfigured).
func (m *model) restoreTerminals(list []protocol.BackgroundTerminal) {
	m.terminals, m.wait = nil, nil
	for _, bt := range list {
		key := bt.ProcessID
		if key == "" {
			key = bt.CallID
		}
		if key == "" || m.terminal(key) != nil {
			continue
		}
		t := &bgTerminal{key: key, callID: bt.CallID, command: displayCommand(bt.Command)}
		for _, l := range strings.Split(bt.RecentOutput, "\n") {
			t.addLine(l)
		}
		m.terminals = append(m.terminals, t)
	}
}

// terminalOutput keeps the last lines of a background terminal's output.
func (m *model) terminalOutput(callID, chunk string) {
	for _, t := range m.terminals {
		if t.callID != callID {
			continue
		}
		t.pending += chunk
		for {
			i := strings.IndexByte(t.pending, '\n')
			if i < 0 {
				break
			}
			t.addLine(t.pending[:i])
			t.pending = t.pending[i+1:]
		}
		if len(t.pending) > bgPendingMaxLen {
			t.pending = t.pending[len(t.pending)-bgPendingMaxLen:]
		}
		return
	}
}

func plainOutputLine(s string) string {
	s = strings.TrimRight(ansi.Strip(s), "\r")
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		s = s[i+1:] // a progress bar redrawn in place: what shows last
	}
	return strings.TrimRight(sanitizeLine(s), " \t")
}

func (t *bgTerminal) addLine(l string) {
	if l = plainOutputLine(l); l == "" {
		return
	}
	t.recent = append(t.recent, l)
	if n := len(t.recent); n > bgRecentLines {
		t.recent = append(t.recent[:0:0], t.recent[n-bgRecentLines:]...)
	}
}

// recentLines is what /ps shows: the last complete lines and the one
// being written.
func (t *bgTerminal) recentLines() []string {
	lines := append([]string(nil), t.recent...)
	if p := plainOutputLine(t.pending); p != "" {
		if len(lines) == bgRecentLines {
			lines = lines[1:]
		}
		lines = append(lines, p)
	}
	return lines
}

// terminalsSummary is the footer text, "" without background terminals.
func (m *model) terminalsSummary() string {
	n := len(m.terminals)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d background terminal%s running · /ps to view · /stop to close", n, map[bool]string{true: "", false: "s"}[n == 1])
}

// terminalsFooter is the row shown in place of the status row while no
// status row is drawn.
func (m *model) terminalsFooter(w int) []Line {
	s := m.terminalsSummary()
	if s == "" || w < 4 {
		return nil
	}
	return []Line{{}, L(S(takeWidth("  "+s, w), m.st.Dim))}
}

// --- terminal interactions -----------------------------------------------

// onTerminalInteraction: the agent polled (Stdin "") or wrote to a
// background terminal. Codex ignores these outside a turn.
func (m *model) onTerminalInteraction(e protocol.TerminalInteraction) {
	if !m.running || m.replaying {
		return
	}
	command := ""
	t := m.terminal(e.ProcessID)
	if t != nil {
		command = t.command
	}
	if e.Stdin == "" && t == nil {
		return
	}
	m.finalizeStream("")
	if e.Stdin == "" {
		// A poll: the status row says so, with the command below it.
		m.statusHidden = false
		m.statusHeader, m.statusDetail, m.statusDetailOneLine = "Waiting for background terminal", command, true
		if m.wait != nil && m.wait.processID == e.ProcessID {
			m.wait.command = command
			return
		}
		m.flushWait()
		m.wait = &waitStreak{processID: e.ProcessID, command: command}
		return
	}
	if m.wait != nil && m.wait.processID == e.ProcessID {
		m.flushWait()
	}
	m.commit(interactionCell{command: command, stdin: e.Stdin})
}

// flushWait ends a wait streak: its cell goes to the transcript and the
// status row goes back to what the agent is doing.
func (m *model) flushWait() {
	w := m.wait
	if w == nil {
		return
	}
	m.wait = nil
	m.commit(interactionCell{command: w.command})
	if m.statusHeader == "Waiting for background terminal" {
		m.statusHeader, m.statusDetail, m.statusDetailOneLine = "Working", "", false
		m.updateReasoningHeader()
	}
}

// interactionCell is Codex's UnifiedExecInteractionCell: in the Ctrl+T
// transcript only.
type interactionCell struct {
	command string
	stdin   string // "" for a wait
}

func (interactionCell) detailOnly() bool { return true }

func (c interactionCell) Lines(width int, st *Styles) []Line {
	var head Line
	if c.stdin == "" {
		head = L(S("• Waited for background terminal", st.Bold))
	} else {
		head = L(S("↳ ", st.Dim), S("Interacted with background terminal", st.Bold))
	}
	if c.command != "" {
		head = append(head, S(" · ", st.Dim), S(sanitizeLine(c.command), st.Dim))
	}
	out := Wrap(head, width, nil, nil)
	if c.stdin == "" {
		return out
	}
	for i, l := range strings.Split(strings.TrimSuffix(c.stdin, "\n"), "\n") {
		f := L(P("    "))
		if i == 0 {
			f = L(S("  └ ", st.Dim))
		}
		out = append(out, Wrap(L(P(sanitizeLine(l))), width, f, L(P("    ")))...)
	}
	return out
}

// --- /ps and /stop ---------------------------------------------------------

// psCell is Codex's /ps output.
type psCell struct {
	procs []psProc
}

type psProc struct {
	command string
	recent  []string
}

func (m *model) psOutput() Cell {
	c := psCell{}
	for _, t := range m.terminals {
		c.procs = append(c.procs, psProc{command: t.command, recent: t.recentLines()})
	}
	return c
}

func (c psCell) Lines(width int, st *Styles) []Line {
	if width <= 0 {
		return nil
	}
	out := []Line{L(S("/ps", st.Magenta)), L(S("Background terminals", st.Bold)), {}}
	if len(c.procs) == 0 {
		return append(out, L(S("  • No background terminals running.", st.Italic)))
	}
	const prefix, suffix = "  • ", " [...]"
	fit := func(pre string, text string, cut bool, style lipgloss.Style) Line {
		budget := width - strw(pre)
		if budget <= 0 {
			return L(S(pre, st.Dim)).Truncate(width)
		}
		if !cut && strw(text) > budget {
			cut = true
		}
		if cut && budget > strw(suffix) {
			return L(S(pre, st.Dim), S(takeWidth(text, budget-strw(suffix)), style), S(suffix, st.Dim))
		}
		return L(S(pre, st.Dim), S(takeWidth(text, budget), style))
	}
	shown := 0
	for _, p := range c.procs {
		if shown >= psMaxProcesses {
			break
		}
		snippet, cut := commandSnippet(p.command)
		out = append(out, fit(prefix, snippet, cut, st.Accent))
		for i, l := range p.recent {
			pre := "      "
			if i == 0 {
				pre = "    ↳ "
			}
			out = append(out, fit(pre, l, false, st.Dim))
		}
		shown++
	}
	if rest := len(c.procs) - shown; rest > 0 {
		out = append(out, L(S(prefix, st.Dim), S(takeWidth(fmt.Sprintf("... and %d more running", rest), max(0, width-strw(prefix))), st.Dim)))
	}
	return out
}

// commandSnippet is the first 80 graphemes of a command, newlines as ↵.
func commandSnippet(cmd string) (string, bool) {
	var b strings.Builder
	g := uniseg.NewGraphemes(cmd)
	for n := 0; g.Next(); n++ {
		if n == psMaxGraphemes {
			return b.String(), true
		}
		switch s := g.Str(); s {
		case "\n", "\r\n":
			b.WriteString("↵")
		default:
			b.WriteString(s)
		}
	}
	return b.String(), false
}

// stopTerminals is /stop (alias /clean): Codex kills them all and forgets
// them at once; their exits still print their "Ran" cells.
func (m *model) stopTerminals() {
	m.submit(protocol.CleanBackgroundTerminals{SessionID: m.sessionID})
	m.terminals, m.wait = nil, nil
	m.commit(infoCell(m.st, "Stopping all background terminals."))
}
