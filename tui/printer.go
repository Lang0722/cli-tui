package tui

import (
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// printer feeds committed transcript lines into the terminal scrollback
// (Bubble Tea's insertAbove) from its own goroutine, strictly in order.
//
// Constraints that shape it:
//   - Update must never block on it: Println needs the event loop that runs
//     Update, so a bounded channel between them can deadlock (e.g. replaying
//     a long session inside one Update). The queue is therefore unbounded.
//   - insertAbove scrolls the screen by the inserted height, so a multi-line
//     insert taller than the free rows above a big live frame pushes frame
//     rows into scrollback. One line per insert is always safe while the
//     frame is shorter than the terminal (View clamps it); more fit when
//     View has said how tall the frame and the terminal are (noteFrame).
//     A resumed chat is thousands of lines: one insert (a scroll, an insert
//     line and a write) per line made old VTEs crawl through it.
//   - The frame buffer changes on every Update but reaches the terminal on
//     the next frame tick; an insert in between is positioned with the new
//     frame height over the old frame and leaves part of it behind (or a
//     gap under the composer). Each line waits until it has been queued for
//     a couple of frames (settle), so that flush happens first.
//   - Inserts while the alternate screen (Ctrl+T pager) is shown would be
//     written into the alt buffer and lost, so printing is held while an
//     alt-screen view is open. An insert is written when the event loop
//     handles it, the switch to or from the alt screen when a frame is
//     flushed (on a ticker): both ways round, timing cannot order them.
//     Opening: View shows an alt-screen view only once every line handed
//     over has been inserted (handed, acknowledged by printedMsg).
//     Closing: output resumes once the terminal has left the alt screen
//     (inAlt, from the output stream).
//   - Clearing the terminal (a reflow, a thread or session switch, /clear)
//     is an item of the same stream: it goes first, before the lines queued
//     after it, under the same rules. Sent on a timer, it could reach the
//     terminal while the pager was open (opened right after a thread
//     switch): the erase hit the alt buffer, the main screen kept its old
//     content and the reprinted conversation was added under it.
type printer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	queue   []string    // individual lines
	queued  []time.Time // when each line was queued
	held    holdReason
	busy    bool // a line is being handed to the program
	stopped bool
	// resumeAt delays output after an alternate-screen view closes, until
	// the frame that leaves the alt screen has been drawn: printed sooner,
	// the lines would land in the alt buffer and vanish with it. With
	// inAlt (the real terminal) output waits for that frame instead, up
	// to altLeaveTimeout.
	resumeAt   time.Time
	releasedAt time.Time
	inAlt      func() bool
	// handed counts the inserts (and clears) handed to the program.
	handed uint64
	// clearing: the terminal is to be cleared before the queued lines
	// (clearScreen); clear does it (nil: tests, no terminal). Lines wait
	// until clearedAt+frameFlush, for the frame redrawn at the top.
	clearing  bool
	clear     func()
	clearedAt time.Time
	wake      chan struct{}
	// rows the live frame took in the last two frames, when that changed,
	// and the terminal size (noteFrame); a batch must fit in the rows above
	// the frame
	frame, prevFrame, termRows, termCols int
	frameAt                              time.Time
}

// holdReason says why output is paused; output flows when none is set.
type holdReason uint8

const (
	holdPager  holdReason = 1 << iota // alt-screen pager is open
	holdPicker                        // alt-screen resume picker is open
	holdCenter                        // alt-screen agent command center is open

	altHolds = holdPager | holdPicker | holdCenter
)

func newPrinter() *printer {
	p := &printer{wake: make(chan struct{}, 1)}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// push queues text (may contain newlines). Never blocks.
func (p *printer) push(s string) {
	p.mu.Lock()
	lines := strings.Split(s, "\n")
	now := time.Now()
	p.queue = append(p.queue, lines...)
	for range lines {
		p.queued = append(p.queued, now)
	}
	p.mu.Unlock()
	p.signal()
}

func (p *printer) signal() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// hold pauses (on) or resumes output for one reason.
func (p *printer) hold(r holdReason, on bool) {
	p.mu.Lock()
	if on {
		p.held |= r
	} else {
		if p.held&r&altHolds != 0 {
			p.resumeAt = time.Now().Add(frameFlush)
			p.releasedAt = time.Now()
		}
		p.held &^= r
	}
	p.mu.Unlock()
	p.signal()
	p.cond.Broadcast()
}

// releaseAll resumes output regardless of reason (quitting).
func (p *printer) releaseAll() {
	p.mu.Lock()
	if p.held&altHolds != 0 {
		p.resumeAt = time.Now().Add(frameFlush)
		p.releasedAt = time.Now()
	}
	p.held = 0
	p.mu.Unlock()
	p.signal()
	p.cond.Broadcast()
}

// noteFrame records the live frame's height in a terminal of termCols x
// termRows cells (View calls it for every inline frame).
func (p *printer) noteFrame(rows, termCols, termRows int) {
	p.mu.Lock()
	if rows != p.frame {
		p.prevFrame, p.frame, p.frameAt = p.frame, rows, time.Now()
	}
	p.termCols, p.termRows = termCols, termRows
	p.mu.Unlock()
}

// rowsLocked is how many terminal rows Bubble Tea's insert counts for line
// (it adds one per full width a line overflows by).
func (p *printer) rowsLocked(line string) int {
	if w := p.termCols; w > 0 && len(line) > w {
		if lw := ansi.StringWidth(line); lw > w {
			return 1 + lw/w
		}
	}
	return 1
}

// batchLocked is how many rows one insert may carry: the rows above the
// frame, less one. Bubble Tea positions an insert with the frame on screen
// when it gets there, which may not be the one View drew last: while the
// frame is changing (streaming, popups) count the taller of the last two
// and keep half the free rows spare for it growing meanwhile. A settled
// frame (a resumed chat being printed) gets all of them.
func (p *printer) batchLocked() int {
	if time.Since(p.frameAt) < frameSettled {
		return max(1, (p.termRows-max(p.frame, p.prevFrame)-1)/2)
	}
	return max(1, p.termRows-p.frame-1)
}

// frameSettled is how long a frame must stay the same height before
// inserts use all the rows above it.
const frameSettled = 250 * time.Millisecond

// settle is how long a line waits after being queued: two frame ticks, so
// the frame produced by the same Update has reached the terminal first.
const settle = 35 * time.Millisecond

// run prints until stop is called. println is tea.Program.Println.
//
// A line is printed only once it has been queued for settle. The frame that
// changed together with it (e.g. a finished answer leaving the live area)
// has then been drawn, and the inserted lines fill the rows that frame gave
// up. Printed earlier, they would be inserted above the old, taller frame,
// which then shrinks and leaves blank rows under the composer. Lines are
// handed over a batch at a time (as many as fit above the frame), so a
// hold (pager opening, terminal clearing) or a reset takes effect between
// batches.
//
// printed is called after a run of lines, before waiting: Bubble Tea's
// insert leaves the terminal cursor at the top of the live frame and only
// a frame that differs moves it back into the composer (see printedMsg).
func (p *printer) run(println func(...any), printed func()) {
	unsignaled := false // lines printed since the last printed call
	flush := func() {
		if unsignaled && printed != nil {
			printed()
		}
		unsignaled = false
	}
	for {
		p.mu.Lock()
		pending := (len(p.queue) > 0 || p.clearing) && p.held == 0
		p.mu.Unlock()
		if !pending {
			<-p.wake
		}
		for {
			p.mu.Lock()
			if p.stopped {
				p.mu.Unlock()
				return
			}
			if p.held != 0 || len(p.queue) == 0 && !p.clearing {
				p.busy = false
				p.mu.Unlock()
				flush()
				p.cond.Broadcast()
				break
			}
			var wait time.Duration
			if p.clearing {
				wait = 0
			} else {
				wait = max(settle-time.Since(p.queued[0]), time.Until(p.clearedAt.Add(frameFlush)))
			}
			if p.inAlt == nil {
				if w := time.Until(p.resumeAt); w > wait {
					wait = w
				}
			} else if p.inAlt() && time.Since(p.releasedAt) < altLeaveTimeout {
				// The frame that leaves the alt screen is not out yet
				// (the output stream signals when it is).
				wait = max(wait, altPoll)
			}
			if wait > 0 {
				p.mu.Unlock()
				flush()
				time.Sleep(wait)
				continue
			}
			if p.clearing {
				p.clearing, p.clearedAt = false, time.Now()
				p.busy = true
				p.handed++
				p.mu.Unlock()
				if p.clear != nil {
					p.clear()
				}
				unsignaled = true
				continue
			}
			// The first line has settled: so have the ones queued with or
			// before it. Take as many as fit above the frame.
			n, rows, limit := 1, p.rowsLocked(p.queue[0]), p.batchLocked()
			for n < len(p.queue) && time.Since(p.queued[n]) >= settle {
				r := p.rowsLocked(p.queue[n])
				if rows+r > limit {
					break
				}
				n, rows = n+1, rows+r
			}
			lines := p.queue[:n]
			p.queue, p.queued = p.queue[n:], p.queued[n:]
			p.busy = true
			p.handed++
			p.mu.Unlock()

			text := strings.Join(lines, "\n")
			if text == "" {
				text = " " // Bubble Tea drops empty prints
			}
			println(text)
			unsignaled = true
		}
	}
}

// altLeaveTimeout bounds the wait for the terminal to leave the alt
// screen; altPoll is how often that wait looks again (the output stream
// also wakes it).
const (
	altLeaveTimeout = 2 * time.Second
	altPoll         = 10 * time.Millisecond
)

// handedCount is how many inserts were handed to the program.
func (p *printer) handedCount() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handed
}

// drained blocks until everything queued has been handed to the program,
// or the timeout passes. Must not be called from Update.
func (p *printer) drained(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	go func() { // wake cond waiters at the deadline
		time.Sleep(timeout)
		p.cond.Broadcast()
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	for (len(p.queue) > 0 || p.clearing || p.busy) && p.held == 0 && time.Now().Before(deadline) {
		p.signal()
		p.cond.Wait()
	}
}

func (p *printer) stop() {
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	p.signal()
}

// quitCmd waits for pending scrollback output, then quits. Bubble Tea
// discards prints still queued when it receives QuitMsg.
func (p *printer) quitCmd() tea.Cmd {
	return func() tea.Msg {
		p.drained(2 * time.Second)
		return tea.QuitMsg{}
	}
}

// reset drops everything queued (the transcript is about to be re-emitted).
func (p *printer) reset() {
	p.mu.Lock()
	p.queue, p.queued = nil, nil
	p.mu.Unlock()
}

// clearScreen drops everything queued and has the terminal's screen and
// scrollback erased before whatever is queued next (the transcript printed
// again from the top).
func (p *printer) clearScreen() {
	p.mu.Lock()
	p.queue, p.queued = nil, nil
	p.clearing = true
	p.mu.Unlock()
	p.signal()
}

// clearPending reports whether a clear is waiting to be sent.
func (p *printer) clearPending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clearing
}

// takeQueued removes and returns everything queued (for tests, which run
// without a Bubble Tea program to print into).
func (p *printer) takeQueued() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queue
	p.queue, p.queued = nil, nil
	return q
}
