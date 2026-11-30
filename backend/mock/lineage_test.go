package mock

import (
	"context"
	"strings"
	"testing"
	"time"

	"agenttui/backend/unifiedexec"
	"agenttui/protocol"
)

func configuredEv(m protocol.EventMsg) bool {
	_, ok := m.(protocol.SessionConfigured)
	return ok
}

func lastConfigured(t *testing.T, evs []protocol.EventMsg) protocol.SessionConfigured {
	t.Helper()
	for i := len(evs) - 1; i >= 0; i-- {
		if sc, ok := evs[i].(protocol.SessionConfigured); ok {
			return sc
		}
	}
	t.Fatalf("no session_configured in %v", evs)
	return protocol.SessionConfigured{}
}

func TestMockForkCopiesTheSession(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	collect(b, configuredEv, 2*time.Second) // startup
	bg := context.Background()

	b.Submit(bg, protocol.ForkSession{})
	evs := collect(b, func(m protocol.EventMsg) bool { _, ok := m.(protocol.Error); return ok }, 2*time.Second)
	if e, ok := evs[len(evs)-1].(protocol.Error); !ok || e.Message != "A thread must contain at least one turn before it can be forked." {
		t.Fatalf("fork of an empty session: %v", evs)
	}

	b.Submit(bg, protocol.UserInput{Text: "hello"})
	collect(b, endOfTurn, 10*time.Second)
	parent := b.session().Meta.ID

	b.Submit(bg, protocol.ForkSession{Name: "experiment"})
	sc := lastConfigured(t, collect(b, configuredEv, 2*time.Second))
	if !sc.Resumed || sc.SessionID == parent || sc.ForkedFrom != parent || sc.ForkedFromTitle != "hello" || sc.Title != "experiment" {
		t.Fatalf("fork answered %+v", sc)
	}
	if len(sc.InitialMessages) == 0 {
		t.Fatal("the fork has no history")
	}
	// Both are saved: the parent is untouched, the fork is resumable.
	if f, err := b.store.load(parent); err != nil || f.Meta.Title != "hello" {
		t.Fatalf("parent: %v %+v", err, f)
	}
	b.Submit(bg, protocol.ResumeSession{ID: sc.SessionID})
	if again := lastConfigured(t, collect(b, configuredEv, 2*time.Second)); again.ForkedFrom != parent || again.Title != "experiment" {
		t.Fatalf("resumed fork %+v", again)
	}
}

func TestMockChangeDirectory(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	collect(b, configuredEv, 2*time.Second)
	dir := t.TempDir()
	b.Submit(context.Background(), protocol.UserInput{Text: "hello"})
	collect(b, endOfTurn, 10*time.Second)
	b.Submit(context.Background(), protocol.ChangeDirectory{Cwd: dir})
	sc := lastConfigured(t, collect(b, configuredEv, 2*time.Second))
	if sc.Cwd != dir || !sc.Resumed || len(sc.InitialMessages) == 0 {
		t.Fatalf("cd answered %+v", sc)
	}
	b.Submit(context.Background(), protocol.ChangeDirectory{Cwd: dir + "/missing"})
	evs := collect(b, func(m protocol.EventMsg) bool { _, ok := m.(protocol.Error); return ok }, 2*time.Second)
	if _, ok := evs[len(evs)-1].(protocol.Error); !ok {
		t.Fatalf("missing dir: %v", evs)
	}
}

// A fresh session's id is announced up front (and again after /new), so
// the UI can tell which listed task is the one on screen.
func TestMockAnnouncesTheFreshSessionID(t *testing.T) {
	b, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := lastConfigured(t, collect(b, configuredEv, 2*time.Second))
	if first.SessionID == "" {
		t.Fatal("startup session_configured has no session id")
	}
	b.Submit(context.Background(), protocol.UserInput{Text: "hello"})
	collect(b, endOfTurn, 10*time.Second)
	if got := b.session().Meta.ID; got != first.SessionID {
		t.Errorf("the turn went to session %q, announced %q", got, first.SessionID)
	}
	b.Submit(context.Background(), protocol.SlashCommand{Name: "new"})
	next := lastConfigured(t, collect(b, configuredEv, 2*time.Second))
	if next.SessionID == "" || next.SessionID == first.SessionID {
		t.Errorf("/new announced %q after %q", next.SessionID, first.SessionID)
	}
}

// /cd moves where the agent's and its subagents' later commands run,
// also once their terminal managers exist; a subagent spawned later
// starts there.
func TestMockChangeDirectoryMovesCommands(t *testing.T) {
	w, _ := newLoggedWatcher(t)
	w.b.mu.Lock()
	l := w.b.attached
	helper := &subagent{id: "t-helper", nick: "Helper", b: w.b, l: l}
	l.agents[helper.id] = helper
	w.b.mu.Unlock()
	m := runner{b: w.b, l: l}.manager()
	hm := runner{b: w.b, l: l, a: helper}.manager()
	dir := t.TempDir()
	w.submit(protocol.ChangeDirectory{Cwd: dir})
	w.until(func(e protocol.Event) bool {
		sc, ok := e.Msg.(protocol.SessionConfigured)
		return ok && sc.Cwd == dir
	}, 2*time.Second)
	late := &subagent{id: "t-late", nick: "Late", b: w.b, l: l}
	w.b.mu.Lock()
	l.agents[late.id] = late
	w.b.mu.Unlock()
	lm := runner{b: w.b, l: l, a: late}.manager()
	for name, m := range map[string]*unifiedexec.Manager{"main": m, "subagent": hm, "later subagent": lm} {
		r, err := m.Exec(context.Background(), unifiedexec.ExecRequest{CallID: "c-" + name, Cmd: "pwd"})
		if err != nil || strings.TrimSpace(r.Output) != dir {
			t.Errorf("%s: pwd after /cd: %v %q", name, err, r.Output)
		}
	}
}
