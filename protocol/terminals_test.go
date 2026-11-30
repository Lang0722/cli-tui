package protocol

import (
	"reflect"
	"testing"
)

func TestTerminalsWire(t *testing.T) {
	for _, line := range []string{
		`{"id":"1","msg":{"type":"exec_command_begin","call_id":"c1","command":["bash","-lc","npm run dev"],"source":"unified_exec_startup","process_id":"4821"}}`,
		`{"id":"1","msg":{"type":"exec_command_end","call_id":"c1","exit_code":137,"source":"unified_exec_startup","process_id":"4821"}}`,
		`{"id":"1","msg":{"type":"terminal_interaction","call_id":"c1","process_id":"4821","stdin":""}}`,
		`{"id":"1","msg":{"type":"session_configured","model":"m","cwd":"/","background_terminals":[{"process_id":"4821","call_id":"c1","command":["bash","-lc","npm run dev"],"os_pid":77,"recent_output":"ready\n"}]}}`,
	} {
		e, err := UnmarshalEvent([]byte(line))
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		switch v := e.Msg.(type) {
		case ExecCommandBegin:
			if v.Source != SourceUnifiedExecStartup || v.ProcessID != "4821" {
				t.Errorf("%#v", v)
			}
		case ExecCommandEnd:
			if v.Source != SourceUnifiedExecStartup || v.ProcessID != "4821" || v.ExitCode != 137 {
				t.Errorf("%#v", v)
			}
		case TerminalInteraction:
			if v.CallID != "c1" || v.ProcessID != "4821" || v.Stdin != "" {
				t.Errorf("%#v", v)
			}
		case SessionConfigured:
			want := []BackgroundTerminal{{ProcessID: "4821", CallID: "c1", Command: []string{"bash", "-lc", "npm run dev"}, OSPid: 77, RecentOutput: "ready\n"}}
			if !reflect.DeepEqual(v.BackgroundTerminals, want) {
				t.Errorf("%#v", v.BackgroundTerminals)
			}
		default:
			t.Fatalf("%s decoded as %T", line, e.Msg)
		}
		b, err := MarshalEvent(e)
		if err != nil {
			t.Fatal(err)
		}
		if e2, err := UnmarshalEvent(b); err != nil || !reflect.DeepEqual(e2.Msg, e.Msg) {
			t.Errorf("round trip %s: %v", b, err)
		}
	}
	for _, o := range []Op{CleanBackgroundTerminals{SessionID: "s"}, TerminateBackgroundTerminal{ProcessID: "4821", SessionID: "s"}} {
		b, err := MarshalOp(o)
		if err != nil {
			t.Fatal(err)
		}
		got, err := UnmarshalOp(b)
		if err != nil || got != o {
			t.Errorf("%s -> %#v %v", b, got, err)
		}
	}
	if b, _ := MarshalOp(CleanBackgroundTerminals{}); string(b) != `{"type":"clean_background_terminals"}` {
		t.Errorf("%s", b)
	}
}
