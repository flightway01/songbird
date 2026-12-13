package hints

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// The walkers below read JSON that json.Valid has already accepted (the
// gateway checks every body), so they only find boundaries and never
// report errors. They never allocate for values they skip.

type scan struct {
	b []byte
	i int
}

func (s *scan) space() {
	for s.i < len(s.b) && (s.b[s.i] == ' ' || s.b[s.i] == '\t' || s.b[s.i] == '\n' || s.b[s.i] == '\r') {
		s.i++
	}
}

func (s *scan) eat(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

// skipString moves past a string, jumping from quote to quote: a quote
// preceded by an odd run of backslashes is escaped.
func (s *scan) skipString() {
	s.i++
	for {
		j := bytes.IndexByte(s.b[s.i:], '"')
		if j < 0 {
			s.i = len(s.b)
			return
		}
		q := s.i + j
		n := 0
		for k := q - 1; k >= s.i && s.b[k] == '\\'; k-- {
			n++
		}
		s.i = q + 1
		if n%2 == 0 {
			return
		}
	}
}

func (s *scan) skipValue() {
	if s.i >= len(s.b) {
		return
	}
	switch s.b[s.i] {
	case '"':
		s.skipString()
	case '{', '[':
		depth := 0
		for s.i < len(s.b) {
			switch s.b[s.i] {
			case '"':
				s.skipString()
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					s.i++
					return
				}
			}
			s.i++
		}
	default:
		for s.i < len(s.b) {
			switch s.b[s.i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return
			}
			s.i++
		}
	}
}

// eachElement calls f with each element of a JSON array until f returns
// false. Anything that is not an array calls nothing.
func eachElement(raw []byte, f func(v []byte) bool) {
	s := scan{b: raw}
	s.space()
	if !s.eat('[') {
		return
	}
	for {
		s.space()
		if s.i >= len(s.b) || s.b[s.i] == ']' {
			return
		}
		start := s.i
		s.skipValue()
		if !f(raw[start:s.i]) {
			return
		}
		s.space()
		if !s.eat(',') {
			return
		}
	}
}

// eachMember calls f with each key and value of a JSON object until f
// returns false.
func eachMember(raw []byte, f func(key string, v []byte) bool) {
	s := scan{b: raw}
	s.space()
	if !s.eat('{') {
		return
	}
	for {
		s.space()
		if s.i >= len(s.b) || s.b[s.i] != '"' {
			return
		}
		ks := s.i
		s.skipString()
		key := keyString(raw[ks:s.i])
		s.space()
		s.eat(':')
		s.space()
		vs := s.i
		s.skipValue()
		if !f(key, raw[vs:s.i]) {
			return
		}
		s.space()
		if !s.eat(',') {
			return
		}
	}
}

// member returns the value of key in a JSON object, or nil.
func member(raw []byte, key string) []byte {
	var out []byte
	eachMember(raw, func(k string, v []byte) bool {
		if k == key {
			out = v
			return false
		}
		return true
	})
	return out
}

// keyString decodes a quoted key; plain keys need no allocation beyond
// the string itself.
func keyString(q []byte) string {
	if len(q) < 2 {
		return ""
	}
	inner := q[1 : len(q)-1]
	for _, c := range inner {
		if c == '\\' {
			var k string
			json.Unmarshal(q, &k)
			return k
		}
	}
	return string(inner)
}

// stringPrefix decodes at most max bytes of a JSON string value. Anything
// that is not a string gives "".
func stringPrefix(raw []byte, max int) string {
	if len(raw) < 2 || raw[0] != '"' || max <= 0 {
		return ""
	}
	return string(appendStringPrefix(make([]byte, 0, min(max, len(raw))), raw, max))
}

// appendStringPrefix appends at most max bytes of a JSON string value to out.
func appendStringPrefix(out, raw []byte, max int) []byte {
	if len(raw) < 2 || raw[0] != '"' || max <= 0 {
		return out
	}
	max += len(out)
	end := len(raw) - 1
	for i := 1; i < end && len(out) < max; {
		// Copy the run up to the next escape in one go.
		j := bytes.IndexByte(raw[i:end], '\\')
		if j != 0 {
			if j < 0 {
				j = end - i
			}
			j = min(j, max-len(out))
			out = append(out, raw[i:i+j]...)
			i += j
			continue
		}
		if i+1 >= len(raw)-1 {
			break
		}
		switch e := raw[i+1]; e {
		case 'n':
			out = append(out, '\n')
		case 't':
			out = append(out, '\t')
		case 'r':
			out = append(out, '\r')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'u':
			r, n := unicodeEscape(raw[i:])
			out = utf8.AppendRune(out, r)
			i += n
			continue
		default: // '"', '\\', '/'
			out = append(out, e)
		}
		i += 2
	}
	if len(out) > max {
		out = out[:max]
	}
	return out
}

// unicodeEscape decodes \uXXXX (and a following low surrogate) at the
// start of b, returning the rune and how many bytes it used.
func unicodeEscape(b []byte) (rune, int) {
	hex := func(b []byte) (rune, bool) {
		if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(b[2:6]), 16, 32)
		return rune(v), err == nil
	}
	r, ok := hex(b)
	if !ok {
		return utf8.RuneError, 2
	}
	if utf16.IsSurrogate(r) {
		if r2, ok := hex(b[6:]); ok {
			if d := utf16.DecodeRune(r, r2); d != utf8.RuneError {
				return d, 12
			}
		}
		return utf8.RuneError, 6
	}
	return r, 6
}
