package workflow

import (
	"context"
	"strings"
	"testing"
)

// What the model is told when its script is wrong: each message has to
// say enough to correct the script.
func TestScriptMistakes(t *testing.T) {
	meta := "export const meta = { name: 'x', description: 'd' }\n"
	for _, c := range []struct {
		src    string
		start  string // Start fails with this
		failed string // or the run fails with this
		logged string // or it completes and logs this
	}{
		{src: "import fs from 'fs'\n" + meta + "return 1", start: "must begin with `export const meta"},
		{src: meta + "import fs from 'fs'\nreturn 1", start: "Line 2:1 Unexpected reserved word (a workflow script cannot import modules"},
		{src: meta + "export default async function main() { return 1 }", start: "cannot import modules or export anything but meta"},
		{src: "const meta = { name: 'x', description: 'd' }\nreturn 1", start: "must begin with `export const meta"},
		{src: "const N = 'x'\nexport const meta = { name: N, description: 'd' }\nreturn 1", start: "must begin with `export const meta"},
		{src: "export const meta = { name: NAME, description: 'd' }\nreturn 1", start: "meta must be a plain literal"},
		{src: "export const meta = { name: 'has space', description: 'd' }\nreturn 1", start: `meta.name "has space" must be letters`},
		{src: "export const meta = { name: 'x' }\nreturn 1", start: "meta.description is required"},
		{src: "export const meta = { name: 'x', description: 'd', phases: [1] }\nreturn 1", start: "phases a list of { title, detail? }"},
		{src: meta + "const a = 1\nconst a = 2\nreturn a", start: "Identifier 'a' has already been declared at workflow.js:3:7"},
		{src: meta + "const fs = require('fs')\nreturn 1", failed: "ReferenceError: require is not defined (workflow.js:2:"},
		{src: meta + "await sleep(1000)\nreturn 1", failed: "ReferenceError: sleep is not defined (workflow.js:2:"},
		{src: meta + "\n\nconst x = undefined\nreturn x.files.length", failed: "(workflow.js:5:"},
		{src: meta + "throw 'plain string'", failed: "plain string"},
		{src: meta + "throw { code: 7 }", failed: `the script threw {"code":7}`},
		{src: meta + "agent(42)", failed: "prompt must be a non-empty string (workflow.js:2:"},
		{src: meta + "await agent('a', 'label')", failed: "options must be an object"},
		{src: meta + "await agent('a', { schema: 'not a schema' })", failed: "option schema must be a JSON Schema object"},
		{src: meta + "await agent('a', { schema: { type: 'strin' } })", failed: `schema: type "strin" is not a JSON Schema type`},
		{src: meta + "await agent('a', { schema: { type: 'object', properties: { n: { type: 'int' } } } })", failed: `schema.properties.n: type "int" is not a JSON Schema type`},
		{src: meta + "await agent('a', { schema: { type: 'array', items: { type: ['string', 'nil'] } } })", failed: `schema.items: type "nil"`},
		{src: meta + "await agent('a', { timeoutMs: 'soon' })", failed: "option timeoutMs must be a number of milliseconds"},
		{src: meta + "phase(1)", failed: "phase(title): title must be a non-empty string"},
		{src: meta + "await pipeline('abc', (x) => x)", failed: "items must be an array"},
		{src: meta + "return await new Promise(() => {})", failed: "waiting on a promise that nothing will resolve"},
		{src: meta + "const f = async () => { throw new Error('inner') }\nf()\nreturn 1", logged: "Unhandled rejection in the script: Error: inner (workflow.js:2:"},
		{src: meta + "const c = {}; c.c = c\nreturn c", failed: "return value cannot be written as JSON"},
		{src: meta + "const o = Object.create(null)\no.self = o\nreturn o", failed: "return value cannot be written as JSON"},
		{src: meta + "throw Object.create(null)", failed: "the script threw"},
		{src: meta + "return () => 1", logged: ""},
	} {
		h := newHarness(t, nil)
		st, err := h.e.Start(StartRequest{Script: c.src})
		if c.start != "" {
			if err == nil || !strings.Contains(err.Error(), c.start) {
				t.Errorf("%q\n  Start: %v\n  want:  %s", c.src, err, c.start)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q\n  Start: %v", c.src, err)
			continue
		}
		st = h.wait(st.ID)
		switch {
		case c.failed != "" && (st.Status != StatusFailed || !strings.Contains(st.Error, c.failed)):
			t.Errorf("%q\n  %s: %s\n  want failed: %s", c.src, st.Status, st.Error, c.failed)
		case c.logged != "" && (st.Status != StatusCompleted || !strings.Contains(strings.Join(st.Logs, "\n"), c.logged)):
			t.Errorf("%q\n  %s, logs %q\n  want logged: %s", c.src, st.Status, st.Logs, c.logged)
		}
	}
}

// Schemas that are fine must stay fine: a property may be called "type",
// and data under enum or const is not a schema.
func TestSchemaTypeCheck(t *testing.T) {
	for _, s := range []string{
		`{"type":"object","properties":{"type":{"type":"string"},"kind":{"enum":[{"type":"weird"}]}}}`,
		`{"type":["string","null"]}`,
		`{"const":{"type":"anything"}}`,
		`{"$defs":{"type":{"type":"integer"}},"$ref":"#/$defs/type"}`,
		`{"anyOf":[{"type":"number"},{"type":"boolean"}]}`,
		`{}`, `true`,
	} {
		if _, err := compileSchema([]byte(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range []string{
		`{"type":"float"}`, `{"anyOf":[{"type":"number"},{"type":"bool"}]}`,
		`{"type":"array","items":{"type":"object","properties":{"a":{"type":"str"}}}}`, `{"type":[1]}`,
	} {
		if _, err := compileSchema([]byte(s)); err == nil || !strings.Contains(err.Error(), "is not a JSON Schema type") {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestMetaPhasesAsStrings(t *testing.T) {
	s, err := Parse("export const meta = { name: 'x', description: 'd', phases: ['Find', { title: 'Fix', detail: 'each' }] }\nreturn 1")
	if err != nil || len(s.Meta.Phases) != 2 || s.Meta.Phases[0].Title != "Find" || s.Meta.Phases[1].Detail != "each" {
		t.Fatalf("%+v %v", s, err)
	}
}

// A harness that only relays text gets structured output by giving the
// agent Instructions(): the schema, and the feedback on a retry.
func TestInstructionsForTextOnlyAgents(t *testing.T) {
	h := newHarness(t, nil)
	var prompts []string
	h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
		prompts = append(prompts, req.Instructions())
		if req.Attempt == 1 {
			return AgentResult{Text: "I found three files."}, nil // prose: not accepted
		}
		return AgentResult{Text: "Here they are:\n```json\n{\"files\": [\"a.go\"]}\n```"}, nil
	}
	st := h.run(`return (await agent('List the files.', { schema: { type: 'object', properties: { files: { type: 'array' } }, required: ['files'] } })).files`)
	eq(t, result(t, st), []string{"a.go"})
	if len(prompts) != 2 || !strings.HasPrefix(prompts[0], "List the files.\n\n") || !strings.Contains(prompts[0], `"required":["files"]`) ||
		strings.Contains(prompts[0], "previous answer") || !strings.Contains(prompts[1], "Your previous answer was not accepted: ") {
		t.Fatalf("prompts %q", prompts)
	}
	if got := (AgentRequest{Prompt: "plain"}).Instructions(); got != "plain" {
		t.Fatalf("%q", got)
	}
}
