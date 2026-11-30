//go:build linux

package unifiedexec

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// headTail (with its ring and pushBuffer) against the plain definition:
// the first max/2 bytes, the last max-max/2, the rest counted.
func TestHeadTailMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for round := range 300 {
		limit := 2 + rng.IntN(40)
		var all []byte
		b := newHeadTail(limit)
		for range 1 + rng.IntN(30) {
			chunk := make([]byte, rng.IntN(3*limit))
			for i := range chunk {
				chunk[i] = byte('a' + rng.IntN(26))
			}
			all = append(all, chunk...)
			if rng.IntN(2) == 0 {
				b.push(chunk)
			} else {
				o := newHeadTail(limit)
				o.push(chunk)
				b.pushBuffer(o)
			}
		}
		want := all
		if len(all) > limit {
			h, tl := limit/2, limit-limit/2
			want = append(append(append([]byte(nil), all[:h]...), '|'), all[len(all)-tl:]...)
		}
		got := append(append(append([]byte(nil), b.head...), '|'), b.tail...)
		if len(all) <= limit {
			got = b.bytes()
		}
		if !bytes.Equal(got, want) || b.total() != len(all) {
			t.Fatalf("round %d (max %d): got %q total %d, want %q total %d", round, limit, got, b.total(), want, len(all))
		}
	}
}

// A PTY command that redirects all of its stdio keeps running: the
// terminal is not hung up under it, and writing to it does not kill it.
func TestTTYDetachedStdio(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	r := run(t, m, "exec </dev/null >/dev/null 2>&1; sleep 1.5", 300*time.Millisecond, true)
	if !r.Running() {
		t.Fatalf("exited at once: %+v", r)
	}
	if _, err := m.WriteStdin(context.Background(), WriteRequest{ProcessID: r.ProcessID, Chars: "x"}); err != nil && !errors.Is(err, ErrWriteToStdin) {
		t.Fatalf("write: %v", err)
	}
	got := poll(t, m, r.ProcessID, "", 10*time.Second)
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("poll %+v", got)
	}
}

// A write into a PTY nobody reads gives up when the call is interrupted.
func TestBlockedTTYWriteAborts(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, "stty raw -echo; sleep 60", 500*time.Millisecond, true)
	if !r.Running() {
		t.Fatalf("%+v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := m.WriteStdin(ctx, WriteRequest{ProcessID: r.ProcessID, Chars: strings.Repeat("y", 200_000)})
	if !errors.Is(err, ErrAborted) || time.Since(start) > 2*time.Second {
		t.Fatalf("write returned %v after %v", err, time.Since(start))
	}
	// The process is still there, and usable.
	if res := poll(t, m, r.ProcessID, "", 5*time.Second); !res.Running() {
		t.Fatalf("after abort: %+v", res)
	}
}

// Huge numbers from the model neither panic nor wrap.
func TestHugeArguments(t *testing.T) {
	m := newManager(t, newRecorder())
	for _, n := range []string{"2305843009213693952", "3000000000000000000", "4611686018427387904", "9223372036854775807"} {
		req, err := ParseExecArgs("c", []byte(`{"cmd":"echo hi","max_output_tokens":`+n+`,"yield_time_ms":`+n+`}`))
		if err != nil {
			t.Fatal(err)
		}
		if req.YieldTime <= 0 || ClampExecYield(req.YieldTime) != MaxYieldTime {
			t.Fatalf("yield %v", req.YieldTime)
		}
		req.Login = noLogin()
		r, err := m.Exec(context.Background(), req)
		if err != nil || !strings.HasSuffix(r.Text(), "Output:\nhi\n") {
			t.Fatalf("%v %q", err, r.Text())
		}
	}
	w, _ := ParseWriteArgs("w", []byte(`{"session_id":1,"yield_time_ms":9223372036854775807}`))
	if clampWriteYield(w.YieldTime, true, DefaultMaxPollYield) != DefaultMaxPollYield {
		t.Fatalf("poll yield %v", w.YieldTime)
	}
}

// OnExit is for processes that outlived their exec_command call.
func TestOnExitOnlyForBackground(t *testing.T) {
	var mu sync.Mutex
	var exits []End
	rec := newRecorder()
	m := New(Config{Shell: "/bin/bash", Cwd: t.TempDir(), Events: rec, OnExit: func(e End) {
		mu.Lock()
		exits = append(exits, e)
		mu.Unlock()
	}})
	m.DeterministicIDs()
	t.Cleanup(m.Close)
	if r := run(t, m, "sleep 0.3", 3*time.Second, false); r.ExitCode == nil {
		t.Fatalf("%+v", r)
	}
	r := run(t, m, "sleep 0.6", 250*time.Millisecond, false)
	if !r.Running() {
		t.Fatalf("%+v", r)
	}
	rec.waitEnd(t)
	rec.waitEnd(t)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(exits) != 1 || exits[0].ProcessID != r.ProcessID || !exits[0].Uncollected {
		t.Fatalf("exits %+v", exits)
	}
}

func hasEnd(rec *recorder, callID string) bool {
	for _, e := range rec.all() {
		if end, ok := e.(End); ok && end.CallID == callID {
			return true
		}
	}
	return false
}

// A call that reports an exit returns after the end event was sent.
func TestExitReportedAfterEnd(t *testing.T) {
	rec := newRecorder()
	m := newManager(t, rec)
	for range 5 {
		r := run(t, m, "sleep 0.3; echo hi", 5*time.Second, false)
		if r.ExitCode == nil || !hasEnd(rec, r.CallID) {
			t.Fatalf("exec returned before its end: %+v", r)
		}
	}
	r := run(t, m, "sleep 0.5; echo bye", 250*time.Millisecond, false)
	got := poll(t, m, r.ProcessID, "", 5*time.Second)
	if got.ExitCode == nil || !hasEnd(rec, r.CallID) {
		t.Fatalf("poll returned before the end: %+v", got)
	}
}

// Output an interrupted call had taken goes to the next call.
func TestAbortKeepsOutput(t *testing.T) {
	m := newManager(t, newRecorder())
	r := run(t, m, "sleep 0.4; echo two; sleep 30", 250*time.Millisecond, false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.WriteStdin(ctx, WriteRequest{ProcessID: r.ProcessID, YieldTime: 5 * time.Second}); !errors.Is(err, ErrAborted) {
		t.Fatalf("poll: %v", err)
	}
	if got := poll(t, m, r.ProcessID, "", MinEmptyYieldTime); got.Output != "two\n" {
		t.Fatalf("next poll %q", got.Output)
	}
}

type slowOutput struct {
	*recorder
	ended atomic.Bool
	late  atomic.Int32
}

func (s *slowOutput) Output(e Output) {
	if s.ended.Load() {
		s.late.Add(1)
	}
	time.Sleep(10 * time.Millisecond)
}

func (s *slowOutput) End(e End) { s.ended.Store(true); s.recorder.End(e) }

// No output event follows the end event, however slow the listener.
func TestNoOutputAfterEnd(t *testing.T) {
	ev := &slowOutput{recorder: newRecorder()}
	m := New(Config{Shell: "/bin/bash", Cwd: t.TempDir(), Events: ev})
	t.Cleanup(m.Close)
	run(t, m, "seq 1 100000", 0, false)
	time.Sleep(300 * time.Millisecond)
	if n := ev.late.Load(); n != 0 {
		t.Fatalf("%d output events after the end", n)
	}
}

func BenchmarkHeadTailPush(b *testing.B) {
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	h := newHeadTail(OutputMaxBytes)
	b.SetBytes(int64(len(chunk)))
	b.ReportAllocs()
	for b.Loop() {
		h.push(chunk)
	}
}
