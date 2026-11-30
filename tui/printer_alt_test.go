package tui

import (
	"os"
	"sync"
	"testing"
	"time"

	"agenttui/protocol"
)

// The output stream tells when the terminal shows the alternate screen.
func TestTTYOutTracksAltScreen(t *testing.T) {
	f, err := os.Create(t.TempDir() + "/out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	o := newTTYOut(f)
	n := 0
	o.onAlt = func() { n++ }
	_, _ = o.Write([]byte("frame\x1b[?1049h\x1b[Hpager"))
	if !o.inAlt() || n != 1 {
		t.Fatalf("after entering: %v %d", o.inAlt(), n)
	}
	_, _ = o.Write([]byte("more pager"))
	_, _ = o.Write([]byte("\x1b[?1049l\x1b[?1049h")) // left and came back
	if !o.inAlt() || n != 1 {
		t.Fatalf("after a round trip: %v %d", o.inAlt(), n)
	}
	_, _ = o.Write([]byte("\x1b[?1049linline"))
	if o.inAlt() || n != 2 {
		t.Fatalf("after leaving: %v %d", o.inAlt(), n)
	}
}

// After an alt-screen view closes, nothing is printed until the terminal
// has really left the alternate screen.
func TestPrinterWaitsForTheTerminalToLeaveAlt(t *testing.T) {
	p := newPrinter()
	var alt sync.Mutex
	inAlt := true
	p.inAlt = func() bool { alt.Lock(); defer alt.Unlock(); return inAlt }
	got := make(chan string, 4)
	go p.run(func(a ...any) { got <- a[0].(string) }, nil)
	defer p.stop()
	p.hold(holdPager, true)
	p.push("streamed line")
	p.hold(holdPager, false)
	select {
	case l := <-got:
		t.Fatalf("printed %q while the alt screen was still shown", l)
	case <-time.After(200 * time.Millisecond):
	}
	alt.Lock()
	inAlt = false
	alt.Unlock()
	p.signal()
	select {
	case l := <-got:
		if l != "streamed line" {
			t.Fatalf("%q", l)
		}
	case <-time.After(time.Second):
		t.Fatal("not printed after leaving the alt screen")
	}
}

// Opening the transcript while lines are on their way to the scrollback:
// the pager (alt screen) is drawn only once they have been written.
func TestPagerWaitsForInsertsInFlight(t *testing.T) {
	m, _ := agentModel()
	ev(m, protocol.SessionConfigured{Model: "m", SessionID: "s"})
	m.out.mu.Lock()
	m.out.handed = 3 // handed over, not yet written
	m.out.mu.Unlock()
	m.openPager()
	if v := m.View(); v.AltScreen {
		t.Fatal("alt screen with inserts in flight")
	}
	m.Update(printedMsg{handed: 3})
	if v := m.View(); !v.AltScreen {
		t.Fatalf("pager not shown after the inserts: alt=%v", v.AltScreen)
	}
}
