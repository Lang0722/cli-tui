//go:build linux

package unifiedexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu     sync.Mutex
	events []any
	ended  chan End
}

func newRecorder() *recorder { return &recorder{ended: make(chan End, 64)} }

func (r *recorder) add(e any) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}
func (r *recorder) Begin(e Begin)             { r.add(e) }
func (r *recorder) Output(e Output)           { r.add(e) }
func (r *recorder) End(e End)                 { r.add(e); r.ended <- e }
func (r *recorder) Interaction(e Interaction) { r.add(e) }

func (r *recorder) all() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any(nil), r.events...)
}

func (r *recorder) waitEnd(t *testing.T) End {
	t.Helper()
	select {
	case e := <-r.ended:
		return e
	case <-time.After(10 * time.Second):
		t.Fatal("no end event")
		return End{}
	}
}

func newManager(t *testing.T, rec *recorder) *Manager {
	t.Helper()
	m := New(Config{Shell: "/bin/bash", Cwd: t.TempDir(), Events: rec})
	m.DeterministicIDs()
	t.Cleanup(m.Close)
	return m
}

func noLogin() *bool { f := false; return &f }

func run(t *testing.T, m *Manager, cmd string, yield time.Duration, tty bool) Result {
	t.Helper()
	r, err := m.Exec(context.Background(), ExecRequest{CallID: "call-" + cmd, Cmd: cmd, YieldTime: yield, TTY: tty, Login: noLogin()})
	if err != nil {
		t.Fatalf("exec %q: %v", cmd, err)
	}
	return r
}

func poll(t *testing.T, m *Manager, id int, chars string, yield time.Duration) Result {
	t.Helper()
	r, err := m.WriteStdin(context.Background(), WriteRequest{ProcessID: id, Chars: chars, YieldTime: yield})
	if err != nil {
		t.Fatalf("write_stdin %d %q: %v", id, chars, err)
	}
	return r
}

func TestShortCommand(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	r := run(t, m, "echo hello; echo oops >&2; exit 3", 0, false)
	if r.Running() || r.ExitCode == nil || *r.ExitCode != 3 {
		t.Fatalf("result: %+v", r)
	}
	if r.Output != "hello\noops\n" {
		t.Fatalf("output %q", r.Output)
	}
	text := r.Text()
	want := regexp.MustCompile(`^Chunk ID: [0-9a-f]{6}\nWall time: \d+\.\d{4} seconds\nProcess exited with code 3\nOriginal token count: 3\nOutput:\nhello\noops\n$`)
	if !want.MatchString(text) {
		t.Fatalf("text:\n%s", text)
	}
	end := rec.waitEnd(t)
	if end.CallID != r.CallID || end.ExitCode != 3 || end.Output != "hello\noops\n" || end.ProcessID != 1000 {
		t.Fatalf("end %+v", end)
	}
	evs := rec.all()
	if b, ok := evs[0].(Begin); !ok || b.ProcessID != 1000 || strings.Join(b.Command, " ") != "/bin/bash -c echo hello; echo oops >&2; exit 3" {
		t.Fatalf("first event %#v", evs[0])
	}
	if len(m.List()) != 0 || len(m.Snapshot().Sessions) != 0 {
		t.Fatal("a finished command is kept")
	}
}

func TestEnvironment(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, `echo "$TERM $NO_COLOR $PAGER $LC_ALL"; pwd`, 0, false)
	lines := strings.Split(strings.TrimSpace(r.Output), "\n")
	if lines[0] != "dumb 1 cat C.UTF-8" || lines[1] != m.cfg.Cwd {
		t.Fatalf("output %q", r.Output)
	}
}

// A command outlives its first wait; a poll collects its exit, after
// which the session ID is unknown.
func TestBackgroundThenPoll(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	r := run(t, m, "echo start; sleep 1; echo done", 250*time.Millisecond, false)
	if !r.Running() || r.ProcessID != 1000 || r.ExitCode != nil || r.Output != "start\n" {
		t.Fatalf("first: %+v", r)
	}
	if !strings.Contains(r.Text(), "\nProcess running with session ID 1000\n") {
		t.Fatalf("text:\n%s", r.Text())
	}
	if l := m.List(); len(l) != 1 || l[0].ProcessID != 1000 || l[0].Cmd != "echo start; sleep 1; echo done" || l[0].Output != "start\n" || l[0].PID == 0 {
		t.Fatalf("list %+v", l)
	}
	if got := m.Snapshot().Fragment(); !strings.Contains(got, "\n1000: running\n</command_sessions>") {
		t.Fatalf("snapshot:\n%s", got)
	}
	start := time.Now()
	p := poll(t, m, 1000, "", 0) // waits at least 5 s, unless it exits
	if time.Since(start) > 4*time.Second {
		t.Fatal("the poll did not return when the process exited")
	}
	if p.Running() || p.ExitCode == nil || *p.ExitCode != 0 || p.Output != "done\n" || p.CallID != r.CallID {
		t.Fatalf("poll: %+v", p)
	}
	_, err := m.WriteStdin(context.Background(), WriteRequest{ProcessID: 1000})
	var unknown *UnknownProcessError
	if !errors.As(err, &unknown) || ToolError(ToolWriteStdin, err, 0) != "write_stdin failed: Unknown process id 1000" {
		t.Fatalf("second poll: %v", err)
	}
	end := rec.waitEnd(t)
	if end.Output != "start\ndone\n" || end.ExitCode != 0 {
		t.Fatalf("end %+v", end)
	}
}

// A process that exits after its call returned stays until polled: the
// snapshot says so, and the watcher sends its end event.
func TestExitedUntilCollected(t *testing.T) {
	rec := newRecorder()
	var exits []End
	var mu sync.Mutex
	m := New(Config{Shell: "/bin/bash", Events: rec, OnExit: func(e End) { mu.Lock(); exits = append(exits, e); mu.Unlock() }})
	m.DeterministicIDs()
	t.Cleanup(m.Close)
	r := run(t, m, "sleep 0.5; echo late; exit 7", 250*time.Millisecond, false)
	if !r.Running() {
		t.Fatalf("%+v", r)
	}
	end := rec.waitEnd(t)
	if end.ExitCode != 7 || end.Output != "late\n" {
		t.Fatalf("end %+v", end)
	}
	snap := m.Snapshot()
	if len(snap.Sessions) != 1 || !snap.Sessions[0].Exited || !strings.Contains(snap.Fragment(), "1000: exited; poll to collect") {
		t.Fatalf("snapshot %+v", snap)
	}
	if len(m.List()) != 0 {
		t.Fatal("List shows an exited process")
	}
	mu.Lock()
	if len(exits) != 1 || !exits[0].Uncollected {
		t.Fatalf("OnExit %+v", exits)
	}
	mu.Unlock()
	p := poll(t, m, 1000, "", 0)
	if *p.ExitCode != 7 || p.Output != "late\n" {
		t.Fatalf("poll %+v", p)
	}
	if got := m.Snapshot().Fragment(); got != "<command_sessions>\nCurrent command sessions for this thread (supersedes earlier snapshots). Exited sessions retain results for write_stdin. In-use sessions are temporarily busy with a tool interaction or result finalization.\nNone.\n</command_sessions>" {
		t.Fatalf("empty snapshot:\n%s", got)
	}
}

func TestTTYInteraction(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	r := run(t, m, "cat", 300*time.Millisecond, true)
	if !r.Running() {
		t.Fatalf("%+v", r)
	}
	w := poll(t, m, r.ProcessID, "hello\n", 500*time.Millisecond)
	if !w.Running() || !strings.Contains(w.Output, "hello") {
		t.Fatalf("write: %+v", w)
	}
	var inter []Interaction
	for _, e := range rec.all() {
		if i, ok := e.(Interaction); ok {
			inter = append(inter, i)
		}
	}
	if len(inter) != 1 || inter[0].Stdin != "hello\n" || inter[0].CallID != "call-cat" || inter[0].ProcessID != r.ProcessID {
		t.Fatalf("interactions %+v", inter)
	}
	// Ctrl+D ends cat.
	e := poll(t, m, r.ProcessID, "\x04", 2*time.Second)
	if e.Running() || *e.ExitCode != 0 {
		t.Fatalf("eof: %+v", e)
	}
}

func TestPipeStdin(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, "sleep 30", 250*time.Millisecond, false)
	_, err := m.WriteStdin(context.Background(), WriteRequest{ProcessID: r.ProcessID, Chars: "x"})
	if !errors.Is(err, ErrStdinClosed) {
		t.Fatalf("write: %v", err)
	}
	// Ctrl+C is sent as SIGINT.
	p := poll(t, m, r.ProcessID, "\x03", time.Second)
	if p.Running() || *p.ExitCode != 130 {
		t.Fatalf("interrupt: %+v", p)
	}
}

func TestTTYDisabled(t *testing.T) {
	m := New(Config{DisableTTY: true})
	defer m.Close()
	_, err := m.Exec(context.Background(), ExecRequest{Cmd: "true", TTY: true})
	if ToolError(ToolExecCommand, err, 0) != "TTY execution is disabled by config; omit `tty` or set it to false." {
		t.Fatal(err)
	}
}

// An interrupted call returns; the process keeps running, a background
// terminal, until it is terminated.
func TestAbortKeepsProcess(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(400*time.Millisecond, cancel)
	r, err := m.Exec(ctx, ExecRequest{CallID: "c1", Cmd: "echo up; sleep 30", Login: noLogin()})
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("exec: %v %+v", err, r)
	}
	if got := ToolError(ToolExecCommand, err, 1240*time.Millisecond); got != "Wall time: 1.2 seconds\naborted by user" {
		t.Fatalf("aborted text %q", got)
	}
	l := m.List()
	if len(l) != 1 || l[0].CallID != "c1" {
		t.Fatalf("list %+v", l)
	}
	if s := m.Snapshot(); len(s.Sessions) != 1 || s.Sessions[0].Exited {
		t.Fatalf("snapshot %+v", s)
	}
	if !m.Terminate(l[0].ProcessID) || m.Terminate(l[0].ProcessID) {
		t.Fatal("terminate")
	}
	end := rec.waitEnd(t)
	if end.ExitCode != 137 || end.Output != "up\n" {
		t.Fatalf("end %+v", end)
	}
}

func TestCleanAll(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	for i := range 3 {
		run(t, m, fmt.Sprintf("sleep 30; echo %d", i), 250*time.Millisecond, i == 1)
	}
	if n := m.CleanAll(); n != 3 {
		t.Fatalf("cleaned %d", n)
	}
	for range 3 {
		if e := rec.waitEnd(t); e.ExitCode != 137 {
			t.Fatalf("end %+v", e)
		}
	}
	if len(m.List()) != 0 {
		t.Fatal("still listed")
	}
}

func TestPollAbort(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, "sleep 30", 250*time.Millisecond, false)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := m.WriteStdin(ctx, WriteRequest{ProcessID: r.ProcessID})
	if !errors.Is(err, ErrAborted) || ToolError(ToolWriteStdin, err, 300*time.Millisecond) != "aborted by user after 0.3s" {
		t.Fatalf("poll: %v", err)
	}
	if len(m.List()) != 1 {
		t.Fatal("the process went with the call")
	}
}

func TestTruncation(t *testing.T) {
	m := newManager(t, newRecorder())
	r, err := m.Exec(context.Background(), ExecRequest{Cmd: "seq 1 2000", MaxOutputTokens: 10, Login: noLogin()})
	if err != nil {
		t.Fatal(err)
	}
	got := r.Truncated()
	// seq 1 2000 writes 8893 bytes; 10 tokens keep 20 bytes at each end.
	want := "Warning: truncated output (original token count: 2224)\nTotal output lines: 2000\n\n1\n2\n3\n4\n5\n6\n7\n8\n9\n10…2214 tokens truncated…1997\n1998\n1999\n2000\n"
	if got != want {
		t.Fatalf("truncated:\n%q\nwant\n%q", got, want)
	}
	if r.OriginalTokenCount != 2224 {
		t.Fatalf("tokens %d", r.OriginalTokenCount)
	}
}

func TestStreamedOutput(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	run(t, m, "printf 'é%.0s' $(seq 1 6000)", 0, false) // 12000 bytes of 2-byte characters
	rec.waitEnd(t)
	var got strings.Builder
	n := 0
	for _, e := range rec.all() {
		if o, ok := e.(Output); ok {
			if len(o.Chunk) > outputDeltaMaxBytes || !utf8Valid(o.Chunk) {
				t.Fatalf("delta of %d bytes, valid %v", len(o.Chunk), utf8Valid(o.Chunk))
			}
			got.Write(o.Chunk)
			n++
		}
	}
	if got.String() != strings.Repeat("é", 6000) || n < 2 {
		t.Fatalf("streamed %d bytes in %d deltas", got.Len(), n)
	}
}

func utf8Valid(b []byte) bool { return strings.ToValidUTF8(string(b), "?") == string(b) }

func TestHeadTail(t *testing.T) {
	b := newHeadTail(10)
	b.push([]byte("0123456789abcdef"))
	if string(b.withMarker()) != "01234\n... 6 bytes omitted ...\nbcdef" || b.total() != 16 {
		t.Fatalf("%q", b.withMarker())
	}
	// pushBuffer keeps the summary of the concatenation.
	x, y := newHeadTail(10), newHeadTail(10)
	x.push([]byte("abc"))
	y.push([]byte("0123456789XY"))
	x.pushBuffer(y)
	whole := newHeadTail(10)
	whole.push([]byte("abc0123456789XY"))
	if string(x.withMarker()) != string(whole.withMarker()) || x.total() != whole.total() {
		t.Fatalf("pushBuffer %q, want %q", x.withMarker(), whole.withMarker())
	}
}

func TestRenderOmitted(t *testing.T) {
	got := renderOutput("ab\n... 5 bytes omitted ...\ncd", 5, 100, 3)
	if got != "ab\n... 5 bytes omitted ...\ncd" {
		t.Fatalf("%q", got)
	}
	long := strings.Repeat("x", 50) + "\n... 9 bytes omitted ...\n" + strings.Repeat("y", 50)
	got = renderOutput(long, 9, 10, 99)
	if !strings.HasPrefix(got, "Warning: truncated output (original token count: 99)\n... 9 bytes omitted ...\n\nxxxxxxxxxxxxxxxxxxxx…") {
		t.Fatalf("%q", got)
	}
}

func TestPrunePolicy(t *testing.T) {
	base := time.Now()
	var cands []pruneCandidate
	for i := range 12 {
		cands = append(cands, pruneCandidate{id: 1000 + i, lastUsed: base.Add(time.Duration(i) * time.Second), exited: i == 2 || i == 10})
	}
	// 1002 is the oldest exited one outside the 8 most recent.
	if id, _ := pickPrune(cands); id != 1002 {
		t.Fatalf("picked %d", id)
	}
	cands[2].exited = false
	// 1010 has exited but is protected: the oldest live one goes.
	if id, _ := pickPrune(cands); id != 1000 {
		t.Fatalf("picked %d", id)
	}
	if _, ok := pickPrune(cands[:8]); ok {
		t.Fatal("pruned a protected process")
	}
}

func TestPruneAtCapacity(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	m.maxProcs = 10
	for i := range m.maxProcs {
		r := run(t, m, "sleep 30", 250*time.Millisecond, false)
		if r.ProcessID != 1000+i {
			t.Fatalf("id %d", r.ProcessID)
		}
	}
	run(t, m, "sleep 30", 250*time.Millisecond, false)
	if e := rec.waitEnd(t); e.ProcessID != 1000 || e.ExitCode != 137 {
		t.Fatalf("pruned %+v", e)
	}
	if n := len(m.List()); n != m.maxProcs {
		t.Fatalf("%d running", n)
	}
}

func TestParseArgs(t *testing.T) {
	r, err := ParseExecArgs("c", []byte(`{"cmd":"ls","tty":true,"yield_time_ms":1000,"max_output_tokens":50}`))
	if err != nil || r.Cmd != "ls" || !r.TTY || r.YieldTime != time.Second || r.MaxOutputTokens != 50 || r.CallID != "c" {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := ParseExecArgs("c", []byte(`{}`)); err == nil {
		t.Fatal("cmd is required")
	}
	w, err := ParseWriteArgs("w", []byte(`{"session_id":4821}`))
	if err != nil || w.ProcessID != 4821 || w.Chars != "" || w.YieldTime != 0 {
		t.Fatalf("%+v %v", w, err)
	}
	if got := clampWriteYield(0, true, DefaultMaxPollYield); got != MinEmptyYieldTime {
		t.Fatalf("poll yield %v", got)
	}
	if got := clampWriteYield(time.Hour, true, DefaultMaxPollYield); got != DefaultMaxPollYield {
		t.Fatalf("poll yield %v", got)
	}
	if got := clampWriteYield(0, false, DefaultMaxPollYield); got != 250*time.Millisecond {
		t.Fatalf("write yield %v", got)
	}
	if got := clampWriteYield(time.Hour, false, DefaultMaxPollYield); got != MaxYieldTime {
		t.Fatalf("write yield %v", got)
	}
	if ClampExecYield(0) != DefaultExecYield || ClampExecYield(time.Millisecond) != MinYieldTime || ClampExecYield(time.Hour) != MaxYieldTime {
		t.Fatal("exec yield")
	}
}

// A relative workdir is relative to the session's directory, which
// SetCwd changes for later commands.
func TestWorkdirAndSetCwd(t *testing.T) {
	m := newManager(t, newRecorder())
	base := m.cfg.Cwd
	if err := os.Mkdir(filepath.Join(base, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := m.Exec(context.Background(), ExecRequest{CallID: "rel", Cmd: "pwd", Workdir: "sub", Login: noLogin()})
	if err != nil || strings.TrimSpace(r.Output) != filepath.Join(base, "sub") {
		t.Fatalf("relative workdir: %v %q", err, r.Output)
	}
	other := t.TempDir()
	m.SetCwd(other)
	if r := run(t, m, "pwd", 0, false); strings.TrimSpace(r.Output) != other {
		t.Fatalf("after SetCwd: %q", r.Output)
	}
	r, err = m.Exec(context.Background(), ExecRequest{CallID: "abs", Cmd: "pwd", Workdir: base, Login: noLogin()})
	if err != nil || strings.TrimSpace(r.Output) != base {
		t.Fatalf("absolute workdir: %v %q", err, r.Output)
	}
}

// List keeps only the end of a long output.
func TestListOutputIsTheTail(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, `head -c 3000000 /dev/zero | tr '\0' x; echo; for i in $(seq 3000); do printf 'é'; done; echo; echo last line; sleep 30`, 500*time.Millisecond, false)
	if !r.Running() {
		t.Fatalf("not running: %+v", r)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		l := m.List()
		if len(l) == 1 && strings.HasSuffix(l[0].Output, "last line\n") {
			if out := l[0].Output; len(out) > infoOutputMax || out != "last line\n" {
				t.Fatalf("output of %d bytes: %q", len(out), out[:min(len(out), 40)])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("list %+v", l)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
