package unifiedexec

import (
	"fmt"
	"slices"
	"strings"
)

// CommandSessions is what the model is told about its processes before
// each request (Codex's <command_sessions> developer message, feature
// command_sessions_world_state): which session IDs exist, which have
// exited without their output being collected, which a call is using.
// Send it when it differs from the last one sent (Equal).
type CommandSessions struct {
	Sessions []CommandSession // by ID, at most 16
	Omitted  int              // sessions left out past 16
	// PollingUnavailable: write_stdin is not among the tools offered.
	PollingUnavailable bool
}

// CommandSession is one retained process.
type CommandSession struct {
	ID     int
	Exited bool // "exited; poll to collect"
	InUse  bool // a call (or its end event) holds it
}

const maxSnapshotSessions = 16

// Snapshot is the current CommandSessions. A process whose exec_command
// call is still collecting is left out: the model does not know its ID
// yet.
func (m *Manager) Snapshot() CommandSessions {
	m.mu.Lock()
	var all []CommandSession
	for id, p := range m.procs {
		if !p.initial.Load() {
			all = append(all, CommandSession{ID: id, Exited: p.hasExited(), InUse: p.inUse()})
		}
	}
	m.mu.Unlock()
	slices.SortFunc(all, func(a, b CommandSession) int { return a.ID - b.ID })
	var s CommandSessions
	if len(all) > maxSnapshotSessions {
		s.Omitted = len(all) - maxSnapshotSessions
		all = all[:maxSnapshotSessions]
	}
	s.Sessions = all
	return s
}

// Equal reports whether two snapshots say the same.
func (s CommandSessions) Equal(o CommandSessions) bool {
	return s.Omitted == o.Omitted && s.PollingUnavailable == o.PollingUnavailable && slices.Equal(s.Sessions, o.Sessions)
}

// Fragment is the text of the developer message, appended to the
// conversation history (not the system prompt) before a request:
//
//	<command_sessions>
//	Current command sessions for this thread (supersedes earlier snapshots). ...
//	4821: running
//	5310: exited; poll to collect
//	</command_sessions>
func (s CommandSessions) Fragment() string {
	var b strings.Builder
	b.WriteString("Current command sessions for this thread (supersedes earlier snapshots). " +
		"Exited sessions retain results for write_stdin. " +
		"In-use sessions are temporarily busy with a tool interaction or result finalization.\n")
	if s.PollingUnavailable {
		b.WriteString("write_stdin is unavailable with the current tool set.\n")
	}
	if len(s.Sessions) == 0 && s.Omitted == 0 {
		b.WriteString("None.")
	}
	for _, c := range s.Sessions {
		status := "running"
		if c.Exited {
			status = "exited; poll to collect"
		}
		inUse := ""
		if c.InUse {
			inUse = "; in use"
		}
		fmt.Fprintf(&b, "%d: %s%s\n", c.ID, status, inUse)
	}
	if s.Omitted > 0 {
		fmt.Fprintf(&b, "%d additional sessions omitted; this snapshot is incomplete.", s.Omitted)
	}
	return "<command_sessions>\n" + strings.TrimRight(b.String(), " \t\n") + "\n</command_sessions>"
}
