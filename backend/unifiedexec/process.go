package unifiedexec

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// process is one command: its output buffers, exit state and the locks
// that order the calls and events about it (Codex's UnifiedExecProcess).
type process struct {
	id      int
	callID  string
	command []string // argv, as events show it
	cmdline string   // the cmd the model gave
	cwd     string
	tty     bool
	started time.Time

	cmd   *exec.Cmd
	out   *os.File // pipe read end, or the PTY master
	input *os.File // the PTY master (nil without a PTY: stdin is /dev/null)

	mu         sync.Mutex
	pending    headTail      // output not yet collected by a call
	transcript headTail      // all output, for the end event and listings
	changed    chan struct{} // closed (and replaced) on output, exit and close
	exited     bool
	code       int

	exitedCh  chan struct{}
	closedCh  chan struct{} // the output reader is done
	drainedCh chan struct{} // the delta streamer has flushed
	chunks    chan []byte   // output for the delta streamer

	lock       chan struct{} // the interaction lock: one call (or the end event) at a time
	initial    atomic.Bool   // the exec_command call that started it is still collecting
	terminated atomic.Bool
	lastUsed   time.Time // guarded by Manager.mu
}

func startProcess(argv []string, dir string, env []string, tty bool) (*process, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	p := &process{
		command: argv, cwd: dir, tty: tty, cmd: cmd,
		pending: newHeadTail(OutputMaxBytes), transcript: newHeadTail(OutputMaxBytes),
		changed: make(chan struct{}), exitedCh: make(chan struct{}), closedCh: make(chan struct{}),
		drainedCh: make(chan struct{}), chunks: make(chan []byte, 256), lock: make(chan struct{}, 1),
	}
	newGroup(cmd, tty)
	if tty {
		master, slave, err := openPTY()
		if err != nil {
			return nil, err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		err = cmd.Start()
		slave.Close()
		if err != nil {
			master.Close()
			return nil, err
		}
		p.out, p.input = master, master
	} else {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		// stdout and stderr share one pipe, so they interleave as written;
		// stdin is /dev/null.
		cmd.Stdout, cmd.Stderr = w, w
		err = cmd.Start()
		w.Close()
		if err != nil {
			r.Close()
			return nil, err
		}
		p.out = r
	}
	p.started = time.Now()
	go p.read()
	go p.wait()
	return p, nil
}

// notifyLocked wakes everything waiting on a change.
func (p *process) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *process) read() {
	buf := make([]byte, 8192)
	for {
		n, err := p.out.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			p.mu.Lock()
			p.pending.push(chunk)
			p.transcript.push(chunk)
			p.notifyLocked()
			p.mu.Unlock()
			select {
			case p.chunks <- chunk:
			default: // a slow listener misses live output; the end event has it all
			}
		}
		if err != nil {
			break
		}
	}
	p.out.Close()
	close(p.chunks)
	p.mu.Lock()
	close(p.closedCh)
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *process) wait() {
	_ = p.cmd.Wait()
	code := exitStatus(p.cmd.ProcessState)
	p.mu.Lock()
	p.exited, p.code = true, code
	close(p.exitedCh)
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *process) hasExited() bool {
	select {
	case <-p.exitedCh:
		return true
	default:
		return false
	}
}

func (p *process) exitCode() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code
}

func (p *process) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return string(p.transcript.withMarker())
}

// outputTail is the last n bytes of the output (without copying the rest:
// List calls it for every process).
func (p *process) outputTail(n int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := &p.transcript
	if len(t.tail) >= n {
		return string(t.tail[len(t.tail)-n:])
	}
	// The tail is short only while nothing was omitted: head and tail are
	// contiguous.
	head := t.head[max(0, len(t.head)-(n-len(t.tail))):]
	return string(head) + string(t.tail)
}

// terminate kills the process group. The output is closed shortly after,
// even if something outside the group still holds it open.
func (p *process) terminate() {
	p.terminated.Store(true)
	_ = killGroup(p.cmd)
	p.closeOutputSoon()
}

// release is for a collected process: it has exited, and whatever it
// left behind in its group goes too.
func (p *process) release() {
	_ = killGroup(p.cmd)
	p.closeOutputSoon()
}

func (p *process) closeOutputSoon() {
	go func() {
		select {
		case <-p.closedCh:
		case <-time.After(trailingOutputGrace * 2):
			p.out.Close()
		}
	}()
}

func (p *process) interrupt() error { return interruptGroup(p.cmd) }

func (p *process) write(s string) error {
	if _, err := p.input.WriteString(s); err != nil {
		return ErrWriteToStdin
	}
	return nil
}

// acquire takes the interaction lock, or gives up when ctx ends.
func (p *process) acquire(ctx context.Context) bool {
	select {
	case p.lock <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (p *process) releaseLock() { <-p.lock }

// inUse reports whether a call (or the end event) holds the lock.
func (p *process) inUse() bool {
	select {
	case p.lock <- struct{}{}:
		<-p.lock
		return false
	default:
		return true
	}
}

// collect drains output until the deadline, or until the process has
// exited and its output closed (waiting at most 50 ms for the close: a
// child it left behind may hold the output open). It is Codex's
// collect_output_until_deadline. aborted is set when ctx ended first.
func (p *process) collect(ctx context.Context, deadline time.Time) (out headTail, aborted bool) {
	out = newHeadTail(OutputMaxBytes)
	var postExit time.Time
	for {
		p.mu.Lock()
		changed := p.changed
		drained := p.pending
		p.pending = newHeadTail(OutputMaxBytes)
		exited := p.exited
		p.mu.Unlock()
		closed := isClosed(p.closedCh)
		if drained.total() > 0 {
			out.pushBuffer(drained)
			if !time.Now().Before(deadline) {
				return out, false
			}
			continue
		}
		if exited && closed {
			return out, false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return out, false
		}
		if exited {
			if postExit.IsZero() {
				postExit = time.Now().Add(min(remaining, postExitCloseWait))
			}
			remaining = time.Until(postExit)
			if remaining <= 0 {
				return out, false
			}
		}
		t := time.NewTimer(remaining)
		select {
		case <-changed:
			t.Stop()
		case <-ctx.Done():
			t.Stop()
			return out, true
		case <-t.C:
			return out, false
		}
	}
}

func isClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// stream sends the output as it comes to emit, in pieces of at most
// 8 KiB that end on a character boundary, at most MaxOutputDeltas of
// them. It stops 100 ms after the process exits (or when the output
// closes), as Codex's start_streaming_output does, then closes drainedCh.
func (p *process) stream(emit func([]byte)) {
	defer close(p.drainedCh)
	remaining := MaxOutputDeltas
	send := func(b []byte) {
		if len(b) > 0 && remaining > 0 {
			remaining--
			emit(b)
		}
	}
	var pending []byte
	push := func(b []byte) {
		data := append(pending, b...)
		pending = nil
		for len(data) > outputDeltaMaxBytes {
			cut := utf8Boundary(data[:outputDeltaMaxBytes])
			if cut == 0 {
				cut = outputDeltaMaxBytes
			}
			send(data[:cut:cut])
			data = data[cut:]
		}
		cut := utf8Boundary(data)
		send(data[:cut:cut])
		pending = append([]byte(nil), data[cut:]...)
	}
	exited := p.exitedCh
	var grace <-chan time.Time
	var closed chan struct{}
loop:
	for {
		select {
		case <-exited:
			exited, closed = nil, p.closedCh
			grace = time.After(trailingOutputGrace)
		case <-grace:
			break loop
		case <-closed:
			break loop
		case c, ok := <-p.chunks:
			if !ok {
				break loop
			}
			push(c)
		}
	}
	if isClosed(p.closedCh) {
		for c := range p.chunks {
			push(c)
		}
	}
	send(pending)
}

// utf8Boundary is the length of b without an incomplete character at its
// end.
func utf8Boundary(b []byte) int {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return i
			}
			break
		}
	}
	return len(b)
}
