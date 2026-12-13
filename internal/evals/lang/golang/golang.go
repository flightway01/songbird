// Package golang is the Go language adapter: go/ast to find units, make
// stubs and mutants and answer structure questions, `go test` on the unit's
// package to grade.
package golang

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/flightway01/songbird/internal/evals/lang"
	"github.com/flightway01/songbird/internal/evals/sandbox"
)

// Adapter implements lang.Adapter for Go modules.
type Adapter struct {
	// MinBodyLines and MaxBodyLines bound the size of a unit's body.
	MinBodyLines, MaxBodyLines int
	// TestTimeout is passed to go test -timeout.
	TestTimeout string
}

// New returns an adapter with default bounds.
func New() *Adapter { return &Adapter{MinBodyLines: 3, MaxBodyLines: 60, TestTimeout: "90s"} }

// Name implements lang.Adapter.
func (*Adapter) Name() string { return "go" }

// Fence implements lang.Adapter.
func (*Adapter) Fence() string { return "go" }

// UsesCache implements lang.Adapter.
func (*Adapter) UsesCache() bool { return true }

func skipDir(name string) bool {
	return name == "vendor" || name == "testdata" || name == "node_modules" ||
		strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

type goFile struct {
	rel  string
	src  []byte
	fset *token.FileSet
	f    *ast.File
}

// walk parses every non-test Go file and reports which directories have tests.
func walk(dir string) ([]goFile, map[string]bool, lang.Skips, error) {
	var files []goFile
	hasTests := map[string]bool{}
	skips := lang.Skips{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if strings.HasSuffix(p, "_test.go") {
			hasTests[pathDir(rel)] = true
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, rel, src, parser.ParseComments)
		if err != nil {
			skips.Add("file does not parse")
			return nil
		}
		if ast.IsGenerated(f) {
			skips.Add("generated file")
			return nil
		}
		files = append(files, goFile{rel: rel, src: src, fset: fset, f: f})
		return nil
	})
	return files, hasTests, skips, err
}

func pathDir(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return "."
}

func recvName(fd *ast.FuncDecl) (name string, star bool) {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return "", false
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t, star = s.X, true
	}
	switch x := t.(type) {
	case *ast.IndexExpr:
		t = x.X
	case *ast.IndexListExpr:
		t = x.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name, star
	}
	return "?", star
}

func displayName(fd *ast.FuncDecl) string {
	r, star := recvName(fd)
	switch {
	case r == "":
		return fd.Name.Name
	case star:
		return "(*" + r + ")." + fd.Name.Name
	default:
		return r + "." + fd.Name.Name
	}
}

// Units implements lang.Adapter.
func (a *Adapter) Units(dir string) ([]lang.Unit, lang.Skips, error) {
	files, hasTests, skips, err := walk(dir)
	if err != nil {
		return nil, nil, err
	}
	var units []lang.Unit
	for _, gf := range files {
		for _, d := range gf.f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			switch {
			case fd.Body == nil:
				skips.Add("no body")
				continue
			case fd.Recv == nil && (fd.Name.Name == "init" || fd.Name.Name == "main"):
				skips.Add("init or main")
				continue
			case !hasTests[pathDir(gf.rel)]:
				skips.Add("package has no tests")
				continue
			}
			lb := gf.fset.Position(fd.Body.Lbrace).Line
			rb := gf.fset.Position(fd.Body.Rbrace).Line
			n := rb - lb - 1
			if n < a.MinBodyLines {
				skips.Add("body too short")
				continue
			}
			if n > a.MaxBodyLines {
				skips.Add("body too long")
				continue
			}
			r, _ := recvName(fd)
			name := displayName(fd)
			units = append(units, lang.Unit{
				ID: gf.rel + "#" + name, File: gf.rel, Name: name, Ident: fd.Name.Name, Recv: r,
				Target: "./" + pathDir(gf.rel), BodyLines: n,
			})
		}
	}
	sort.Slice(units, func(i, j int) bool { return units[i].ID < units[j].ID })
	return units, skips, nil
}

// find parses src and returns the declaration of u.
func find(src []byte, u lang.Unit) (*token.FileSet, *ast.File, *ast.FuncDecl, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, u.File, src, parser.ParseComments)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse %s: %w", u.File, err)
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == u.Ident {
			if r, _ := recvName(fd); r == u.Recv && fd.Body != nil {
				return fset, f, fd, nil
			}
		}
	}
	return nil, nil, nil, fmt.Errorf("%s: function %s not found", u.File, u.Name)
}

func off(fset *token.FileSet, p token.Pos) int { return fset.Position(p).Offset }

func replaceBody(src []byte, u lang.Unit, body func(fset *token.FileSet, fd *ast.FuncDecl) string) ([]byte, error) {
	fset, _, fd, err := find(src, u)
	if err != nil {
		return nil, err
	}
	lb, rb := off(fset, fd.Body.Lbrace), off(fset, fd.Body.Rbrace)
	var out bytes.Buffer
	out.Write(src[:lb])
	out.WriteString(body(fset, fd))
	out.Write(src[rb+1:])
	return out.Bytes(), nil
}

// Stub implements lang.Adapter: the body returns zero values at once. The
// original statements stay behind an always-true branch, unreachable, so
// every import the file needs is still used and the stub compiles.
func (a *Adapter) Stub(src []byte, u lang.Unit) ([]byte, error) {
	return replaceBody(src, u, func(fset *token.FileSet, fd *ast.FuncDecl) string {
		var zeros []string
		if fd.Type.Results != nil {
			for _, fl := range fd.Type.Results.List {
				t := string(src[off(fset, fl.Type.Pos()):off(fset, fl.Type.End())])
				for range max(1, len(fl.Names)) {
					zeros = append(zeros, "*new("+t+")")
				}
			}
		}
		body := string(src[off(fset, fd.Body.Lbrace)+1 : off(fset, fd.Body.Rbrace)])
		ret := "return"
		if len(zeros) > 0 {
			ret += " " + strings.Join(zeros, ", ")
		}
		return "{\n\tif true {\n\t\t" + ret + "\n\t}" + body + "}"
	})
}

// blankUnusedImports turns standard-library imports the file no longer
// uses into blank imports, as goimports would remove them, so a correct
// answer that does without one is not failed for an unused import. Only
// the standard library is touched: there the package name is the last
// path element, so the check cannot be fooled.
func blankUnusedImports(src []byte) []byte {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, parser.ParseComments)
	if err != nil {
		return src
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if se, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := se.X.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
		return true
	})
	var edits []int
	for _, im := range f.Imports {
		if im.Name != nil {
			continue
		}
		p, _ := strconv.Unquote(im.Path.Value)
		first, _, _ := strings.Cut(p, "/")
		if strings.Contains(first, ".") || p == "C" {
			continue
		}
		parts := strings.Split(p, "/")
		name := parts[len(parts)-1]
		if len(parts) > 1 && len(name) > 1 && name[0] == 'v' && strings.Trim(name[1:], "0123456789") == "" {
			name = parts[len(parts)-2]
		}
		if !used[name] {
			edits = append(edits, off(fset, im.Path.Pos()))
		}
	}
	out := bytes.Clone(src)
	for i := len(edits) - 1; i >= 0; i-- {
		out = append(out[:edits[i]], append([]byte("_ "), out[edits[i]:]...)...)
	}
	return out
}

// Blank implements lang.Adapter.
func (a *Adapter) Blank(src []byte, u lang.Unit) ([]byte, error) {
	return replaceBody(src, u, func(*token.FileSet, *ast.FuncDecl) string {
		return "{\n\t// TODO: body removed; write it\n}"
	})
}

// Func implements lang.Adapter.
func (a *Adapter) Func(src []byte, u lang.Unit) (string, error) {
	fset, _, fd, err := find(src, u)
	if err != nil {
		return "", err
	}
	return string(src[off(fset, fd.Pos()):off(fset, fd.End())]), nil
}

var swaps = map[token.Token]token.Token{
	token.EQL: token.NEQ, token.NEQ: token.EQL,
	token.LSS: token.LEQ, token.LEQ: token.LSS,
	token.GTR: token.GEQ, token.GEQ: token.GTR,
	token.LAND: token.LOR, token.LOR: token.LAND,
	token.ADD: token.SUB, token.SUB: token.ADD,
}

// Mutants implements lang.Adapter.
func (a *Adapter) Mutants(src []byte, u lang.Unit) ([]lang.Mutant, error) {
	fset, _, fd, err := find(src, u)
	if err != nil {
		return nil, err
	}
	var ms []lang.Mutant
	line := func(p token.Pos) int { return fset.Position(p).Line - fset.Position(fd.Pos()).Line + 1 }
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if to, ok := swaps[x.Op]; ok {
				ms = append(ms, lang.Mutant{Offset: off(fset, x.OpPos), Len: len(x.Op.String()), With: to.String(),
					Desc: fmt.Sprintf("line %d of the function: %s became %s", line(x.OpPos), x.Op, to)})
			}
		case *ast.UnaryExpr:
			if x.Op == token.NOT {
				ms = append(ms, lang.Mutant{Offset: off(fset, x.OpPos), Len: 1, With: "",
					Desc: fmt.Sprintf("line %d of the function: a ! was removed", line(x.OpPos))})
			}
		case *ast.IncDecStmt:
			to := map[token.Token]string{token.INC: "--", token.DEC: "++"}[x.Tok]
			ms = append(ms, lang.Mutant{Offset: off(fset, x.TokPos), Len: 2, With: to,
				Desc: fmt.Sprintf("line %d of the function: %s became %s", line(x.TokPos), x.Tok, to)})
		case *ast.Ident:
			if x.Name == "true" || x.Name == "false" {
				to := map[string]string{"true": "false", "false": "true"}[x.Name]
				ms = append(ms, lang.Mutant{Offset: off(fset, x.Pos()), Len: len(x.Name), With: to,
					Desc: fmt.Sprintf("line %d of the function: %s became %s", line(x.Pos()), x.Name, to)})
			}
		case *ast.BasicLit:
			if x.Kind == token.INT && (x.Value == "0" || x.Value == "1") {
				to := map[string]string{"0": "1", "1": "0"}[x.Value]
				ms = append(ms, lang.Mutant{Offset: off(fset, x.Pos()), Len: 1, With: to,
					Desc: fmt.Sprintf("line %d of the function: %s became %s", line(x.Pos()), x.Value, to)})
			}
		}
		return true
	})
	return ms, nil
}

// Splice implements lang.Adapter. code may hold a whole function (with any
// helper functions and imports it needs) or only the statements of a body.
func (a *Adapter) Splice(src []byte, u lang.Unit, code string) ([]byte, error) {
	fset, file, fd, err := find(src, u)
	if err != nil {
		return nil, err
	}
	code = stripPackage(code)
	start, end := off(fset, fd.Pos()), off(fset, fd.End())

	var repl string
	var extra []string
	var newImports []string
	const hdr = "package p\n"
	rf := token.NewFileSet()
	rfile, perr := parser.ParseFile(rf, "reply.go", hdr+code, parser.ParseComments)
	if perr == nil {
		existing := topNames(file)
		var found *ast.FuncDecl
		for _, d := range rfile.Decls {
			g, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			r, _ := recvName(g)
			if g.Name.Name == u.Ident && r == u.Recv && g.Body != nil && found == nil {
				found = g
				continue
			}
			if g.Recv == nil && !existing[g.Name.Name] && g.Name.Name != u.Ident {
				extra = append(extra, text(rf, hdr+code, g))
			}
		}
		if found == nil {
			return nil, fmt.Errorf("the reply does not define %s", u.Name)
		}
		repl = text(rf, hdr+code, found)
		have := map[string]bool{}
		for _, im := range file.Imports {
			have[im.Path.Value] = true
		}
		used := repl + strings.Join(extra, "\n")
		for _, im := range rfile.Imports {
			if have[im.Path.Value] {
				continue
			}
			p, _ := strconv.Unquote(im.Path.Value)
			name := p[strings.LastIndex(p, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			if strings.Contains(used, name+".") {
				spec := im.Path.Value
				if im.Name != nil {
					spec = im.Name.Name + " " + spec
				}
				newImports = append(newImports, "import "+spec)
			}
		}
	} else {
		// Statements only: keep the original signature.
		if _, err := parser.ParseFile(token.NewFileSet(), "body.go", hdr+"func _() {\n"+code+"\n}\n", 0); err != nil {
			return nil, fmt.Errorf("the reply is not Go code that parses: %v", firstLine(perr.Error()))
		}
		repl = string(src[start:off(fset, fd.Body.Lbrace)]) + "{\n" + code + "\n}"
	}

	var out bytes.Buffer
	pkgEnd := off(fset, file.Name.End())
	out.Write(src[:pkgEnd])
	for _, im := range newImports {
		out.WriteString("\n\n" + im)
	}
	out.Write(src[pkgEnd:start])
	out.WriteString(repl)
	for _, e := range extra {
		out.WriteString("\n\n" + e)
	}
	out.Write(src[end:])
	if _, err := parser.ParseFile(token.NewFileSet(), u.File, out.Bytes(), 0); err != nil {
		return nil, fmt.Errorf("the file does not parse with the reply in it: %v", firstLine(err.Error()))
	}
	return blankUnusedImports(out.Bytes()), nil
}

func text(fset *token.FileSet, src string, n ast.Node) string {
	return src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset]
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

func stripPackage(code string) string {
	lines := strings.Split(code, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "package ") {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func topNames(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, d := range f.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if x.Recv == nil {
				names[x.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, s := range x.Specs {
				switch sp := s.(type) {
				case *ast.TypeSpec:
					names[sp.Name.Name] = true
				case *ast.ValueSpec:
					for _, n := range sp.Names {
						names[n.Name] = true
					}
				}
			}
		}
	}
	return names
}

type toolchain struct {
	bin, goroot, modcache string
	err                   error
}

var (
	tcOnce sync.Once
	tc     toolchain
)

func hostToolchain() toolchain {
	tcOnce.Do(func() {
		dir, _, err := sandbox.ToolDir("go")
		if err != nil {
			tc.err = fmt.Errorf("go toolchain not found: %w", err)
			return
		}
		out, err := exec.Command(filepath.Join(dir, "go"), "env", "GOROOT", "GOMODCACHE").Output()
		if err != nil {
			tc.err = fmt.Errorf("go env: %w", err)
			return
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) != 2 {
			tc.err = errors.New("go env: unexpected output")
			return
		}
		tc = toolchain{bin: dir, goroot: lines[0], modcache: lines[1]}
	})
	return tc
}

// Test implements lang.Adapter: go test on the unit's package, offline,
// with the module cache read-only and a private build cache.
func (a *Adapter) Test(u lang.Unit, ws lang.Workspace) (lang.TestCmd, error) {
	t := hostToolchain()
	if t.err != nil {
		return lang.TestCmd{}, t.err
	}
	return lang.TestCmd{
		// -trimpath keeps the workspace's random directory out of the build
		// cache keys, so every run reuses what the baseline compiled into the
		// warm cache instead of compiling the repo's packages again.
		Args: []string{"go", "test", "-count=1", "-vet=off", "-trimpath", "-timeout=" + a.TestTimeout, u.Target},
		Env: []string{
			"GOCACHE=" + ws.Cache,
			"GOMODCACHE=" + t.modcache,
			// Fixed, not per workspace, so it cannot change cache keys.
			"GOPATH=" + filepath.Join(filepath.Dir(t.modcache), "gopath-unused"),
			"GOFLAGS=-mod=readonly",
			"GOPROXY=off",
			"GOSUMDB=off",
			"GOTOOLCHAIN=local",
			"GOTELEMETRY=off",
			"GOENV=off",
			"GOWORK=off",
			"CGO_ENABLED=0",
			"SONGBIRD_IN_SANDBOX=1",
		},
		Path:      []string{t.bin, "/usr/bin", "/bin"},
		ReadPaths: []string{t.goroot, t.modcache},
	}, nil
}

// LoadFailed implements lang.Adapter.
func (a *Adapter) LoadFailed(out []byte) bool {
	return bytes.Contains(out, []byte("[build failed]")) || bytes.Contains(out, []byte("[setup failed]"))
}

// Index implements lang.Adapter.
func (a *Adapter) Index(dir string) (lang.Index, error) {
	files, _, _, err := walk(dir)
	if err != nil {
		return lang.Index{}, err
	}
	var idx lang.Index
	types := map[string]*lang.Type{}
	var order []string
	for _, gf := range files {
		imports := map[string]bool{}
		for _, im := range gf.f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			name := p[strings.LastIndex(p, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = true
		}
		for _, d := range gf.f.Decls {
			switch x := d.(type) {
			case *ast.FuncDecl:
				if x.Body == nil {
					continue
				}
				fn := lang.Func{Name: displayName(x), Ident: x.Name.Name, File: gf.rel,
					Source: string(gf.src[off(gf.fset, x.Pos()):off(gf.fset, x.End())])}
				seen := map[string]bool{}
				ast.Inspect(x.Body, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					var name string
					switch f := c.Fun.(type) {
					case *ast.Ident:
						name = f.Name
					case *ast.SelectorExpr:
						if id, ok := f.X.(*ast.Ident); ok && imports[id.Name] {
							name = id.Name + "." + f.Sel.Name
						} else {
							name = f.Sel.Name
						}
					}
					if name != "" && !seen[name] {
						seen[name] = true
						fn.Calls = append(fn.Calls, name)
					}
					return true
				})
				idx.Funcs = append(idx.Funcs, fn)
				if r, _ := recvName(x); r != "" && r != "?" {
					key := gf.rel[:max(0, strings.LastIndex(gf.rel, "/"))] + "." + r
					t := types[key]
					if t == nil {
						t = &lang.Type{Name: r, File: gf.rel}
						types[key] = t
						order = append(order, key)
					}
					t.Methods = append(t.Methods, x.Name.Name)
					sig := string(gf.src[off(gf.fset, x.Pos()):off(gf.fset, x.Body.Lbrace)])
					t.Sigs = append(t.Sigs, strings.TrimSpace(sig))
				}
			case *ast.GenDecl:
				for _, s := range x.Specs {
					ts, ok := s.(*ast.TypeSpec)
					if !ok {
						continue
					}
					it, ok := ts.Type.(*ast.InterfaceType)
					if !ok {
						continue
					}
					var methods []string
					plain := true
					for _, m := range it.Methods.List {
						if len(m.Names) == 0 {
							plain = false // embedded interface or type set
							break
						}
						for _, n := range m.Names {
							methods = append(methods, n.Name)
						}
					}
					if plain && len(methods) > 0 {
						idx.Ifaces = append(idx.Ifaces, lang.Iface{Name: ts.Name.Name, File: gf.rel, Methods: methods,
							Source: "type " + string(gf.src[off(gf.fset, ts.Pos()):off(gf.fset, ts.End())])})
					}
				}
			}
		}
	}
	for _, k := range order {
		idx.Types = append(idx.Types, *types[k])
	}
	return idx, nil
}
