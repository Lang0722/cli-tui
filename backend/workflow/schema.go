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
	// The library takes any string as a type and then matches nothing:
	// "int" or "bool" would cost every call all of its attempts.
	var doc any
	if json.Unmarshal(raw, &doc) == nil {
		if err := checkTypes(doc, "schema"); err != nil {
			return nil, err
		}
	}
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

var schemaTypes = map[string]bool{"object": true, "array": true, "string": true, "number": true, "integer": true, "boolean": true, "null": true}

// checkTypes rejects type names JSON Schema does not have, anywhere in a
// schema. Keywords whose values are data, not schemas, are not entered.
func checkTypes(v any, path string) error {
	switch v := v.(type) {
	case []any:
		for i, el := range v {
			if err := checkTypes(el, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case map[string]any:
		bad := func(name any) error {
			return fmt.Errorf("%s: type %q is not a JSON Schema type (object, array, string, number, integer, boolean, null)", path, fmt.Sprint(name))
		}
		switch t := v["type"].(type) {
		case string:
			if !schemaTypes[t] {
				return bad(t)
			}
		case []any:
			for _, name := range t {
				if s, ok := name.(string); !ok || !schemaTypes[s] {
					return bad(name)
				}
			}
		}
		for k, sub := range v {
			switch k {
			case "enum", "const", "default", "examples", "required", "type":
				continue
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				// A map of names to schemas: a name may be "type".
				if m, ok := sub.(map[string]any); ok {
					for name, s := range m {
						if err := checkTypes(s, path+"."+k+"."+name); err != nil {
							return err
						}
					}
				}
				continue
			}
			if err := checkTypes(sub, path+"."+k); err != nil {
				return err
			}
		}
	}
	return nil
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
