package node

import (
	"errors"
	"fmt"
	"strings"
)

// A deliberately small JavaScript tokenizer: enough to find where strings,
// template literals, comments and regular expressions start and end, so
// braces and operators are only ever seen in code. Anything it is unsure of
// is an error, and the caller skips the file.

type kind byte

const (
	kIdent  kind = 'i'
	kNumber kind = 'n'
	kString kind = 's'
	kTmpl   kind = 't' // a piece of a template literal
	kRegex  kind = 'r'
	kPunct  kind = 'p'
)

type tok struct {
	k     kind
	s, e  int // byte offsets
	depth int // bracket depth before this token
}

func (t tok) text(src string) string { return src[t.s:t.e] }

var puncts = []string{
	">>>=", "...", "===", "!==", "**=", "<<=", ">>=", ">>>", "&&=", "||=", "??=",
	"=>", "==", "!=", "<=", ">=", "&&", "||", "??", "?.", "++", "--", "+=", "-=", "*=", "/=", "%=",
	"&=", "|=", "^=", "**", "<<", ">>",
}

var regexAfterWord = map[string]bool{
	"return": true, "typeof": true, "instanceof": true, "in": true, "of": true, "new": true, "delete": true,
	"void": true, "throw": true, "case": true, "do": true, "else": true, "yield": true, "await": true,
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || c == '#' || c >= 0x80 || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

func isIdentPart(c byte) bool { return isIdentStart(c) || (c >= '0' && c <= '9') }

var errUnsafe = errors.New("unsafe to parse")

func unsafe(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errUnsafe, fmt.Sprintf(format, args...))
}

// scan tokenizes src.
func scan(src string) ([]tok, error) {
	var toks []tok
	// stack of open brackets; 'T' marks a ${ inside a template literal.
	var stack []byte
	i := 0
	if strings.HasPrefix(src, "#!") {
		for i < len(src) && src[i] != '\n' {
			i++
		}
	}
	// A / starts a regular expression unless the token before it ends an
	// operand.
	regexOK := func() bool {
		if len(toks) == 0 {
			return true
		}
		t := toks[len(toks)-1]
		switch t.k {
		case kPunct:
			x := t.text(src)
			return x != ")" && x != "]" && x != "}"
		case kIdent:
			return regexAfterWord[t.text(src)]
		default:
			return false
		}
	}
	emit := func(k kind, s, e int) { toks = append(toks, tok{k: k, s: s, e: e, depth: len(stack)}) }
	// template scans template text from i (just after ` or the } closing a
	// ${) to the closing ` or the next ${.
	template := func() error {
		s := i
		for i < len(src) {
			switch src[i] {
			case '\\':
				i += 2
				continue
			case '`':
				i++
				emit(kTmpl, s, i)
				return nil
			case '$':
				if i+1 < len(src) && src[i+1] == '{' {
					i += 2
					emit(kTmpl, s, i)
					stack = append(stack, 'T')
					return nil
				}
			}
			i++
		}
		return unsafe("unterminated template literal")
	}
	for i < len(src) {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			end := strings.Index(src[i+2:], "*/")
			if end < 0 {
				return nil, unsafe("unterminated comment")
			}
			i += end + 4
		case c == '\'' || c == '"':
			s := i
			i++
			for {
				if i >= len(src) || src[i] == '\n' {
					return nil, unsafe("unterminated string")
				}
				if src[i] == '\\' {
					i += 2
					continue
				}
				if src[i] == c {
					i++
					break
				}
				i++
			}
			emit(kString, s, i)
		case c == '`':
			i++
			if err := template(); err != nil {
				return nil, err
			}
		case c == '/' && regexOK():
			s := i
			i++
			class := false
			for {
				if i >= len(src) || src[i] == '\n' {
					return nil, unsafe("unterminated regular expression")
				}
				ch := src[i]
				if ch == '\\' {
					i += 2
					continue
				}
				if ch == '[' {
					class = true
				} else if ch == ']' {
					class = false
				} else if ch == '/' && !class {
					i++
					break
				}
				i++
			}
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			emit(kRegex, s, i)
		case c >= '0' && c <= '9' || (c == '.' && i+1 < len(src) && src[i+1] >= '0' && src[i+1] <= '9'):
			s := i
			for i < len(src) && (isIdentPart(src[i]) || src[i] == '.') {
				i++
			}
			emit(kNumber, s, i)
		case isIdentStart(c):
			s := i
			for i < len(src) && isIdentPart(src[i]) {
				i++
			}
			emit(kIdent, s, i)
		case c == '(' || c == '[' || c == '{':
			emit(kPunct, i, i+1)
			stack = append(stack, c)
			i++
		case c == ')' || c == ']' || c == '}':
			if len(stack) == 0 {
				return nil, unsafe("unbalanced %q", c)
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top == 'T' && c == '}' {
				i++
				if err := template(); err != nil {
					return nil, err
				}
				continue
			}
			if map[byte]byte{')': '(', ']': '[', '}': '{'}[c] != top {
				return nil, unsafe("mismatched %q", c)
			}
			emit(kPunct, i, i+1)
			i++
		default:
			n := 1
			for _, p := range puncts {
				if strings.HasPrefix(src[i:], p) {
					n = len(p)
					break
				}
			}
			emit(kPunct, i, i+n)
			i += n
		}
	}
	if len(stack) > 0 {
		return nil, unsafe("unclosed brackets at end of file")
	}
	return toks, nil
}

// decl is one top-level function found by findDecls.
type decl struct {
	name      string
	exported  bool
	start     int // first byte of the declaration, after any export/default
	bodyOpen  int // offset of {
	bodyClose int // offset of }
	end       int // just past }
	docStart  int
	bodyTok   [2]int // token indexes of { and }
}

// findDecls finds top-level function declarations and function-valued
// const/let/var bindings with a block body. skip counts what it passed over.
// strict demands the closing brace sit at column 0, which is how the file's
// own formatting confirms the tokenizer's reading.
func findDecls(src string, toks []tok, strict bool, skip func(string)) []decl {
	var out []decl
	match := func(open int) int {
		d := toks[open].depth
		for j := open + 1; j < len(toks); j++ {
			if toks[j].depth == d && toks[j].k == kPunct && (toks[j].text(src) == "}" || toks[j].text(src) == ")" || toks[j].text(src) == "]") {
				return j
			}
		}
		return -1
	}
	is := func(j int, s string) bool { return j < len(toks) && toks[j].text(src) == s && toks[j].k != kString }
	stmtStart := func(j int) bool {
		if j == 0 {
			return true
		}
		// Code without semicolons ends a statement with anything; only an
		// operator before the keyword makes it part of an expression.
		t := toks[j-1]
		if t.k != kPunct {
			w := t.text(src)
			// After export, default or async the statement began earlier.
			return !(t.k == kIdent && (w == "new" || w == "export" || w == "default" || w == "async" || regexAfterWord[w]))
		}
		p := t.text(src)
		return p == ";" || p == "}" || p == "{" || p == ")" || p == "]"
	}
	for i := 0; i < len(toks); i++ {
		if toks[i].depth != 0 || !stmtStart(i) {
			continue
		}
		j := i
		exported := false
		if is(j, "export") {
			exported = true
			j++
			if is(j, "default") {
				j++
			}
		}
		start := j
		var name string
		var open int
		switch {
		case is(j, "async") && is(j+1, "function"), is(j, "function"):
			if is(j, "async") {
				j++
			}
			j++
			if is(j, "*") {
				skip("generator function")
				continue
			}
			if j >= len(toks) || toks[j].k != kIdent || !is(j+1, "(") {
				continue
			}
			name = toks[j].text(src)
			cl := match(j + 1)
			if cl < 0 || !is(cl+1, "{") {
				continue
			}
			open = cl + 1
		case is(j, "const"), is(j, "let"), is(j, "var"):
			j++
			if j >= len(toks) || toks[j].k != kIdent || !is(j+1, "=") {
				continue
			}
			name = toks[j].text(src)
			j += 2
			if is(j, "async") {
				j++
			}
			switch {
			case is(j, "function"):
				j++
				if is(j, "*") {
					skip("generator function")
					continue
				}
				if j < len(toks) && toks[j].k == kIdent {
					j++
				}
				if !is(j, "(") {
					continue
				}
				cl := match(j)
				if cl < 0 || !is(cl+1, "{") {
					continue
				}
				open = cl + 1
			case is(j, "("):
				cl := match(j)
				if cl < 0 || !is(cl+1, "=>") {
					continue
				}
				if !is(cl+2, "{") {
					skip("arrow function without a block body")
					continue
				}
				open = cl + 2
			case j < len(toks) && toks[j].k == kIdent && is(j+1, "=>"):
				if !is(j+2, "{") {
					skip("arrow function without a block body")
					continue
				}
				open = j + 2
			default:
				continue
			}
		default:
			continue
		}
		cl := match(open)
		if cl < 0 {
			skip("unbalanced body")
			continue
		}
		if is(cl+1, ",") {
			skip("several bindings in one statement")
			i = cl
			continue
		}
		closeOff := toks[cl].s
		if strict && closeOff > 0 && src[closeOff-1] != '\n' {
			skip("closing brace not at column 0")
			i = cl
			continue
		}
		out = append(out, decl{
			name: name, exported: exported, start: toks[start].s,
			bodyOpen: toks[open].s, bodyClose: closeOff, end: closeOff + 1,
			docStart: docStart(src, toks[i].s), bodyTok: [2]int{open, cl},
		})
		i = cl
	}
	return out
}

// docStart walks back over comment lines directly above offset s.
func docStart(src string, s int) int {
	start := s
	for {
		lineStart := strings.LastIndex(src[:start], "\n")
		if lineStart < 0 {
			return start
		}
		prevStart := strings.LastIndex(src[:lineStart], "\n") + 1
		line := strings.TrimSpace(src[prevStart:lineStart])
		if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "/*") || strings.HasPrefix(line, "*") {
			start = prevStart
			continue
		}
		return start
	}
}
