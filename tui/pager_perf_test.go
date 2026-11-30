package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"agenttui/protocol"
)

// The Ctrl+T transcript over a lot of content: opening it, scrolling it,
// finding in it, and its frames while big live output arrives.

func bigTranscriptModel(turns int) *model {
	m := newTestModel()
	m.width, m.height = 120, 40
	step(m, protocol.SessionConfigured{Model: "gpt-5", Resumed: true, SessionID: "s", InitialMessages: perfHistory(turns)})
	m.out.takeQueued()
	return m
}

func pagerKey(m *model, k tea.KeyPressMsg) {
	m.Update(k)
	m.View()
}

// Opening the transcript of a 1000-turn session for the first time
// (first frame).
func BenchmarkPagerOpenBig(b *testing.B) {
	m := bigTranscriptModel(1000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.openPager()
		m.View()
		b.StopTimer()
		m.closePager()
		m.convo.transcript = pagerCache{}
		b.StartTimer()
	}
}

// Opening it again after a turn: only the new cells are rendered.
func BenchmarkPagerReopenBig(b *testing.B) {
	m := bigTranscriptModel(1000)
	m.openPager()
	m.View()
	m.closePager()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		m.commit(userCell{text: fmt.Sprintf("question %d", i)})
		m.commit(agentCell{perfAnswer(1)})
		m.out.takeQueued()
		b.StartTimer()
		m.openPager()
		m.View()
		m.closePager()
	}
}

// One scroll step (↑) in that transcript, idle.
func BenchmarkPagerScrollBig(b *testing.B) {
	m := bigTranscriptModel(1000)
	m.openPager()
	m.View()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2000 == 0 {
			m.pager.offset = 1 << 30
		}
		pagerKey(m, tea.KeyPressMsg{Code: tea.KeyUp})
	}
}

// Paging through it with a find query active.
func BenchmarkPagerFindScrollBig(b *testing.B) {
	m := bigTranscriptModel(1000)
	m.openPager()
	m.pager.query = "section"
	m.View()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%40 == 0 {
			m.pager.offset = 1 << 30
		}
		pagerKey(m, tea.KeyPressMsg{Code: tea.KeyPgUp})
	}
}

// A frame while a running command with a lot of output gets more.
func BenchmarkPagerLiveBigExec(b *testing.B) {
	m := bigTranscriptModel(100)
	ev(m, protocol.TaskStarted{})
	ev(m, protocol.ExecCommandBegin{CallID: "big", Command: []string{"bash", "-lc", "make"}})
	ev(m, protocol.ExecCommandOutputDelta{CallID: "big", Chunk: strings.Repeat("compiling package example/internal/thing\n", 20000)})
	m.openPager()
	m.View()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ev(m, protocol.ExecCommandOutputDelta{CallID: "big", Chunk: fmt.Sprintf("line %d\n", i)})
		m.View()
	}
}

// A frame while a long answer (≈2000 rows printed) streams.
func BenchmarkPagerLongStream(b *testing.B) {
	m := bigTranscriptModel(100)
	ev(m, protocol.TaskStarted{})
	ev(m, protocol.AgentMessageDelta{Delta: perfAnswer(120)})
	m.openPager()
	m.View()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d := "more "
		if i%100 == 99 {
			d = "\n\n"
		}
		ev(m, protocol.AgentMessageDelta{Delta: d})
		m.View()
	}
}
