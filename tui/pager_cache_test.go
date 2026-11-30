package tui

import (
	"fmt"
	"image/color"
	"reflect"
	"testing"

	"agenttui/protocol"
)

// The transcript kept on the conversation between Ctrl+T opens is what a
// fresh rendering would give: after new cells, a rewind, a resize and a
// style change, with each cell's line range (Esc Esc selection) right.
func TestTranscriptCacheMatchesFreshRender(t *testing.T) {
	m := bigTranscriptModel(4)
	check := func(what string) {
		t.Helper()
		m.openPager()
		m.View()
		got := m.pager.content(m.width)
		fresh := newTranscriptPager(func() []Cell { return m.committed }, nil, m.st)
		want := fresh.content(m.width)
		if !reflect.DeepEqual(got.base, want.base) {
			t.Fatalf("%s: %d cached lines, %d fresh", what, len(got.base), len(want.base))
		}
		if !reflect.DeepEqual(m.pager.cellStart, fresh.cellStart) {
			t.Fatalf("%s: cell starts %v, fresh %v", what, m.pager.cellStart, fresh.cellStart)
		}
		m.closePager()
	}
	check("first open")
	if m.convo.transcript.cells != len(m.committed) {
		t.Fatalf("the rendering is not kept on the conversation")
	}

	// New turns while closed, then while open.
	for i := 0; i < 2; i++ {
		step(m, protocol.UserMessage{Message: fmt.Sprint("more ", i)})
		step(m, protocol.TaskStarted{})
		step(m, protocol.AgentMessage{Message: perfAnswer(1)})
		step(m, protocol.TaskComplete{})
	}
	check("after turns")
	m.openPager()
	m.View()
	step(m, protocol.UserMessage{Message: "while open"})
	step(m, protocol.TaskStarted{})
	step(m, protocol.AgentMessage{Message: "answered while open"})
	step(m, protocol.TaskComplete{})
	m.closePager()
	check("after a turn while open")

	// A rewind drops cells (and adds a notice).
	for i := len(m.committed) - 1; i >= 0; i-- {
		if _, ok := m.committed[i].(userCell); ok && i < len(m.committed)-3 {
			m.rewindTo(i)
			break
		}
	}
	check("after a rewind")

	m.width = 90
	check("after a resize")
	m.st.SetBackground(color.RGBA{0x10, 0x10, 0x10, 0xff})
	check("after the background is known")
}

// Running output in Ctrl+T (cached rows): each frame shows everything so
// far, the partial last line included.
func TestTranscriptLiveOutputFrames(t *testing.T) {
	m := bigTranscriptModel(1)
	ev(m, protocol.TaskStarted{})
	ev(m, protocol.ExecCommandBegin{CallID: "x", Command: []string{"make"}})
	m.openPager()
	for i := 0; i < 50; i++ {
		ev(m, protocol.ExecCommandOutputDelta{CallID: "x", Chunk: fmt.Sprintf("line %d\npart", i)})
		m.View()
		live := m.liveTranscript(m.width)
		var rows []string
		for _, l := range live {
			rows = append(rows, l.Plain())
		}
		if want := "  └ line 0"; rows[1] != want {
			t.Fatalf("frame %d: first output row %q", i, rows[1])
		}
		if last := rows[len(rows)-1]; last != "    part" {
			t.Fatalf("frame %d: last row %q", i, last)
		}
		if i > 0 {
			if prev := rows[len(rows)-2]; prev != fmt.Sprintf("    partline %d", i) {
				t.Fatalf("frame %d: row before the partial line %q", i, prev)
			}
		}
		if len(rows) != i+3 {
			t.Fatalf("frame %d: %d rows", i, len(rows))
		}
	}
}
