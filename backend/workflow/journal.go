package workflow

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// A run's folder holds:
//
//	script.js      the script as it last ran
//	run.json       the RunState, rewritten when the status changes
//	journal.jsonl  one line per agent() call and per result, append only
//
// The journal is what makes pause and resume work. Resuming runs the
// script again from the top; a call whose identity matches a finished
// journal entry gets the saved result at once, and no agent runs for it.
//
// A call's identity is a hash of its prompt, schema and pass-through
// options, plus how many earlier calls of this execution had the same
// hash. Start order would not do: parallel agents finish in a different
// order each time, which changes the order of the calls that follow them.
//
// What may be reused. Saved results resolve at once, so a resumed script
// runs in one stretch through everything the journal can answer, until it
// has to wait for an agent that must really run. The calls made in that
// first stretch reuse their results. Every call after it runs: it comes
// after a new result reached the script and may depend on it, by its
// prompt or by what that agent did to the files. A saved result that the
// first stretch did not reach is therefore stale from then on, in this
// execution and in later ones, and a "drop" line removes it.

const (
	scriptFile  = "script.js"
	stateFile   = "run.json"
	journalFile = "journal.jsonl"
)

// journalEntry is one line of the journal.
type journalEntry struct {
	// T is "call" (an agent was started for the call), "use" (the call
	// was answered from the journal), "done", "fail", or "drop" (the
	// results of Keys are no longer valid).
	T      string          `json:"t"`
	Key    string          `json:"key,omitempty"`
	Keys   []string        `json:"keys,omitempty"`
	Seq    int             `json:"seq,omitempty"`
	Exec   int             `json:"exec,omitempty"`
	Label  string          `json:"label,omitempty"`
	Phase  string          `json:"phase,omitempty"`
	Prompt string          `json:"prompt,omitempty"` // its start, for the row
	Text   string          `json:"text,omitempty"`
	Output json.RawMessage `json:"output,omitempty"`
	Tokens int64           `json:"tokens,omitempty"`
	Thread string          `json:"thread,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// prior is the finished result earlier executions left for one call
// identity.
type prior struct {
	entry journalEntry // the "done" line
}

// journal appends entries to a run's journal file.
type journal struct {
	mu sync.Mutex
	f  *os.File
	// Results are held back until the execution's first stretch is over
	// and its "drop" line is written (release): a crash in between must
	// not leave a new result next to the stale ones it invalidates.
	holding bool
	held    []journalEntry
	err     error // the first write error
	onError func(error)
}

func openJournal(dir string) (*journal, error) {
	path := filepath.Join(dir, journalFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// A line cut short by a crash must not swallow the next one.
	if info, err := f.Stat(); err == nil && info.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, info.Size()-1); err == nil && last[0] != '\n' {
			f.Write([]byte{'\n'})
		}
	}
	return &journal{f: f, holding: true}, nil
}

// append writes an entry. A result ("done", "fail") is held until
// release.
func (j *journal) append(e journalEntry) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.holding && (e.T == "done" || e.T == "fail") {
		j.held = append(j.held, e)
		return
	}
	j.writeLocked(e)
}

func (j *journal) writeLocked(e journalEntry) {
	if j.f == nil {
		return
	}
	line, err := json.Marshal(e)
	if err == nil {
		_, err = j.f.Write(append(line, '\n'))
	}
	if err != nil && j.err == nil {
		j.err = err
		if j.onError != nil {
			go j.onError(err)
		}
	}
}

// release ends the first stretch: drop names the saved results it did not
// reach, then the held results are written.
func (j *journal) release(drop []string, exec int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.holding {
		return
	}
	j.holding = false
	if len(drop) > 0 {
		j.writeLocked(journalEntry{T: "drop", Keys: drop, Exec: exec})
	}
	for _, e := range j.held {
		j.writeLocked(e)
	}
	j.held = nil
}

// close ends the journal. Results still held are not written: the first
// stretch did not finish, so what they would invalidate is not known.
func (j *journal) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f != nil {
		j.f.Close()
		j.f = nil
	}
	j.held = nil
}

// journalData is what a journal says.
type journalData struct {
	results map[string]*prior // reusable results, by call identity
	exec    int               // the last execution that wrote to it
	rows    []*AgentState     // that execution's agents, by Seq
}

// readJournal reads dir's journal. A line cut short by a crash is
// skipped.
func readJournal(dir string) (journalData, error) {
	out := map[string]*prior{}
	data, err := os.ReadFile(filepath.Join(dir, journalFile))
	if os.IsNotExist(err) {
		return journalData{results: out}, nil
	}
	if err != nil {
		return journalData{}, err
	}
	var (
		exec int                     // the last execution seen
		rows = map[int]*AgentState{} // its agents, by Seq
	)
	row := func(e journalEntry) *AgentState {
		if e.Exec == 0 || e.Seq == 0 {
			return &AgentState{} // a line of an older format: not shown
		}
		if e.Exec > exec {
			exec, rows = e.Exec, map[int]*AgentState{}
		}
		if e.Exec < exec {
			return &AgentState{}
		}
		a := rows[e.Seq]
		if a == nil {
			a = &AgentState{Seq: e.Seq}
			rows[e.Seq] = a
		}
		if e.Label != "" {
			a.Label, a.Phase, a.Prompt = e.Label, e.Phase, e.Prompt
		}
		return a
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for sc.Scan() {
		var e journalEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch e.T {
		case "call":
			// An agent was started for it: an older result is replaced.
			delete(out, e.Key)
			row(e).Status = AgentInterrupted // until its result follows
		case "use":
			a := row(e)
			a.Status, a.Replayed, a.Tokens, a.ThreadID = AgentDone, true, e.Tokens, e.Thread
		case "done":
			if e.Key != "" {
				out[e.Key] = &prior{entry: e}
			}
			a := row(e)
			a.Status, a.Tokens, a.ThreadID = AgentDone, e.Tokens, e.Thread
		case "fail":
			delete(out, e.Key)
			a := row(e)
			a.Status, a.Error, a.Tokens, a.ThreadID = AgentFailed, e.Error, e.Tokens, e.Thread
		case "drop":
			for _, k := range e.Keys {
				delete(out, k)
			}
		}
	}
	list := make([]*AgentState, 0, len(rows))
	for _, a := range rows {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Seq < list[j].Seq })
	return journalData{results: out, exec: exec, rows: list}, nil
}

// rotateJournal puts the journal aside (journal.1.jsonl, …) so that the
// next execution starts with none: a restart from scratch.
func rotateJournal(dir string) error {
	src := filepath.Join(dir, journalFile)
	if _, err := os.Stat(src); err != nil {
		return nil
	}
	for n := 1; ; n++ {
		dst := filepath.Join(dir, fmt.Sprintf("journal.%d.jsonl", n))
		if _, err := os.Stat(dst); os.IsNotExist(err) {
			return os.Rename(src, dst)
		}
	}
}

// callHash is the content part of a call's identity. Label, phase and the
// timeouts are left out: changing how a call is shown or watched does not
// change what it asks.
func callHash(prompt string, schema json.RawMessage, options map[string]any) string {
	h := sha256.New()
	enc := json.NewEncoder(h) // maps are written with sorted keys
	enc.Encode(prompt)
	var s any
	if len(schema) > 0 {
		json.Unmarshal(schema, &s) // re-marshalled below in a stable key order
	}
	enc.Encode(s)
	keys := make([]string, 0, len(options))
	for k := range options {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		enc.Encode(k)
		enc.Encode(options[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// writeFileAtomic replaces path with data without leaving a half-written
// file behind.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func saveState(dir string, st RunState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, stateFile), append(data, '\n'))
}

func loadState(dir string) (RunState, error) {
	var st RunState
	data, err := os.ReadFile(filepath.Join(dir, stateFile))
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(data, &st)
	return st, err
}
