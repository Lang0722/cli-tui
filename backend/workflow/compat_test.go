package workflow

import (
	"context"
	"strings"
	"testing"
)

// Scripts written the way a model writes JavaScript when it has only read
// the guide: modern syntax, the usual helpers, the usual habits.
func TestScriptCompat(t *testing.T) {
	cases := []struct {
		name, body string
		want       string // substring of the JSON result
	}{
		{"helpers and Promise.all", `
async function review(file) {
  const r = await agent(` + "`Review ${file}`" + `, { label: file })
  return { file, r }
}
const files = ['a.go', 'b.go', 'c.go']
const out = await Promise.all(files.map(review))
return out.map(({ file, r }) => file + '=' + r).join(';')`, `a.go=re: Review a.go;b.go=re: Review b.go`},
		{"arrow helpers, spread, destructuring, optional chaining, nullish", `
const pick = ({ a, ...rest }) => ({ a, n: Object.keys(rest).length })
const x = { a: 1, b: 2, c: 3 }
const y = [...[1, 2], ...[3]]
const z = x?.missing?.deep ?? 'dflt'
return { ...pick(x), y, z }`, `"n":2,"y":[1,2,3],"z":"dflt"`},
		{"array and object helpers", `
const xs = [3, 1, 2]
const groups = {}
for (const [i, v] of xs.entries()) (groups[v % 2 ? 'odd' : 'even'] ??= []).push(i)
return {
  flat: [[1], [2, [3]]].flat(Infinity),
  fm: xs.flatMap((v) => [v, v * 2]).length,
  at: xs.at(-1),
  sorted: [...xs].sort((a, b) => a - b),
  entries: Object.fromEntries(Object.entries({ a: 1 }).map(([k, v]) => [k.toUpperCase(), v + 1])),
  incl: xs.includes(2),
  find: xs.findLast((v) => v > 1),
  groups,
  set: [...new Set([1, 1, 2])],
  map: [...new Map([['k', 1]]).keys()],
  pad: String(7).padStart(3, '0'),
  rep: 'a-b-c'.replaceAll('-', '+'),
  trim: '  x '.trim(),
}`, `"flat":[1,2,3],"fm":6,"at":2,"sorted":[1,2,3],"entries":{"A":2}`},
		{"regex and string work", `
const m = 'src/routes/users.ts'.match(/([^/]+)\.ts$/)
const named = 'v1.22'.match(/v(?<major>\d+)\.(?<minor>\d+)/)
return { base: m[1], major: named.groups.major, lines: 'a\nb\r\nc'.split(/\r?\n/).length }`, `"base":"users","major":"1","lines":3`},
		{"JSON round trips and numbers", `
const o = JSON.parse('{"a":[1,2,{"b":null}]}')
return { s: JSON.stringify(o, null, 2).length, n: Number.parseInt('42px'), f: (0.1 + 0.2).toFixed(2), max: Math.max(...[1, 5, 3]), r: Math.round(2.5) }`, `"n":42,"f":"0.30","max":5,"r":3`},
		{"try, catch, finally and throw inside helpers", `
let steps = []
async function risky(i) {
  try {
    if (i === 1) throw new Error('boom ' + i)
    return await agent('ok ' + i)
  } catch (e) {
    steps.push(e.message)
    return null
  } finally {
    steps.push('f' + i)
  }
}
const r = await Promise.all([0, 1, 2].map(risky))
return { r: r.filter(Boolean).length, steps: steps.sort() }`, `"r":2,"steps":["boom 1","f0","f1","f2"]`},
		{"for await over promises and sequential loop", `
const out = []
for await (const r of [agent('a'), agent('b')]) out.push(r)
for (const p of ['c', 'd']) out.push(await agent(p))
return out`, `["re: a","re: b","re: c","re: d"]`},
		{"Promise.allSettled and Promise.race", `
const s = await Promise.allSettled([agent('a'), Promise.reject(new Error('no'))])
const first = await Promise.race([agent('b'), agent('c')])
return { s: s.map((x) => x.status), first: typeof first }`, `"s":["fulfilled","rejected"],"first":"string"`},
		{"chunked batches", `
const items = Array.from({ length: 10 }, (_, i) => i)
const chunks = []
for (let i = 0; i < items.length; i += 4) chunks.push(items.slice(i, i + 4))
let n = 0
for (const c of chunks) n += (await parallel(c.map((i) => () => agent('item ' + i)))).length
return n`, `10`},
		{"nested pipeline in parallel", `
const r = await parallel([
  () => pipeline(['a', 'b'], (x) => agent('one ' + x), (prev, x) => agent('two ' + x + ' after ' + prev)),
  async () => (await agent('solo')).length,
])
return r`, `"re: two a after re: one a"`},
		{"console is there", `
console.log('hello', { a: 1 }, [1, 2])
console.error('bad')
console.warn('careful')
console.info('fyi')
console.debug('dbg')
return 'ok'`, `"ok"`},
		{"classes, generators, symbols, getters", `
class Acc { #n = 0; add(x) { this.#n += x; return this } get total() { return this.#n } static of() { return new Acc() } }
function* gen() { yield 1; yield 2 }
return { t: Acc.of().add(2).add(3).total, g: [...gen()], s: typeof Symbol('x') }`, `"t":5,"g":[1,2],"s":"symbol"`},
		{"labelled template and tagged strings", "const n = 3\nreturn `${n} files\n${[1, 2].map((x) => `- ${x}`).join('\\n')}`", `3 files\n- 1\n- 2`},
		{"dates from args are fine", `
const d = new Date(args.now)
return { y: d.getUTCFullYear(), iso: d.toISOString(), parsed: Date.parse('2026-01-02T00:00:00Z') > 0, utc: Date.UTC(2026, 0, 1) > 0 }`, `"y":2026`},
		{"structured results drive branching", `
const SCHEMA = { type: 'object', properties: { files: { type: 'array', items: { type: 'string' } } }, required: ['files'] }
const { files } = await agent('list', { schema: SCHEMA })
return files.length`, `2`},
		{"returning undefined, and trailing expression statements", `
await agent('side effect')
log('done')`, ``},
		{"logging odd values does not fail the run", `
const cyc = {}; cyc.self = cyc
log(cyc, 10n, undefined, null, () => 1, Symbol('s') .toString(), new Error('e'))
return 'ok'`, `"ok"`},
		{"the Date guard holds through the prototype", `
try { new (new Date(0)).constructor(); return 'bypassed' } catch (e) { return 'guarded' }`, `"guarded"`},
		{"strict mode mistakes are caught, not silent", `
try { undeclared = 1; return 'sloppy' } catch (e) { return e.name }`, `"ReferenceError"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.f.answer = func(ctx context.Context, req AgentRequest) (AgentResult, error) {
				if len(req.Schema) > 0 {
					return AgentResult{Output: []byte(`{"files":["a","b"]}`)}, nil
				}
				return AgentResult{Text: "re: " + req.Prompt}, nil
			}
			st := h.run(c.body, `{"now":"2026-03-04T05:06:07Z"}`)
			if st.Status != StatusCompleted {
				t.Fatalf("status %s: %s\nlogs: %q", st.Status, st.Error, st.Logs)
			}
			if !strings.Contains(string(st.Result), c.want) {
				t.Fatalf("result %s\nwant it to contain %s", st.Result, c.want)
			}
		})
	}
}
