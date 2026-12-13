package workflow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// compileSchema prepares an agent() schema option for validation.
func compileSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("schema is not a JSON Schema: %v", err)
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		return nil, fmt.Errorf("schema is not a JSON Schema: %v", err)
	}
	return rs, nil
}

// structured returns the agent's answer as JSON that fits the schema:
// res.Output when the harness filled it, otherwise the JSON found in
// res.Text. The error is worded for the agent, as feedback for its next
// attempt.
func structured(rs *jsonschema.Resolved, res AgentResult) (json.RawMessage, error) {
	raw := bytes.TrimSpace(res.Output)
	if len(raw) == 0 {
		raw = extractJSON(res.Text)
		if raw == nil {
			return nil, errors.New("the answer must be a single JSON value matching the schema, and no JSON was found in it")
		}
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("the answer is not valid JSON: %v", err)
	}
	if err := rs.Validate(v); err != nil {
		return nil, fmt.Errorf("the answer does not match the schema: %v", err)
	}
	return json.RawMessage(raw), nil
}

// extractJSON finds a JSON value in an agent's text: the whole text, a
// fenced block, or the outermost object or array.
func extractJSON(text string) json.RawMessage {
	text = strings.TrimSpace(text)
	if json.Valid([]byte(text)) && text != "" {
		return json.RawMessage(text)
	}
	if i := strings.Index(text, "```"); i >= 0 {
		rest := text[i+3:]
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			rest = rest[nl+1:] // drop the language tag
		}
		if j := strings.Index(rest, "```"); j >= 0 {
			if block := strings.TrimSpace(rest[:j]); json.Valid([]byte(block)) && block != "" {
				return json.RawMessage(block)
			}
		}
	}
	for _, pair := range [][2]byte{{'{', '}'}, {'[', ']'}} {
		i, j := strings.IndexByte(text, pair[0]), strings.LastIndexByte(text, pair[1])
		if i >= 0 && j > i && json.Valid([]byte(text[i:j+1])) {
			return json.RawMessage(text[i : j+1])
		}
	}
	return nil
}
