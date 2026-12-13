// Package lang is the seam between the evals engine and a programming
// language. An Adapter finds testable units in a repository, makes stubs and
// mutants of them, splices a model's function back in, says how to run the
// relevant tests, and answers structure questions from the syntax tree.
//
// Adapters never run anything themselves; the tasks package runs the test
// command an adapter describes inside a sandbox.
package lang

import (
	"fmt"
	"sort"
	"strings"
)

// Unit is one function the repository's tests may exercise.
type Unit struct {
	// ID is stable for a given commit: file and display name.
	ID string `json:"id"`
	// File is the slash-separated path relative to the repository root.
	File string `json:"file"`
	// Name is the display name, such as "(*Table).lookup" or "parseArgs".
	Name string `json:"name"`
	// Ident is the bare identifier the declaration defines.
	Ident string `json:"ident"`
	// Recv is the Go receiver type name without the star, or "".
	Recv string `json:"recv,omitempty"`
	// Target says which tests to run: a Go package path such as
	// "./internal/routing", or space-separated Node test files.
	Target string `json:"target"`
	// BodyLines counts the lines strictly between the body's braces.
	BodyLines int `json:"body_lines"`
	// TimeoutMs, when set, is the wall-clock limit for one run of this
	// unit's tests, derived from how long they took on the clean tree.
	TimeoutMs int64 `json:"timeout_ms,omitempty"`
}

// Mutant is one small edit to a file: replace Len bytes at Offset with With.
type Mutant struct {
	Offset int    `json:"offset"`
	Len    int    `json:"len"`
	With   string `json:"with"`
	Desc   string `json:"desc"`
}

// Apply returns src with the edit made.
func (m Mutant) Apply(src []byte) []byte {
	out := make([]byte, 0, len(src)+len(m.With))
	out = append(out, src[:m.Offset]...)
	out = append(out, m.With...)
	return append(out, src[m.Offset+m.Len:]...)
}

// Workspace is one throwaway copy, all paths absolute.
type Workspace struct {
	Root  string // the sandbox root; everything below is inside it
	Repo  string // the copy of the repository
	Tmp   string // private temp directory
	Cache string // private build cache (may be empty for languages without one)
}

// TestCmd is how to run a unit's tests.
type TestCmd struct {
	Args      []string
	Env       []string
	Path      []string // directories searched for Args[0]
	ReadPaths []string // directories outside the workspace the tests must read
}

// Func is one function in the repository's structure index.
type Func struct {
	Name   string   `json:"name"`  // display name
	Ident  string   `json:"ident"` // bare identifier
	File   string   `json:"file"`
	Calls  []string `json:"calls"` // bare identifiers called; qualified calls as pkg.F
	Source string   `json:"-"`
}

// Iface is an interface type with its method names.
type Iface struct {
	Name    string
	File    string
	Methods []string
	Source  string
}

// Type is a named non-interface type with its method set (by name).
type Type struct {
	Name    string
	File    string
	Methods []string
	Sigs    []string // one line per method, for showing to a model
}

// Index is what research questions are built from.
type Index struct {
	Funcs  []Func
	Ifaces []Iface
	Types  []Type
}

// Skips counts units or files left out, by reason.
type Skips map[string]int

// Add counts one skip.
func (s Skips) Add(reason string) { s[reason]++ }

// String lists the reasons in a stable order.
func (s Skips) String() string {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s: %d", k, s[k]))
	}
	return strings.Join(parts, ", ")
}

// Adapter is one language.
type Adapter interface {
	// Name is the config value that selects this adapter ("go", "node").
	Name() string
	// Fence is the code-fence language used in prompts.
	Fence() string
	// Units lists candidate units in the repository at dir, and what was
	// skipped and why.
	Units(dir string) ([]Unit, Skips, error)
	// Stub returns src with u's body replaced by one that compiles (or
	// loads) but does nothing useful: zero values out.
	Stub(src []byte, u Unit) ([]byte, error)
	// Blank returns src with u's body replaced by a marker comment, for
	// showing to a model.
	Blank(src []byte, u Unit) ([]byte, error)
	// Func returns the source of u's whole declaration in src.
	Func(src []byte, u Unit) (string, error)
	// Mutants lists one-token edits inside u's body.
	Mutants(src []byte, u Unit) ([]Mutant, error)
	// Splice puts the function in code (a model's reply, already pulled out
	// of its prose) in place of u in src.
	Splice(src []byte, u Unit, code string) ([]byte, error)
	// Test says how to run u's tests in ws.
	Test(u Unit, ws Workspace) (TestCmd, error)
	// LoadFailed reports whether a failed test run failed because the code
	// did not compile or load, rather than because a test failed.
	LoadFailed(output []byte) bool
	// Index builds the structure index of the repository at dir.
	Index(dir string) (Index, error)
	// UsesCache reports whether test runs need a build cache directory.
	UsesCache() bool
}

// LineCount counts the lines in s.
func LineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}
