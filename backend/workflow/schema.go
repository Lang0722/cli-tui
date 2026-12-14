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
	fits := func(raw []byte) error {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("the answer is not valid JSON: %v", err)
		}
		if err := rs.Validate(v); err != nil {
			return fmt.Errorf("the answer does not match the schema: %v", err)
		}
		return nil
	}
	if raw := bytes.TrimSpace(res.Output); len(raw) > 0 {
		return json.RawMessage(raw), fits(raw)
	}
	// Text may hold more than one JSON value (an example, a quoted
	// input, then the answer): the last one that fits is the answer.
	found := jsonValues(res.Text)
	if len(found) == 0 {
		return nil, errors.New("the answer must be a single JSON value matching the schema, and no JSON was found in it")
	}
	var first error
	for i := len(found) - 1; i >= 0; i-- {
		err := fits(found[i])
		if err == nil {
			return found[i], nil
		}
		if first == nil {
			first = err
		}
	}
	return nil, first
}

// jsonValues finds the JSON values in an agent's text, in order: the
// whole text when it is one value, otherwise every object or array that
// stands in it (in a fenced block or in prose), outermost only.
func jsonValues(text string) []json.RawMessage {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if json.Valid([]byte(text)) {
		return []json.RawMessage{json.RawMessage(text)}
	}
	var out []json.RawMessage
	for i := 0; i < len(text); i++ {
		if text[i] != '{' && text[i] != '[' {
			continue
		}
		// The decoder reads one value and says where it ended.
		dec := json.NewDecoder(strings.NewReader(text[i:]))
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			continue // not JSON from here: "{x}", "[sic]"
		}
		out = append(out, v)
		i += int(dec.InputOffset()) - 1
	}
	return out
}
