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

const (
	scriptFile  = "script.js"
	stateFile   = "run.json"
	journalFile = "journal.jsonl"
)

// journalEntry is one line of the journal.
type journalEntry struct {
	// T is "call" (the script called agent()), "done" or "fail".
	T      string          `json:"t"`
	Key    string          `json:"key"`
	Seq    int             `json:"seq,omitempty"`
	Exec   int             `json:"exec,omitempty"`
	Label  string          `json:"label,omitempty"`
	Phase  string          `json:"phase,omitempty"`
	Text   string          `json:"text,omitempty"`
	Output json.RawMessage `json:"output,omitempty"`
	Tokens int64           `json:"tokens,omitempty"`
	Thread string          `json:"thread,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// prior is what earlier executions recorded for one call identity.
type prior struct {
	done   bool // finished: Text / Output hold the result
	failed bool // the last attempt failed
	entry  journalEntry
}

// journal appends entries to a run's journal file.
type journal struct {
	mu sync.Mutex
	f  *os.File
}

func openJournal(dir string) (*journal, error) {
	f, err := os.OpenFile(filepath.Join(dir, journalFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &journal{f: f}, nil
}

func (j *journal) append(e journalEntry) error {
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	_, err = j.f.Write(append(line, '\n'))
	return err
}

func (j *journal) close() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f != nil {
		j.f.Close()
		j.f = nil
	}
}

// readJournal returns, for every call identity in dir's journal, what the
// last execution that reached it recorded. A torn last line (the process
// died while writing) is skipped.
func readJournal(dir string) (map[string]*prior, error) {
	out := map[string]*prior{}
	data, err := os.ReadFile(filepath.Join(dir, journalFile))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 256*1024*1024)
	for sc.Scan() {
		var e journalEntry
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Key == "" {
			continue
		}
		p := out[e.Key]
		if p == nil {
			p = &prior{}
			out[e.Key] = p
		}
		switch e.T {
		case "call":
			// A new call of a finished identity keeps the result: the
			// call may be a replay that never ran.
			if !p.done {
				p.failed = false
			}
		case "done":
			p.done, p.failed, p.entry = true, false, e
		case "fail":
			if !p.done {
				p.failed, p.entry = true, e
			}
		}
	}
	return out, nil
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
