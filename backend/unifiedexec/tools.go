package unifiedexec

import (
	"encoding/json"
	"fmt"
	"time"
)

// The two tools the model gets, as Codex defines them
// (core/src/tools/handlers/shell_spec.rs, without its sandbox
// parameters).
const (
	ToolExecCommand = "exec_command"
	ToolWriteStdin  = "write_stdin"

	ExecCommandDescription = "Runs a command in a PTY, returning output or a session ID for ongoing interaction."
	WriteStdinDescription  = "Writes characters to an existing unified exec session and returns recent output."
)

// ExecCommandSchema is exec_command's input schema.
var ExecCommandSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "cmd": {"type": "string", "description": "Shell command to execute."},
    "workdir": {"type": "string", "description": "Working directory for the command. Defaults to the turn cwd."},
    "tty": {"type": "boolean", "description": "True allocates a PTY for the command; false or omitted uses plain pipes."},
    "yield_time_ms": {"type": "number", "description": "Wait before yielding output. Defaults to 10000 ms; effective range is 250-30000 ms."},
    "max_output_tokens": {"type": "number", "description": "Output token budget. Defaults to 10000 tokens; larger requests may be capped by policy."},
    "shell": {"type": "string", "description": "Shell binary to launch. Defaults to the user's default shell."},
    "login": {"type": "boolean", "description": "Request login-shell startup. Omit to inherit."}
  },
  "required": ["cmd"],
  "additionalProperties": false
}`)

// WriteStdinSchema is write_stdin's input schema.
var WriteStdinSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "session_id": {"type": "number", "description": "Identifier of the running unified exec session."},
    "chars": {"type": "string", "description": "Bytes to write to stdin. Defaults to empty, which polls without writing."},
    "yield_time_ms": {"type": "number", "description": "Wait before yielding output. Non-empty writes default to 250 ms and cap at 30000 ms; empty polls wait 5000-300000 ms by default."},
    "max_output_tokens": {"type": "number", "description": "Output token budget. Defaults to 10000 tokens; larger requests may be capped by policy."}
  },
  "required": ["session_id"],
  "additionalProperties": false
}`)

// ParseExecArgs decodes exec_command's arguments.
func ParseExecArgs(callID string, args json.RawMessage) (ExecRequest, error) {
	var a struct {
		Cmd             *string `json:"cmd"`
		Workdir         string  `json:"workdir"`
		TTY             bool    `json:"tty"`
		YieldTimeMs     *int64  `json:"yield_time_ms"`
		MaxOutputTokens *int    `json:"max_output_tokens"`
		Shell           string  `json:"shell"`
		Login           *bool   `json:"login"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return ExecRequest{}, fmt.Errorf("failed to parse function arguments: %w", err)
	}
	if a.Cmd == nil {
		return ExecRequest{}, fmt.Errorf("failed to parse function arguments: missing field `cmd`")
	}
	r := ExecRequest{CallID: callID, Cmd: *a.Cmd, Workdir: a.Workdir, TTY: a.TTY, Shell: a.Shell, Login: a.Login}
	if a.YieldTimeMs != nil {
		r.YieldTime = yieldArg(*a.YieldTimeMs)
	}
	if a.MaxOutputTokens != nil {
		r.MaxOutputTokens = max(*a.MaxOutputTokens, 1)
	}
	return r, nil
}

// ParseWriteArgs decodes write_stdin's arguments.
func ParseWriteArgs(callID string, args json.RawMessage) (WriteRequest, error) {
	var a struct {
		SessionID       *int   `json:"session_id"`
		Chars           string `json:"chars"`
		YieldTimeMs     *int64 `json:"yield_time_ms"`
		MaxOutputTokens *int   `json:"max_output_tokens"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return WriteRequest{}, fmt.Errorf("failed to parse function arguments: %w", err)
	}
	if a.SessionID == nil {
		return WriteRequest{}, fmt.Errorf("failed to parse function arguments: missing field `session_id`")
	}
	r := WriteRequest{CallID: callID, ProcessID: *a.SessionID, Chars: a.Chars}
	if a.YieldTimeMs != nil {
		r.YieldTime = yieldArg(*a.YieldTimeMs)
	}
	if a.MaxOutputTokens != nil {
		r.MaxOutputTokens = max(*a.MaxOutputTokens, 1)
	}
	return r, nil
}

// yieldArg is yield_time_ms as a duration: 0 (or less) asks for the
// minimum, and a huge value cannot overflow.
func yieldArg(ms int64) time.Duration {
	return max(time.Duration(min(ms, maxYieldMs))*time.Millisecond, time.Nanosecond)
}
