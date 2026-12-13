package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
)

// Wire format (one JSON object per line):
//
//	event: {"id":"1","msg":{"type":"agent_message_delta","delta":"Hel"}}
//	op:    {"type":"user_input","text":"fix the tests"}
//
// Field names match the json tags on the structs in protocol.go.

var eventTypes = map[string]reflect.Type{}
var opTypes = map[string]reflect.Type{}

var rawType = reflect.TypeOf(json.RawMessage(nil))

func init() {
	for _, m := range []EventMsg{
		SessionConfigured{}, TaskStarted{}, TaskComplete{}, TurnAborted{},
		AgentMessageDelta{}, AgentMessage{}, AgentReasoningDelta{}, AgentReasoning{},
		AgentReasoningSectionBreak{}, ExecCommandBegin{}, ExecCommandOutputDelta{},
		ExecCommandEnd{}, ExecApprovalRequest{}, ApplyPatchApprovalRequest{},
		PatchApplyBegin{}, PatchApplyEnd{}, ToolCallBegin{}, ToolCallEnd{},
		PlanUpdate{}, TokenCount{}, BackgroundEvent{}, Warning{}, Error{},
		StreamError{}, ShutdownComplete{}, SessionList{}, SessionTitle{}, UserMessage{}, SelectionRequest{},
		ThreadStarted{}, ThreadClosed{}, CollabToolCall{}, SubAgentActivity{}, SessionUpdated{}, SlashCommands{}, SkillsList{}, HooksList{}, HookStarted{}, HookCompleted{}, TaskList{}, TaskUpdated{},
		McpServerList{}, McpStartupUpdate{}, ElicitationRequest{}, TerminalInteraction{},
		WorkflowUpdated{}, WorkflowList{},
	} {
		eventTypes[m.eventType()] = reflect.TypeOf(m)
	}
	for _, o := range []Op{UserInput{}, Interrupt{}, ExecApproval{}, PatchApproval{}, SlashCommand{}, Shutdown{}, ListSessions{}, ResumeSession{}, ShellCommand{}, SelectionResponse{}, Rewind{}, ListSkills{}, SetSkillEnabled{}, ChangeDirectory{}, ForkSession{}, ListHooks{}, SetHookEnabled{}, TrustHooks{}, ListTasks{}, ListMcpServers{}, ResolveElicitation{}, CleanBackgroundTerminals{}, TerminateBackgroundTerminal{}, ListWorkflows{}, WorkflowControl{}} {
		opTypes[o.opType()] = reflect.TypeOf(o)
	}
}

func withType(tag string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	obj := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	t, _ := json.Marshal(tag)
	obj["type"] = t
	return json.Marshal(obj)
}

func decodeTagged(data []byte, table map[string]reflect.Type) (any, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, err
	}
	t, ok := table[head.Type]
	if !ok {
		return nil, &UnknownTypeError{head.Type}
	}
	// Well-typed input (the common case) decodes directly.
	ptr := reflect.New(t)
	if json.Unmarshal(data, ptr.Interface()) == nil {
		return ptr.Elem().Interface(), nil
	}
	// Otherwise be lenient about what other languages send (see
	// normalize), then decode strictly into the Go type.
	fixed, err := normalizeRaw(data, t, "")
	if err != nil {
		return nil, err
	}
	ptr = reflect.New(t)
	if err := json.Unmarshal(fixed, ptr.Interface()); err != nil {
		return nil, fmt.Errorf("decode %s: %w", head.Type, err)
	}
	return ptr.Elem().Interface(), nil
}

// UnknownTypeError is returned for an event/op "type" this version doesn't
// know. Lists of events (initial_messages) skip such entries.
type UnknownTypeError struct{ Type string }

func (e *UnknownTypeError) Error() string { return fmt.Sprintf("unknown type %q", e.Type) }

var timeType = reflect.TypeOf(time.Time{})

// normalizeRaw applies normalize to data while walking structs, slices and
// maps as raw JSON, so json.RawMessage fields keep their bytes as they came
// (an elicitation schema's property order is its form's field order).
func normalizeRaw(data json.RawMessage, t reflect.Type, field string) (json.RawMessage, error) {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == rawType {
		return data, nil
	}
	switch {
	case t.Kind() == reflect.Struct && t != timeType:
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) != nil || m == nil {
			break
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			if val, ok := m[name]; ok {
				fixed, err := normalizeRaw(val, f.Type, name)
				if err != nil {
					return nil, err
				}
				m[name] = fixed
			}
		}
		return json.Marshal(m)
	case t.Kind() == reflect.Slice && t != reflect.TypeOf(EventList(nil)):
		var arr []json.RawMessage
		if json.Unmarshal(data, &arr) != nil || arr == nil {
			break
		}
		for i := range arr {
			fixed, err := normalizeRaw(arr[i], t.Elem(), field)
			if err != nil {
				return nil, err
			}
			arr[i] = fixed
		}
		return json.Marshal(arr)
	case t.Kind() == reflect.Map:
		var m map[string]json.RawMessage
		if json.Unmarshal(data, &m) != nil || m == nil {
			break
		}
		for k := range m {
			fixed, err := normalizeRaw(m[k], t.Elem(), field)
			if err != nil {
				return nil, err
			}
			m[k] = fixed
		}
		return json.Marshal(m)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	return json.Marshal(normalize(generic, t, field))
}

// normalize coerces loosely typed JSON into the shapes the Go structs
// expect: whole-number floats ("12.0", 1e3) and numeric strings for
// integers, numbers for strings (numeric ids), Unix seconds/milliseconds or
// "YYYY-MM-DD HH:MM:SS" for timestamps, and a plain string for an argv
// field ("command": "ls -la" runs via bash -lc).
func normalize(v any, t reflect.Type, field string) any {
	if v == nil {
		return nil
	}
	if t == timeType {
		switch x := v.(type) {
		case json.Number:
			if f, err := x.Float64(); err == nil {
				if f > 1e12 { // milliseconds
					return time.UnixMilli(int64(f)).UTC().Format(time.RFC3339Nano)
				}
				return time.Unix(int64(f), int64((f-float64(int64(f)))*1e9)).UTC().Format(time.RFC3339Nano)
			}
		case string:
			if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return x
			}
			for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05", "2006-01-02 15:04:05.999999999", "2006-01-02"} {
				if tt, err := time.ParseInLocation(layout, x, time.Local); err == nil {
					return tt.Format(time.RFC3339Nano)
				}
			}
		}
		return v
	}
	switch t.Kind() {
	case reflect.Ptr: // optional fields (*int): the same leniency
		return normalize(v, t.Elem(), field)
	case reflect.Struct:
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := strings.Split(f.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			if val, ok := m[name]; ok {
				m[name] = normalize(val, f.Type, name)
			}
		}
		return m
	case reflect.Slice:
		if t == rawType {
			return v // any JSON value, kept as it came
		}
		if t == reflect.TypeOf(EventList(nil)) {
			return v // decoded element by element by EventList.UnmarshalJSON
		}
		if s, ok := v.(string); ok && t.Elem().Kind() == reflect.String {
			if field == "command" {
				return []any{"bash", "-lc", s}
			}
			return []any{s}
		}
		if arr, ok := v.([]any); ok {
			for i := range arr {
				arr[i] = normalize(arr[i], t.Elem(), field)
			}
		}
		return v
	case reflect.Map:
		if m, ok := v.(map[string]any); ok {
			for k, val := range m {
				m[k] = normalize(val, t.Elem(), field)
			}
		}
		return v
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		var num json.Number
		switch x := v.(type) {
		case json.Number:
			num = x
		case string:
			num = json.Number(strings.TrimSpace(x))
		default:
			return v
		}
		f, err := num.Float64()
		if i, ierr := num.Int64(); ierr == nil {
			f, err = float64(i), nil
			if fitsInt(t, i) {
				return i
			}
		}
		if err != nil || math.IsNaN(f) {
			return v
		}
		// e.g. Python's (time.time()-t0)*1000. Out of range clamps rather
		// than wrapping (1e30 is not a negative exit code) or failing the
		// whole event.
		lo, hi := intRange(t)
		c := math.Max(lo, math.Min(hi, math.Round(f)))
		if lo == 0 {
			return uint64(c)
		}
		return int64(c) // exact, unlike a float64 re-encoded as JSON
	case reflect.String:
		if n, ok := v.(json.Number); ok {
			return n.String()
		}
		return v
	}
	return v
}

// intRange is the range of an integer kind, as float64 bounds that
// encoding/json accepts for it.
func intRange(t reflect.Type) (lo, hi float64) {
	bits := t.Bits()
	switch t.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if bits == 64 {
			return 0, math.Nextafter(math.MaxUint64, 0) // 2^64 itself overflows
		}
		return 0, float64(uint64(1)<<bits - 1)
	}
	if bits == 64 {
		return math.MinInt64, math.Nextafter(math.MaxInt64, 0)
	}
	return -float64(int64(1) << (bits - 1)), float64(int64(1)<<(bits-1) - 1)
}

func fitsInt(t reflect.Type, i int64) bool {
	lo, hi := intRange(t)
	return float64(i) >= lo && float64(i) <= hi
}

// MarshalEvent encodes an Event as a single JSON line (without newline).
func MarshalEvent(e Event) ([]byte, error) {
	msg, err := withType(e.Msg.eventType(), e.Msg)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		ID      string          `json:"id,omitempty"`
		Session string          `json:"session_id,omitempty"`
		Thread  string          `json:"thread_id,omitempty"`
		Msg     json.RawMessage `json:"msg"`
	}{e.ID, e.Session, e.Thread, msg})
}

// UnmarshalEvent decodes a JSON line into an Event.
func UnmarshalEvent(data []byte) (Event, error) {
	var env struct {
		ID      json.RawMessage `json:"id"`
		Session json.RawMessage `json:"session_id"`
		Thread  json.RawMessage `json:"thread_id"`
		Msg     json.RawMessage `json:"msg"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return Event{}, err
	}
	if len(env.Msg) == 0 {
		return Event{}, fmt.Errorf("event has no \"msg\"")
	}
	v, err := decodeTagged(env.Msg, eventTypes)
	if err != nil {
		return Event{}, err
	}
	return Event{ID: rawID(env.ID), Session: rawID(env.Session), Thread: rawID(env.Thread), Msg: v.(EventMsg)}, nil
}

// MarshalOp encodes an Op as a single JSON line (without newline).
func MarshalOp(op Op) ([]byte, error) { return withType(op.opType(), op) }

// UnmarshalOp decodes a JSON line into an Op.
func UnmarshalOp(data []byte) (Op, error) {
	v, err := decodeTagged(data, opTypes)
	if err != nil {
		return nil, err
	}
	return v.(Op), nil
}

// EventList is a JSON-encodable list of event payloads, each tagged with
// its "type" like the msg field of an event line.
type EventList []EventMsg

func (l EventList) MarshalJSON() ([]byte, error) {
	out := make([]json.RawMessage, 0, len(l))
	for _, m := range l {
		b, err := withType(m.eventType(), m)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return json.Marshal(out)
}

func (l *EventList) UnmarshalJSON(data []byte) error {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return err
	}
	*l = (*l)[:0]
	bad := 0
	var first error
	for _, r := range raws {
		v, err := decodeTagged(r, eventTypes)
		var unknown *UnknownTypeError
		if errors.As(err, &unknown) {
			continue // a newer event type: skip it, keep the rest of the history
		}
		if err != nil {
			// One malformed entry must not lose the whole session.
			if bad++; first == nil {
				first = err
			}
			continue
		}
		*l = append(*l, v.(EventMsg))
	}
	if bad > 0 {
		*l = append(*l, Warning{Message: fmt.Sprintf("skipped %d unreadable history %s (%v)", bad, plural(bad, "entry", "entries"), first)})
	}
	return nil
}

// rawID accepts a string or numeric "id" (many backends use counters).
func rawID(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return strings.TrimSpace(string(raw))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
