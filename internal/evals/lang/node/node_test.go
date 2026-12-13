package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/evals/lang"
)

const tricky = `import { x } from './dep.mjs';
const re = /[}{]/g;
// a comment with } and {
/* block { */
export function alpha(a, b) {
  const s = "}" + '{' + ` + "`" + `${a + "}"}` + "`" + `;
  if (a === b && /\}/.test(s)) {
    return a / b;
  }
  return a < b ? 1 : 0;
}

export const beta = async (n) => {
  let total = 0;
  for (let i = 0; i < n; i++) total += i;
  return total;
};

const gamma = n => n * 2;

function* gen() {
  yield 1;
}

export default function delta(q) {
  return {
    q,
  };
}
`

func TestScanAndFindDecls(t *testing.T) {
	toks, err := scan(tricky)
	if err != nil {
		t.Fatal(err)
	}
	var skipped []string
	ds := findDecls(tricky, toks, true, func(s string) { skipped = append(skipped, s) })
	var names []string
	for _, d := range ds {
		names = append(names, d.name)
		if tricky[d.end-1] != '}' || tricky[d.bodyOpen] != '{' {
			t.Errorf("%s: bad offsets", d.name)
		}
	}
	if got := strings.Join(names, ","); got != "alpha,beta,delta" {
		t.Fatalf("decls = %s", got)
	}
	if got := strings.Join(skipped, ","); got != "arrow function without a block body,generator function" {
		t.Fatalf("skipped = %s", got)
	}
	if !strings.HasPrefix(tricky[ds[0].start:], "function alpha") || !ds[0].exported {
		t.Fatalf("alpha start: %q", tricky[ds[0].start:ds[0].start+20])
	}
}

func TestScanRefusesWhatItCannotRead(t *testing.T) {
	for _, src := range []string{"const s = 'unterminated\n", "function f() {", "x = `abc", "/* open", "a = (b]"} {
		if _, err := scan(src); err == nil {
			t.Errorf("scan(%q) accepted", src)
		}
	}
}

func TestStrictColumnZero(t *testing.T) {
	src := "function f() {\n  return 1;\n  }\n"
	toks, err := scan(src)
	if err != nil {
		t.Fatal(err)
	}
	var skipped []string
	if ds := findDecls(src, toks, true, func(s string) { skipped = append(skipped, s) }); len(ds) != 0 {
		t.Fatal("indented closing brace accepted in strict mode")
	}
	if len(skipped) != 1 {
		t.Fatalf("skips: %v", skipped)
	}
}

func fixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"src/calc.mjs": `export function clamp(x, lo, hi) {
  if (x < lo) {
    return lo;
  }
  return x > hi ? hi : x;
}

export function tiny() { return 1; }

export function sum(xs) {
  let t = 0;
  for (const x of xs) t += x;
  return t;
}
`,
		"src/unused.mjs": "export function lonely(a) {\n  const b = a;\n  const c = b;\n  return c;\n}\n",
		"test/calc.test.mjs": `import { test } from 'node:test';
import assert from 'node:assert/strict';
import { clamp, sum } from '../src/calc.mjs';
test('clamp', () => { assert.equal(clamp(5, 0, 3), 3); assert.equal(clamp(-1, 0, 3), 0); assert.equal(clamp(2, 0, 3), 2); });
test('sum', () => { assert.equal(sum([1, 2, 3]), 6); });
`,
		"node_modules/x/index.js": "function ignored() {\n  return 1;\n  return 2;\n  return 3;\n}\n",
	}
	for p, c := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestUnitsAndTargets(t *testing.T) {
	a := New()
	a.MinBodyLines = 2
	units, skips, err := a.Units(fixture(t))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, u := range units {
		ids = append(ids, u.ID+"="+u.Target)
	}
	if got := strings.Join(ids, " "); got != "src/calc.mjs#clamp=test/calc.test.mjs src/calc.mjs#sum=test/calc.test.mjs" {
		t.Fatalf("units: %s", got)
	}
	if skips["no test file imports this file"] != 1 || skips["closing brace not at column 0"] != 1 {
		t.Fatalf("skips: %v", skips)
	}
}

func TestStubMutantsSplice(t *testing.T) {
	a := New()
	dir := fixture(t)
	src, _ := os.ReadFile(filepath.Join(dir, "src/calc.mjs"))
	u := lang.Unit{File: "src/calc.mjs", Name: "clamp", Ident: "clamp"}
	stub, err := a.Stub(src, u)
	if err != nil || !strings.Contains(string(stub), "function clamp(x, lo, hi) {\n  return undefined;\n}") {
		t.Fatalf("stub: %v\n%s", err, stub)
	}
	ms, err := a.Mutants(src, u)
	if err != nil {
		t.Fatal(err)
	}
	var descs []string
	for _, m := range ms {
		descs = append(descs, m.Desc)
	}
	if len(ms) != 2 || !strings.Contains(descs[0], "< became <=") || !strings.Contains(descs[1], "> became >=") {
		t.Fatalf("mutants: %v", descs)
	}
	if got := string(ms[0].Apply(src)); !strings.Contains(got, "if (x <= lo)") {
		t.Fatalf("apply: %s", got)
	}

	orig, _ := a.Func(src, u)
	// A whole function with export and a helper, inside prose.
	reply := "export " + strings.Replace(orig, "x < lo", "below(x, lo)", 1) + "\n\nfunction below(a, b) {\n  return a < b;\n}\n"
	out, err := a.Splice(stub, u, reply)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "export function clamp") || strings.Contains(s, "export export") ||
		!strings.Contains(s, "function below(a, b)") || strings.Contains(s, "return undefined") {
		t.Fatalf("splice:\n%s", s)
	}
	// Body statements only.
	out, err = a.Splice(stub, u, "return Math.min(hi, Math.max(lo, x));")
	if err != nil || !strings.Contains(string(out), "function clamp(x, lo, hi) {\nreturn Math.min") {
		t.Fatalf("body splice: %v\n%s", err, out)
	}
	// Wrong function.
	if _, err := a.Splice(stub, u, "function other() {\n  return 1;\n}"); err == nil {
		t.Fatal("a reply defining another function was accepted")
	}
	if _, err := a.Splice(stub, u, "return 'oops;"); err == nil {
		t.Fatal("unreadable reply accepted")
	}
}

func TestIndex(t *testing.T) {
	a := New()
	dir := t.TempDir()
	src := "function a() {\n  return b(1) + obj.c(2);\n}\nfunction b(x) {\n  if (x) return x;\n  return 0;\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "m.mjs"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	idx, err := a.Index(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Funcs) != 2 || strings.Join(idx.Funcs[0].Calls, ",") != "b" {
		t.Fatalf("index: %+v", idx.Funcs)
	}
}

func TestIsTestAndLoadFailed(t *testing.T) {
	for p, want := range map[string]bool{
		"test/a.mjs": true, "x/test/b.js": true, "a.test.mjs": true, "test.js": true, "test-a.js": true,
		"src/a.mjs": false, "src/contest.mjs": false,
	} {
		if isTest(p) != want {
			t.Errorf("isTest(%q) != %v", p, want)
		}
	}
	a := New()
	if !a.LoadFailed([]byte("SyntaxError: Unexpected token")) || a.LoadFailed([]byte("AssertionError")) {
		t.Fatal("LoadFailed")
	}
	if a.Name() != "node" || a.Fence() != "js" || a.UsesCache() {
		t.Fatal("identity")
	}
}
