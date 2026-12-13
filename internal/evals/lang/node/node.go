// Package node is the adapter for plain ES-module JavaScript tested with
// `node --test`. It has no parser dependency: a conservative tokenizer finds
// top-level and exported functions, and anything it cannot read safely is
// skipped and counted.
package node

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// Adapter implements lang.Adapter for Node.
type Adapter struct {
	MinBodyLines, MaxBodyLines int
}

// New returns an adapter with default bounds.
func New() *Adapter { return &Adapter{MinBodyLines: 3, MaxBodyLines: 60} }

// Name implements lang.Adapter.
func (*Adapter) Name() string { return "node" }

// Fence implements lang.Adapter.
func (*Adapter) Fence() string { return "js" }

// UsesCache implements lang.Adapter.
func (*Adapter) UsesCache() bool { return false }

var jsExt = map[string]bool{".js": true, ".mjs": true, ".cjs": true}

// isTest follows node --test's default file patterns.
func isTest(rel string) bool {
	base := path.Base(rel)
	stem := strings.TrimSuffix(base, path.Ext(base))
	if strings.HasPrefix("/"+rel, "/test/") || strings.Contains(rel, "/test/") {
		return true
	}
	return stem == "test" || strings.HasPrefix(stem, "test-") ||
		strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, "-test") || strings.HasSuffix(stem, "_test")
}

type jsFile struct {
	rel  string
	src  string
	toks []tok
	err  error
}

func walk(dir string) ([]jsFile, error) {
	var files []jsFile
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if p != dir && (n == "node_modules" || strings.HasPrefix(n, ".") || n == "dist" || n == "build" || n == "coverage") {
				return filepath.SkipDir
			}
			return nil
		}
		if !jsExt[filepath.Ext(p)] {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		f := jsFile{rel: filepath.ToSlash(rel), src: string(b)}
		f.toks, f.err = scan(f.src)
		files = append(files, f)
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].rel < files[j].rel })
	return files, err
}

var importRe = regexp.MustCompile(`(?:\bfrom\s*|\bimport\s*\(?\s*|\brequire\s*\(\s*)['"](\.{1,2}/[^'"]+)['"]`)

// imports lists the repository files a file imports by relative path.
func imports(f jsFile, exists map[string]bool) []string {
	var out []string
	for _, m := range importRe.FindAllStringSubmatch(f.src, -1) {
		p := path.Clean(path.Join(path.Dir(f.rel), m[1]))
		for _, cand := range []string{p, p + ".js", p + ".mjs", p + "/index.js", p + "/index.mjs"} {
			if exists[cand] {
				out = append(out, cand)
				break
			}
		}
	}
	return out
}

// testsFor maps each source file to the test files that import it,
// directly or through other repository files.
func testsFor(files []jsFile) map[string][]string {
	exists := map[string]bool{}
	for _, f := range files {
		exists[f.rel] = true
	}
	graph := map[string][]string{}
	for _, f := range files {
		graph[f.rel] = imports(f, exists)
	}
	out := map[string][]string{}
	for _, f := range files {
		if !isTest(f.rel) {
			continue
		}
		seen := map[string]bool{}
		stack := []string{f.rel}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, m := range graph[n] {
				if !seen[m] {
					seen[m] = true
					stack = append(stack, m)
				}
			}
		}
		for m := range seen {
			out[m] = append(out[m], f.rel)
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out
}

// Units implements lang.Adapter.
func (a *Adapter) Units(dir string) ([]lang.Unit, lang.Skips, error) {
	files, err := walk(dir)
	if err != nil {
		return nil, nil, err
	}
	skips := lang.Skips{}
	tests := testsFor(files)
	var units []lang.Unit
	for _, f := range files {
		if isTest(f.rel) {
			continue
		}
		if f.err != nil {
			skips.Add("file the tokenizer cannot read safely")
			continue
		}
		decls := findDecls(f.src, f.toks, true, skips.Add)
		seen := map[string]int{}
		for _, d := range decls {
			seen[d.name]++
		}
		for _, d := range decls {
			n := strings.Count(f.src[d.bodyOpen:d.bodyClose], "\n") - 1
			switch {
			case seen[d.name] > 1:
				skips.Add("name declared twice in the file")
			case len(tests[f.rel]) == 0:
				skips.Add("no test file imports this file")
			case n < a.MinBodyLines:
				skips.Add("body too short")
			case n > a.MaxBodyLines:
				skips.Add("body too long")
			default:
				units = append(units, lang.Unit{
					ID: f.rel + "#" + d.name, File: f.rel, Name: d.name, Ident: d.name,
					Target: strings.Join(tests[f.rel], " "), BodyLines: n,
				})
			}
		}
	}
	return units, skips, nil
}

func find(src []byte, u lang.Unit, strict bool) (string, []tok, decl, error) {
	s := string(src)
	toks, err := scan(s)
	if err != nil {
		return "", nil, decl{}, err
	}
	for _, d := range findDecls(s, toks, strict, func(string) {}) {
		if d.name == u.Ident {
			return s, toks, d, nil
		}
	}
	return "", nil, decl{}, fmt.Errorf("%s: function %s not found", u.File, u.Name)
}

func replaceBody(src []byte, u lang.Unit, body string) ([]byte, error) {
	s, _, d, err := find(src, u, false)
	if err != nil {
		return nil, err
	}
	return []byte(s[:d.bodyOpen] + body + s[d.end:]), nil
}

// Stub implements lang.Adapter.
func (a *Adapter) Stub(src []byte, u lang.Unit) ([]byte, error) {
	return replaceBody(src, u, "{\n  return undefined;\n}")
}

// Blank implements lang.Adapter.
func (a *Adapter) Blank(src []byte, u lang.Unit) ([]byte, error) {
	return replaceBody(src, u, "{\n  // TODO: body removed; write it\n}")
}

// Func implements lang.Adapter.
func (a *Adapter) Func(src []byte, u lang.Unit) (string, error) {
	s, _, d, err := find(src, u, false)
	if err != nil {
		return "", err
	}
	return s[d.start:d.end], nil
}

var swaps = map[string]string{
	"===": "!==", "!==": "===", "==": "!=", "!=": "==",
	"<": "<=", "<=": "<", ">": ">=", ">=": ">", "&&": "||", "||": "&&",
}

// Mutants implements lang.Adapter.
func (a *Adapter) Mutants(src []byte, u lang.Unit) ([]lang.Mutant, error) {
	s, toks, d, err := find(src, u, false)
	if err != nil {
		return nil, err
	}
	line := func(off int) int { return strings.Count(s[d.start:off], "\n") + 1 }
	var ms []lang.Mutant
	for j := d.bodyTok[0] + 1; j < d.bodyTok[1]; j++ {
		t := toks[j]
		x := t.text(s)
		add := func(with, desc string) {
			ms = append(ms, lang.Mutant{Offset: t.s, Len: len(x), With: with,
				Desc: fmt.Sprintf("line %d of the function: %s", line(t.s), desc)})
		}
		switch t.k {
		case kPunct:
			if to, ok := swaps[x]; ok {
				add(to, x+" became "+to)
			}
			if x == "!" {
				add("", "a ! was removed")
			}
			if (x == "+" || x == "-") && j > 0 {
				p := toks[j-1]
				pt := p.text(s)
				if p.k == kIdent || p.k == kNumber || p.k == kString || pt == ")" || pt == "]" {
					to := map[string]string{"+": "-", "-": "+"}[x]
					add(to, x+" became "+to)
				}
			}
		case kIdent:
			if x == "true" || x == "false" {
				to := map[string]string{"true": "false", "false": "true"}[x]
				add(to, x+" became "+to)
			}
		case kNumber:
			if x == "0" || x == "1" {
				to := map[string]string{"0": "1", "1": "0"}[x]
				add(to, x+" became "+to)
			}
		}
	}
	return ms, nil
}

// Splice implements lang.Adapter.
func (a *Adapter) Splice(src []byte, u lang.Unit, code string) ([]byte, error) {
	s, toks, d, err := find(src, u, false)
	if err != nil {
		return nil, err
	}
	var repl string
	var extra []string
	rtoks, rerr := scan(code)
	if rerr != nil {
		return nil, fmt.Errorf("the reply is not JavaScript the checker can read: %v", rerr)
	}
	rdecls := findDecls(code, rtoks, false, func(string) {})
	defined := topNames(s, toks)
	found := false
	for _, rd := range rdecls {
		if rd.name == u.Ident && !found {
			repl = code[rd.start:rd.end]
			found = true
			continue
		}
		if !defined[rd.name] {
			extra = append(extra, code[rd.start:rd.end])
		}
	}
	if !found {
		if len(rdecls) > 0 {
			return nil, fmt.Errorf("the reply does not define %s", u.Name)
		}
		// Statements only: keep the original header.
		repl = s[d.start:d.bodyOpen] + "{\n" + code + "\n}"
	}
	out := s[:d.start] + repl
	for _, e := range extra {
		out += "\n\n" + e
	}
	out += s[d.end:]
	if _, err := scan(out); err != nil {
		return nil, fmt.Errorf("the file cannot be read with the reply in it: %v", err)
	}
	return []byte(out), nil
}

// topNames lists identifiers bound at the top level of a file.
func topNames(src string, toks []tok) map[string]bool {
	names := map[string]bool{}
	for j := 0; j+1 < len(toks); j++ {
		if toks[j].depth != 0 {
			continue
		}
		switch toks[j].text(src) {
		case "function", "const", "let", "var", "class", "import", "as", ",":
			if toks[j+1].k == kIdent {
				names[toks[j+1].text(src)] = true
			}
		}
	}
	// Names inside import { a, b as c } lists sit at depth 1.
	for j := 0; j+1 < len(toks); j++ {
		if toks[j].depth == 1 && toks[j].k == kIdent {
			names[toks[j].text(src)] = true
		}
	}
	return names
}

var (
	nodeOnce           sync.Once
	nodeDir, nodeRoot  string
	nodeErr            error
	errNodeUnavailable = errors.New("node not found on PATH")
)

// Test implements lang.Adapter: node --test on the test files that import
// the unit's file.
func (a *Adapter) Test(u lang.Unit, ws lang.Workspace) (lang.TestCmd, error) {
	nodeOnce.Do(func() {
		nodeDir, nodeRoot, nodeErr = sandbox.ToolDir("node")
		if nodeErr != nil {
			nodeErr = fmt.Errorf("%w: %v", errNodeUnavailable, nodeErr)
		}
	})
	if nodeErr != nil {
		return lang.TestCmd{}, nodeErr
	}
	args := append([]string{"node", "--test", "--test-concurrency=1"}, strings.Fields(u.Target)...)
	return lang.TestCmd{
		Args:      args,
		Env:       []string{"NODE_OPTIONS=", "SONGBIRD_IN_SANDBOX=1", "NODE_NO_WARNINGS=1"},
		Path:      []string{nodeDir, "/usr/bin", "/bin"},
		ReadPaths: []string{nodeRoot},
	}, nil
}

// LoadFailed implements lang.Adapter.
func (a *Adapter) LoadFailed(out []byte) bool {
	return bytes.Contains(out, []byte("SyntaxError"))
}

var jsKeywords = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true, "function": true,
	"typeof": true, "await": true, "new": true, "super": true, "import": true, "with": true, "do": true,
}

// Index implements lang.Adapter.
func (a *Adapter) Index(dir string) (lang.Index, error) {
	files, err := walk(dir)
	if err != nil {
		return lang.Index{}, err
	}
	var idx lang.Index
	for _, f := range files {
		if isTest(f.rel) || f.err != nil {
			continue
		}
		for _, d := range findDecls(f.src, f.toks, true, func(string) {}) {
			fn := lang.Func{Name: d.name, Ident: d.name, File: f.rel, Source: f.src[d.start:d.end]}
			seen := map[string]bool{}
			for j := d.bodyTok[0] + 1; j < d.bodyTok[1]; j++ {
				t := f.toks[j]
				if t.k != kIdent || j+1 >= len(f.toks) || f.toks[j+1].text(f.src) != "(" {
					continue
				}
				name := t.text(f.src)
				if jsKeywords[name] || (j > 0 && (f.toks[j-1].text(f.src) == "." || f.toks[j-1].text(f.src) == "?.")) {
					continue
				}
				if !seen[name] {
					seen[name] = true
					fn.Calls = append(fn.Calls, name)
				}
			}
			idx.Funcs = append(idx.Funcs, fn)
		}
	}
	return idx, nil
}
