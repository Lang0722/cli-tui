package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
)

// Meta is a script's `export const meta = {...}` block.
type Meta struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Phases      []MetaPhase `json:"phases,omitempty"`
}

// MetaPhase is one planned phase; Title is the string the script passes
// to phase().
type MetaPhase struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

// UnmarshalJSON also takes a bare string as the title.
func (p *MetaPhase) UnmarshalJSON(data []byte) error {
	var title string
	if json.Unmarshal(data, &title) == nil {
		*p = MetaPhase{Title: title}
		return nil
	}
	type plain MetaPhase
	return json.Unmarshal(data, (*plain)(p))
}

// Script is a parsed workflow script.
type Script struct {
	Source string
	Meta   Meta

	program *goja.Program // the body as an async function expression
}

var (
	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	// The meta declaration, after leading blank space and comments.
	exportRE = regexp.MustCompile(`^export(\s+const\s+meta\b)`)
)

// wrapPrefix turns the script body into an async function, on the body's
// own first line so that error positions keep the script's line numbers.
const wrapPrefix = "(async function () {"

// Parse checks a script and reads its meta block. The script is plain
// JavaScript whose first statement is `export const meta = { name,
// description, phases? }`, a literal with no variables or calls. The rest
// runs as the body of an async function: await and return work at the top
// level, import does not exist.
func Parse(src string) (*Script, error) {
	src = strings.TrimPrefix(src, "\ufeff")
	start := skipSpaceAndComments(src)
	m := exportRE.FindStringSubmatchIndex(src[start:])
	if m == nil {
		return nil, errors.New("the script must begin with `export const meta = { name, description }`")
	}
	// Blank out "export": the body is a function, where export is a
	// syntax error. Same length, so positions stay.
	body := src[:start] + "      " + src[start+len("export"):]
	wrapped := wrapPrefix + body + "\n})"
	tree, err := parser.ParseFile(nil, "workflow.js", wrapped, 0)
	if err != nil {
		return nil, fmt.Errorf("syntax error: %s", cleanParseError(err))
	}
	lit, err := metaLiteral(tree)
	if err != nil {
		return nil, err
	}
	meta, err := evalMeta(wrapped[int(lit.Idx0())-1 : int(lit.Idx1())-1])
	if err != nil {
		return nil, err
	}
	if !nameRE.MatchString(meta.Name) {
		return nil, fmt.Errorf("meta.name %q must be letters, digits, '-' or '_' (at most 64, starting with a letter or digit)", meta.Name)
	}
	if strings.TrimSpace(meta.Description) == "" {
		return nil, errors.New("meta.description is required")
	}
	seen := map[string]bool{}
	for _, p := range meta.Phases {
		if strings.TrimSpace(p.Title) == "" {
			return nil, errors.New("meta.phases: every phase needs a title")
		}
		if seen[p.Title] {
			return nil, fmt.Errorf("meta.phases: %q is listed twice", p.Title)
		}
		seen[p.Title] = true
	}
	prog, err := goja.CompileAST(tree, true)
	if err != nil {
		return nil, fmt.Errorf("syntax error: %s", cleanParseError(err))
	}
	return &Script{Source: src, Meta: meta, program: prog}, nil
}

// skipSpaceAndComments returns the offset of the first token of src.
func skipSpaceAndComments(src string) int {
	i := 0
	for i < len(src) {
		switch {
		case src[i] == ' ' || src[i] == '\t' || src[i] == '\n' || src[i] == '\r':
			i++
		case strings.HasPrefix(src[i:], "//"):
			n := strings.IndexByte(src[i:], '\n')
			if n < 0 {
				return len(src)
			}
			i += n + 1
		case strings.HasPrefix(src[i:], "/*"):
			n := strings.Index(src[i+2:], "*/")
			if n < 0 {
				return len(src)
			}
			i += n + 4
		default:
			return i
		}
	}
	return i
}

// line1RE finds a position on line 1, where the wrapper stands before the
// script's own text.
var line1RE = regexp.MustCompile(`(Line |workflow\.js:)1:(\d+)`)

// ownColumns turns positions in the wrapped source into positions in the
// script: columns on line 1 lose the wrapper's width.
func ownColumns(s string) string {
	return line1RE.ReplaceAllStringFunc(s, func(m string) string {
		sub := line1RE.FindStringSubmatch(m)
		col, _ := strconv.Atoi(sub[2])
		return sub[1] + "1:" + strconv.Itoa(max(col-len(wrapPrefix), 1))
	})
}

func cleanParseError(err error) string {
	s := err.Error()
	// "workflow.js: Line 3:7 Unexpected token (and 2 more errors)"
	s = ownColumns(strings.TrimPrefix(s, "workflow.js: "))
	if strings.Contains(s, "import") || strings.Contains(s, "reserved word") {
		s += " (a workflow script cannot import modules or export anything but meta)"
	}
	return s
}

// metaLiteral finds the object literal of `const meta = {...}`, the first
// statement of the wrapped body, and checks that it is a pure literal.
func metaLiteral(tree *ast.Program) (*ast.ObjectLiteral, error) {
	bad := errors.New("the first statement must be `export const meta = { ... }`")
	if len(tree.Body) != 1 {
		return nil, bad
	}
	es, ok := tree.Body[0].(*ast.ExpressionStatement)
	if !ok {
		return nil, bad
	}
	fn, ok := es.Expression.(*ast.FunctionLiteral)
	if !ok || fn.Body == nil || len(fn.Body.List) == 0 {
		return nil, bad
	}
	decl, ok := fn.Body.List[0].(*ast.LexicalDeclaration)
	if !ok || decl.Token != token.CONST || len(decl.List) != 1 {
		return nil, bad
	}
	id, ok := decl.List[0].Target.(*ast.Identifier)
	if !ok || id.Name != "meta" {
		return nil, bad
	}
	lit, ok := decl.List[0].Initializer.(*ast.ObjectLiteral)
	if !ok {
		return nil, errors.New("meta must be an object literal")
	}
	if err := pureLiteral(lit); err != nil {
		return nil, err
	}
	return lit, nil
}

// pureLiteral accepts objects, arrays, strings, numbers, booleans and
// null, and nothing that would have to be evaluated.
func pureLiteral(e ast.Expression) error {
	notLiteral := errors.New("meta must be a plain literal: no variables, function calls, spreads or template expressions")
	switch v := e.(type) {
	case *ast.StringLiteral, *ast.NumberLiteral, *ast.BooleanLiteral, *ast.NullLiteral:
		return nil
	case *ast.TemplateLiteral:
		if v.Tag != nil || len(v.Expressions) > 0 {
			return notLiteral
		}
		return nil
	case *ast.UnaryExpression:
		if _, ok := v.Operand.(*ast.NumberLiteral); ok && v.Operator == token.MINUS && !v.Postfix {
			return nil
		}
		return notLiteral
	case *ast.ArrayLiteral:
		for _, el := range v.Value {
			if el == nil {
				return notLiteral
			}
			if err := pureLiteral(el); err != nil {
				return err
			}
		}
		return nil
	case *ast.ObjectLiteral:
		for _, p := range v.Value {
			kp, ok := p.(*ast.PropertyKeyed)
			if !ok || kp.Computed || kp.Kind != ast.PropertyKindValue {
				return notLiteral
			}
			if _, ok := kp.Key.(*ast.StringLiteral); !ok {
				if _, ok := kp.Key.(*ast.NumberLiteral); !ok {
					return notLiteral
				}
			}
			if err := pureLiteral(kp.Value); err != nil {
				return err
			}
		}
		return nil
	}
	return notLiteral
}

// evalMeta evaluates a checked literal in a throwaway runtime.
func evalMeta(lit string) (Meta, error) {
	var meta Meta
	v, err := goja.New().RunString("JSON.stringify(" + lit + ")")
	if err != nil {
		return meta, fmt.Errorf("meta: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(v.String()))
	if err := dec.Decode(&meta); err != nil {
		return meta, errors.New("meta: name and description must be strings, and phases a list of { title, detail? }")
	}
	return meta, nil
}

// prelude defines the script API that is easier to write in JavaScript,
// and removes the sources of non-determinism: a resumed run has to make
// the same agent() calls as the run it continues. The natives (__agent,
// __phase, __log, __fanout) are installed by the execution before it.
const prelude = `(function () {
  'use strict';
  const g = globalThis;
  const native = { agent: g.__agent, phase: g.__phase, log: g.__log, fanout: g.__fanout };
  delete g.__agent; delete g.__phase; delete g.__log; delete g.__fanout;

  const why = ' is not available in a workflow script: a resumed run must repeat the same agent() calls. Pass timestamps or random values in through args.';
  const RealDate = Date;
  function GuardedDate(...a) {
    if (!new.target) throw new Error('Date()' + why);
    if (a.length === 0) throw new Error('new Date() without arguments' + why);
    return new RealDate(...a);
  }
  GuardedDate.prototype = RealDate.prototype;
  RealDate.prototype.constructor = GuardedDate;
  GuardedDate.UTC = RealDate.UTC;
  GuardedDate.parse = RealDate.parse;
  GuardedDate.now = function () { throw new Error('Date.now()' + why); };
  g.Date = GuardedDate;
  Math.random = function () { throw new Error('Math.random()' + why); };

  const message = (e) => (e && e.message) ? String(e.message) : String(e);

  g.agent = function agent(prompt, options) {
    if (typeof prompt !== 'string' || prompt.trim() === '') {
      throw new TypeError('agent(prompt, options?): prompt must be a non-empty string');
    }
    if (options !== undefined && options !== null && (typeof options !== 'object' || Array.isArray(options))) {
      throw new TypeError('agent(prompt, options?): options must be an object');
    }
    return native.agent(prompt, options ? JSON.stringify(options) : '');
  };

  g.phase = function phase(title) {
    if (typeof title !== 'string' || title.trim() === '') {
      throw new TypeError('phase(title): title must be a non-empty string');
    }
    native.phase(title);
  };

  // show words a value for a log line. It never throws: a cycle or a
  // BigInt in a log call must not fail the run.
  const show = (p) => {
    if (typeof p === 'string') return p;
    if (p instanceof Error) return String(p);
    try {
      const s = JSON.stringify(p);
      return s === undefined ? String(p) : s;
    } catch (e) {
      return String(p);
    }
  };
  g.log = function log(...parts) {
    native.log(parts.map(show).join(' '));
  };
  // Models write console.log out of habit: it is log().
  g.console = {};
  for (const k of ['log', 'info', 'debug', 'warn', 'error', 'trace']) g.console[k] = g.log;

  // parallel([thunk | promise | value, ...]) or parallel(a, b, ...): runs
  // them together and resolves to their results in order. An item that
  // throws becomes null.
  g.parallel = function parallel(...xs) {
    const list = (xs.length === 1 && Array.isArray(xs[0])) ? xs[0] : xs;
    native.fanout(list.length, 'parallel');
    return Promise.all(list.map((x, i) =>
      Promise.resolve()
        .then(() => (typeof x === 'function' ? x(i) : x))
        .then((v) => (v === undefined ? null : v), (e) => {
          native.log('parallel: item ' + (i + 1) + ' failed: ' + message(e));
          return null;
        })));
  };

  // pipeline(items, stage1, stage2, ...): every item goes through the
  // stages on its own, items side by side. stage1(item, index); later
  // stages get (previous result, item, index). An item whose stage throws
  // becomes null.
  g.pipeline = function pipeline(items, ...stages) {
    if (!Array.isArray(items)) throw new TypeError('pipeline(items, ...stages): items must be an array');
    if (stages.length === 0 || stages.some((s) => typeof s !== 'function')) {
      throw new TypeError('pipeline(items, ...stages): every stage must be a function');
    }
    native.fanout(items.length, 'pipeline');
    return Promise.all(items.map(async (item, i) => {
      try {
        let v = await stages[0](item, i);
        for (let k = 1; k < stages.length; k++) v = await stages[k](v, item, i);
        return v === undefined ? null : v;
      } catch (e) {
        native.log('pipeline: item ' + (i + 1) + ' failed: ' + message(e));
        return null;
      }
    }));
  };
})();`
