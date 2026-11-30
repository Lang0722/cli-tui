package unifiedexec

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Limits and defaults, Codex's (core/src/unified_exec/mod.rs).
const (
	MinYieldTime        = 250 * time.Millisecond  // every call waits at least this long
	MinEmptyYieldTime   = 5 * time.Second         // a poll (empty write_stdin) waits at least this long
	MaxYieldTime        = 30 * time.Second        // exec_command and non-empty writes wait at most this long
	DefaultExecYield    = 10 * time.Second        // exec_command's yield_time_ms default
	DefaultWriteYield   = 250 * time.Millisecond  // write_stdin's yield_time_ms default
	DefaultMaxPollYield = 300 * time.Second       // a poll's longest wait (background_terminal_max_timeout)
	DefaultOutputTokens = 10_000                  // max_output_tokens default
	OutputMaxBytes      = 1 << 20                 // output kept per call, and per transcript
	MaxProcesses        = 64                      // retained processes before the oldest are pruned
	protectedRecent     = 8                       // the most recently used are never pruned
	earlyExitGrace      = 150 * time.Millisecond  // a command that exits this fast is never stored
	postExitCloseWait   = 50 * time.Millisecond   // how long a call waits for output to close after exit
	trailingOutputGrace = 100 * time.Millisecond  // live output still sent after exit
	ttyWriteSettle      = 100 * time.Millisecond  // after writing to a PTY, before collecting
	outputDeltaMaxBytes = 8192                    // one live output event
	MaxOutputDeltas     = 10_000                  // live output events per process
	interruptInput      = "\x03"                  // the only input a process without a PTY accepts
	minProcessID        = 1000                    // session IDs are random in [1000, 100000)
	maxProcessID        = 100_000                 //
	endEventWait        = 2 * trailingOutputGrace // Exec waits this long for live output before its end event
	maxEndWait          = 2 * time.Second         // a call returning an exit waits at most this long for its end event
	maxYieldMs          = 1 << 40                 // yield_time_ms above this is clamped (before it can overflow)
)

// Env is set on top of every command's environment: no colors, no
// pagers, a dumb terminal and UTF-8 (Codex's UNIFIED_EXEC_ENV).
var Env = []string{
	"NO_COLOR=1", "TERM=dumb", "LANG=C.UTF-8", "LC_CTYPE=C.UTF-8", "LC_ALL=C.UTF-8",
	"COLORTERM=", "PAGER=cat", "GIT_PAGER=cat", "GH_PAGER=cat", "CODEX_CI=1",
}

// Config configures a Manager. The zero value works.
type Config struct {
	// Shell runs the commands as Shell -lc CMD (-c without login).
	// Default: $SHELL, else /bin/bash.
	Shell string
	// Cwd is where commands run without a workdir, and what a relative
	// workdir is relative to (Manager.SetCwd changes it). Default: the
	// current directory.
	Cwd string
	// Env is the base environment (Env is set on top). Default:
	// os.Environ().
	Env []string
	// MaxPollYield caps how long a poll waits (at least 5 s). Default
	// 300 s.
	MaxPollYield time.Duration
	// MaxOutputTokens caps the max_output_tokens a call may ask for
	// (Codex caps it at the model's truncation policy). Default: no cap
	// below the 1 MiB a call collects.
	MaxOutputTokens int
	// DisableTTY refuses exec_command with tty=true.
	DisableTTY bool
	// Events receives what a UI shows of the processes. May be nil.
	Events Events
	// OnExit, if set, is called when a process that outlived its
	// exec_command call's first wait has exited and its end event was
	// sent: the hook for a backend that tells its agent when background
	// work finishes (push) instead of letting it poll (Codex's model).
	// End.Uncollected tells whether a call has seen the exit yet. It runs
	// on the watcher's goroutine, without locks held.
	OnExit func(End)
}

// Manager runs the commands of one conversation (Codex keeps one per
// session) and keeps the ones that are still running, or that exited
// without the model collecting their output, until a write_stdin call
// collects them. Processes outlive turns and interrupts: only Terminate,
// CleanAll, Close and pruning (a 65th process) stop them.
type Manager struct {
	cfg Config

	mu       sync.Mutex
	procs    map[int]*process
	reserved map[int]bool
	gen      int // CleanAll's count: an Exec started before one is not stored after it
	closed   bool
	watchers sync.WaitGroup
	nextID   int // deterministic IDs (tests); 0 = random
	maxProcs int // MaxProcesses (tests lower it)
}

// New returns a Manager.
func New(cfg Config) *Manager {
	if cfg.Shell == "" {
		cfg.Shell = os.Getenv("SHELL")
		if cfg.Shell == "" {
			cfg.Shell = "/bin/bash"
		}
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	if cfg.MaxPollYield == 0 {
		cfg.MaxPollYield = DefaultMaxPollYield
	}
	cfg.MaxPollYield = max(cfg.MaxPollYield, MinEmptyYieldTime)
	if cfg.Events == nil {
		cfg.Events = nopEvents{}
	}
	return &Manager{cfg: cfg, procs: map[int]*process{}, reserved: map[int]bool{}, maxProcs: MaxProcesses}
}

// SetCwd changes the directory later commands run in (the session's /cd).
// Running processes keep theirs.
func (m *Manager) SetCwd(dir string) {
	m.mu.Lock()
	m.cfg.Cwd = dir
	m.mu.Unlock()
}

// workdir is where a command with workdir dir runs: Config.Cwd, or dir
// resolved against it.
func (m *Manager) workdir(dir string) string {
	m.mu.Lock()
	cwd := m.cfg.Cwd
	m.mu.Unlock()
	if dir == "" {
		return cwd
	}
	if !filepath.IsAbs(dir) && cwd != "" {
		return filepath.Join(cwd, dir)
	}
	return dir
}

// DeterministicIDs makes session IDs count up from 1000 (for tests).
func (m *Manager) DeterministicIDs() {
	m.mu.Lock()
	m.nextID = minProcessID
	m.mu.Unlock()
}

// ExecRequest is an exec_command call.
type ExecRequest struct {
	CallID string // the tool call; the process's events carry it
	Cmd    string
	// Workdir defaults to Config.Cwd; a relative one is relative to it.
	Workdir string
	// TTY runs the command in a pseudo-terminal, which keeps its stdin
	// open for write_stdin. Without one stdin is /dev/null.
	TTY bool
	// YieldTime is how long to wait for the command to finish before
	// returning a session ID (0: 10 s; clamped to 250 ms..30 s).
	YieldTime time.Duration
	// MaxOutputTokens bounds the output in Result.Text (0: 10000).
	MaxOutputTokens int
	// Shell overrides Config.Shell.
	Shell string
	// Login runs a login shell (-lc); nil means true.
	Login *bool
}

// ClampExecYield is exec_command's wait: yield (0 for the default)
// clamped to 250 ms..30 s.
func ClampExecYield(yield time.Duration) time.Duration {
	if yield == 0 {
		yield = DefaultExecYield
	}
	return min(max(yield, MinYieldTime), MaxYieldTime)
}

// clampWriteYield is write_stdin's wait: at least 250 ms; a poll waits
// 5 s..maxPoll, a write at most 30 s.
func clampWriteYield(yield time.Duration, poll bool, maxPoll time.Duration) time.Duration {
	if yield == 0 {
		yield = DefaultWriteYield
	}
	yield = max(yield, MinYieldTime)
	if poll {
		return min(max(yield, MinEmptyYieldTime), maxPoll)
	}
	return min(yield, MaxYieldTime)
}

func (m *Manager) argv(r ExecRequest) []string {
	shell := r.Shell
	if shell == "" {
		shell = m.cfg.Shell
	}
	if r.Login == nil || *r.Login {
		return []string{shell, "-lc", r.Cmd}
	}
	return []string{shell, "-c", r.Cmd}
}

// Exec runs exec_command: it starts the command and collects its output
// until it exits or the yield time passes. A command still running then
// is kept; the result carries its session ID for WriteStdin.
//
// When ctx ends first (the user interrupted the turn) Exec returns
// ErrAborted and the command keeps running, as a background terminal.
//
// Events: Begin, then Output as it is written, then End when it exits:
// from Exec itself for a command that exits within 150 ms, else from a
// watcher, whenever that happens (after the turn, possibly).
func (m *Manager) Exec(ctx context.Context, r ExecRequest) (Result, error) {
	if r.TTY && m.cfg.DisableTTY {
		return Result{}, ErrTTYDisabled
	}
	id, gen, err := m.allocate()
	if err != nil {
		return Result{}, err
	}
	p, err := startProcess(m.argv(r), m.workdir(r.Workdir), append(slices.Clip(m.cfg.Env), Env...), r.TTY)
	if err != nil {
		m.unreserve(id)
		return Result{}, &CreateProcessError{err}
	}
	p.id, p.callID, p.cmdline = id, r.CallID, r.Cmd
	if p.cwd == "" {
		p.cwd, _ = os.Getwd()
	}
	select {
	case <-p.exitedCh:
	case <-ctx.Done(): // collect returns at once; the command is kept
	case <-time.After(earlyExitGrace):
	}
	m.cfg.Events.Begin(Begin{CallID: p.callID, ProcessID: id, Command: p.command, Cmd: p.cmdline, Cwd: p.cwd, TTY: p.tty})
	go p.stream(func(b []byte) {
		m.cfg.Events.Output(Output{CallID: p.callID, ProcessID: id, Chunk: b})
	})
	start := time.Now()
	stored := !p.hasExited()
	var stopped error
	if stored {
		p.initial.Store(true)
		if stopped = m.store(p, start, gen); stopped != nil {
			// The manager was closed, or /stop ran, while it started: it
			// is stopped like the others, and reported as a short command.
			p.terminate()
			stored = false
			select {
			case <-p.exitedCh:
			case <-time.After(maxEndWait):
			}
		}
	}
	collected, aborted := p.collect(ctx, start.Add(ClampExecYield(r.YieldTime)))
	wall := time.Since(start)
	if !stored {
		m.finishShort(p, wall)
		m.unreserve(id)
		if errors.Is(stopped, ErrClosed) {
			return Result{}, ErrClosed
		}
	}
	if aborted {
		if stored {
			m.mu.Lock()
			p.initial.Store(false)
			p.outlived = true
			m.mu.Unlock()
		}
		return Result{CallID: p.callID, WallTime: wall}, ErrAborted
	}
	res := m.result(p, collected, wall, r.MaxOutputTokens)
	if stored {
		switch st, code := m.refresh(p, true); st {
		case alive:
			res.ProcessID = id
		case exited:
			res.ExitCode = &code
			m.awaitEnd(ctx, p)
		default:
			return Result{}, &UnknownProcessError{id}
		}
	} else {
		code := p.exitCode()
		res.ExitCode = &code
	}
	return res, nil
}

// finishShort sends the end event of a command that exited before it was
// stored: Exec's own, once its live output is out (or, when the listener
// is slow, after the streamer was told to stop: no output event follows
// the end).
func (m *Manager) finishShort(p *process, wall time.Duration) {
	select {
	case <-p.drainedCh:
	case <-time.After(endEventWait):
		p.stopStream()
		<-p.drainedCh
	}
	m.cfg.Events.End(End{CallID: p.callID, ProcessID: p.id, Command: p.command, Cmd: p.cmdline, Cwd: p.cwd,
		ExitCode: p.exitCode(), Output: p.output(), Duration: wall})
	close(p.endSent)
	p.release()
}

// awaitEnd waits until p's watcher has sent its end event, so that a
// call reporting the exit returns after the UI heard of it.
func (m *Manager) awaitEnd(ctx context.Context, p *process) {
	t := time.NewTimer(maxEndWait)
	defer t.Stop()
	select {
	case <-p.endSent:
	case <-ctx.Done():
	case <-t.C:
	}
}

func (m *Manager) result(p *process, collected headTail, wall time.Duration, maxTokens int) Result {
	if maxTokens <= 0 {
		maxTokens = DefaultOutputTokens
	}
	if m.cfg.MaxOutputTokens > 0 {
		maxTokens = min(maxTokens, m.cfg.MaxOutputTokens)
	}
	// More than the collected bytes is no different (and the byte budget
	// must not overflow).
	maxTokens = min(maxTokens, OutputMaxBytes/bytesPerToken+1)
	return Result{
		CallID: p.callID, ChunkID: chunkID(), WallTime: wall,
		Output: strings.ToValidUTF8(string(collected.withMarker()), "\uFFFD"), omitted: collected.omitted,
		OriginalTokenCount: ApproxTokens(collected.total()), MaxOutputTokens: maxTokens,
	}
}

// WriteRequest is a write_stdin call.
type WriteRequest struct {
	CallID    string // the write_stdin call itself
	ProcessID int    // session_id
	// Chars is written to the process's PTY; "" polls. Without a PTY only
	// "\x03" is accepted, which sends SIGINT.
	Chars string
	// YieldTime: 0 is 250 ms; a poll waits 5 s..MaxPollYield, a write
	// 250 ms..30 s. A process that exits ends the wait early.
	YieldTime       time.Duration
	MaxOutputTokens int
}

// WriteStdin runs write_stdin: it writes the input (if any), then
// collects the output until the process exits or the yield time passes.
// A process that has exited is collected: its result has the exit code,
// and its session ID is unknown from then on.
//
// One call at a time per process: a second waits for the first.
func (m *Manager) WriteStdin(ctx context.Context, r WriteRequest) (Result, error) {
	p := m.lookup(r.ProcessID)
	if p == nil {
		return Result{}, &UnknownProcessError{r.ProcessID}
	}
	start := time.Now()
	if !p.acquire(ctx) {
		return Result{CallID: p.callID, WallTime: time.Since(start)}, ErrAborted
	}
	locked := true
	defer func() {
		if locked {
			p.releaseLock()
		}
	}()
	// It may have been collected or terminated while this call waited.
	if !m.touch(p) {
		return Result{}, &UnknownProcessError{r.ProcessID}
	}
	if r.Chars != "" && !p.hasExited() {
		switch {
		case !p.tty && r.Chars == interruptInput:
			if err := p.interrupt(); err != nil {
				return Result{}, err
			}
		case !p.tty:
			return Result{}, ErrStdinClosed
		default:
			// A failed write leaves the process alone (Codex terminates
			// only a process that failed).
			if err := p.write(ctx, r.Chars); errors.Is(err, ErrAborted) {
				return Result{CallID: p.callID, WallTime: time.Since(start)}, ErrAborted
			} else if err != nil {
				return Result{}, err
			} else if !sleepCtx(ctx, ttyWriteSettle) {
				return Result{CallID: p.callID, WallTime: time.Since(start)}, ErrAborted
			}
		}
	}
	start = time.Now()
	yield := clampWriteYield(r.YieldTime, r.Chars == "", m.cfg.MaxPollYield)
	collected, aborted := p.collect(ctx, start.Add(yield))
	wall := time.Since(start)
	if aborted {
		return Result{CallID: p.callID, WallTime: wall}, ErrAborted
	}
	res := m.result(p, collected, wall, r.MaxOutputTokens)
	switch st, code := m.refresh(p, false); st {
	case alive:
		res.ProcessID = p.id
	case exited:
		res.ExitCode = &code
	default:
		if !p.hasExited() {
			return Result{}, &UnknownProcessError{r.ProcessID}
		}
		code := p.exitCode()
		res.ExitCode = &code
	}
	if r.Chars != "" || res.Running() {
		m.cfg.Events.Interaction(Interaction{CallID: p.callID, ProcessID: p.id, Stdin: r.Chars})
	}
	if res.ExitCode != nil {
		// The watcher sends the end event once this call lets go.
		locked = false
		p.releaseLock()
		m.awaitEnd(ctx, p)
	}
	return res, nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Info describes a running process (the /ps listing; Codex's
// thread/backgroundTerminals/list).
type Info struct {
	ProcessID int
	CallID    string
	Command   []string
	Cmd       string
	Cwd       string
	PID       int // the OS process ID
	TTY       bool
	StartedAt time.Time
	// Output is the end of what it wrote (at most 4 KiB, from a line
	// start), for a UI that attaches after it started.
	Output string
}

const infoOutputMax = 4 << 10

// List returns the running processes, by session ID. Exited processes
// waiting to be collected are not listed (see Snapshot).
func (m *Manager) List() []Info {
	m.mu.Lock()
	var ps []*process
	for _, p := range m.procs {
		if !p.hasExited() {
			ps = append(ps, p)
		}
	}
	m.mu.Unlock()
	slices.SortFunc(ps, func(a, b *process) int { return a.id - b.id })
	out := make([]Info, 0, len(ps))
	for _, p := range ps {
		info := Info{ProcessID: p.id, CallID: p.callID, Command: p.command, Cmd: p.cmdline, Cwd: p.cwd,
			TTY: p.tty, StartedAt: p.started, Output: tailLines(p.outputTail(infoOutputMax+1), infoOutputMax)}
		if p.cmd.Process != nil {
			info.PID = p.cmd.Process.Pid
		}
		out = append(out, info)
	}
	return out
}

// tailLines is the end of s, at most n bytes, from a line start when s
// is longer (or from a character start when its last n bytes hold no
// newline), as valid UTF-8.
func tailLines(s string, n int) string {
	if len(s) > n {
		s = s[len(s)-n:]
		if i := strings.IndexByte(s, '\n'); i >= 0 {
			s = s[i+1:]
		}
	}
	return strings.ToValidUTF8(s, "")
}

// Terminate kills one process (Codex's
// thread/backgroundTerminals/terminate). It reports whether the session
// ID was known. Its end event follows, with exit code 137 (SIGKILL).
func (m *Manager) Terminate(id int) bool {
	p := m.lookup(id)
	if p == nil {
		return false
	}
	p.terminate()
	// The exec_command call still collecting it reports the exit itself.
	if !p.initial.Load() {
		m.remove(p)
	}
	return true
}

// CleanAll kills every process (Codex's /stop:
// thread/backgroundTerminals/clean) and reports how many there were.
// Their end events follow. A command starting meanwhile is stopped too.
func (m *Manager) CleanAll() int {
	m.mu.Lock()
	ps := make([]*process, 0, len(m.procs))
	for id, p := range m.procs {
		ps = append(ps, p)
		delete(m.reserved, id)
	}
	clear(m.procs)
	m.gen++
	m.mu.Unlock()
	for _, p := range ps {
		p.terminate()
	}
	return len(ps)
}

// Close kills every process and waits (up to 2 s) for their end events.
// Exec fails with ErrClosed afterwards.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.CleanAll()
	done := make(chan struct{})
	go func() { m.watchers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// The store.

func (m *Manager) allocate() (id, gen int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return 0, 0, ErrClosed
	}
	for {
		if m.nextID != 0 {
			id = m.nextID
			m.nextID++
		} else {
			id = minProcessID + rand.IntN(maxProcessID-minProcessID)
		}
		if !m.reserved[id] && m.procs[id] == nil {
			m.reserved[id] = true
			return id, m.gen, nil
		}
	}
}

func (m *Manager) unreserve(id int) {
	m.mu.Lock()
	delete(m.reserved, id)
	m.mu.Unlock()
}

func (m *Manager) lookup(id int) *process {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.procs[id]
}

// touch marks p used now; false if it is no longer stored.
func (m *Manager) touch(p *process) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procs[p.id] != p {
		return false
	}
	p.lastUsed = time.Now()
	return true
}

func (m *Manager) remove(p *process) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.procs[p.id] == p {
		delete(m.procs, p.id)
		delete(m.reserved, p.id)
	}
}

// errStopped: CleanAll ran while the process started.
var errStopped = errors.New("stopped while starting")

// store keeps p, pruning one process first when 64 are kept, and starts
// the watcher that sends its end event. gen is allocate's.
func (m *Manager) store(p *process, now time.Time, gen int) error {
	m.mu.Lock()
	if m.closed || gen != m.gen {
		m.mu.Unlock()
		if m.closed {
			return ErrClosed
		}
		return errStopped
	}
	pruned := m.pruneLocked()
	p.lastUsed = now
	m.procs[p.id] = p
	m.watchers.Add(1)
	m.mu.Unlock()
	go m.watch(p)
	if pruned != nil {
		pruned.terminate()
	}
	return nil
}

// watch sends p's end event once it has exited and its live output is
// out, holding the interaction lock (so that a poll sees the exit after
// the event, never before).
func (m *Manager) watch(p *process) {
	defer m.watchers.Done()
	<-p.exitedCh
	<-p.drainedCh
	p.lock <- struct{}{}
	end := End{CallID: p.callID, ProcessID: p.id, Command: p.command, Cmd: p.cmdline, Cwd: p.cwd,
		ExitCode: p.exitCode(), Output: p.output(), Duration: time.Since(p.started)}
	m.cfg.Events.End(end)
	close(p.endSent)
	m.mu.Lock()
	end.Uncollected = m.procs[p.id] == p && !p.initial.Load()
	outlived := p.outlived
	m.mu.Unlock()
	<-p.lock
	if outlived && m.cfg.OnExit != nil {
		m.cfg.OnExit(end)
	}
}

type status int

const (
	unknown status = iota
	alive
	exited
)

// refresh is a call's last look at p: an exited process is collected
// (removed, its session ID freed). initial is set for the exec_command
// call that started p: it ends that call's claim (in the same step, so
// the watcher sees either the call collecting the exit or p outliving
// it).
func (m *Manager) refresh(p *process, initial bool) (status, int) {
	m.mu.Lock()
	if initial {
		p.initial.Store(false)
	}
	if m.procs[p.id] != p {
		m.mu.Unlock()
		return unknown, 0
	}
	if !p.hasExited() {
		p.outlived = p.outlived || initial
		m.mu.Unlock()
		return alive, 0
	}
	delete(m.procs, p.id)
	delete(m.reserved, p.id)
	m.mu.Unlock()
	p.release()
	return exited, p.exitCode()
}

// pruneLocked makes room when MaxProcesses are kept: it removes the
// least recently used process, preferring one that has exited, never one
// of the 8 most recently used nor one a call is using (Codex's
// prune_processes_if_needed). The caller terminates it.
func (m *Manager) pruneLocked() *process {
	if len(m.procs) < m.maxProcs {
		return nil
	}
	cands := make([]pruneCandidate, 0, len(m.procs))
	for id, p := range m.procs {
		cands = append(cands, pruneCandidate{id, p.lastUsed, p.hasExited()})
	}
	lockedExited := false
	for {
		id, ok := pickPrune(cands)
		if !ok {
			return nil
		}
		p := m.procs[id]
		if lockedExited && !p.hasExited() {
			// An exited process is briefly busy (its end event): let the
			// store go over its soft cap rather than kill a live one.
			return nil
		}
		if !p.inUse() {
			delete(m.procs, id)
			delete(m.reserved, id)
			return p
		}
		lockedExited = lockedExited || p.hasExited()
		cands = slices.DeleteFunc(cands, func(c pruneCandidate) bool { return c.id == id })
	}
}

type pruneCandidate struct {
	id       int
	lastUsed time.Time
	exited   bool
}

// pickPrune: the least recently used exited process outside the 8 most
// recently used, else the least recently used live one outside them.
func pickPrune(cands []pruneCandidate) (int, bool) {
	if len(cands) == 0 {
		return 0, false
	}
	lru := slices.Clone(cands)
	slices.SortStableFunc(lru, func(a, b pruneCandidate) int { return a.lastUsed.Compare(b.lastUsed) })
	protected := map[int]bool{}
	for i := len(lru) - 1; i >= 0 && len(protected) < protectedRecent; i-- {
		protected[lru[i].id] = true
	}
	for _, c := range lru {
		if !protected[c.id] && c.exited {
			return c.id, true
		}
	}
	for _, c := range lru {
		if !protected[c.id] {
			return c.id, true
		}
	}
	return 0, false
}

func chunkID() string { return fmt.Sprintf("%06x", rand.IntN(1<<24)) }
