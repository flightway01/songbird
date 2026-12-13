package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrBadBody means the request body cannot be relayed: not a JSON object, no
// top-level string "model", or a top-level key given twice.
var ErrBadBody = errors.New("bad request body")

// Body is a client request body located just enough to change the model.
// Nothing but the top-level "model" and "stream" values is looked at.
type Body struct {
	raw        []byte
	modelStart int // byte offsets of the model value, quotes included
	modelEnd   int
	// Model is the decoded top-level "model" value.
	Model string
	// Stream is true when the top-level "stream" value is the literal true.
	Stream bool
	// hints holds the byte ranges of the top-level values that routing
	// hints read (see Field); [0,0) when absent.
	hints [len(HintFields)][2]int
}

// HintFields are the top-level fields whose raw values Field returns.
var HintFields = [...]string{"system", "messages", "tools", "metadata", "prompt_cache_key", "user"}

// Field returns the raw JSON value of a top-level field named in
// HintFields, or nil when it is absent. The bytes are the body's own and
// must not be modified.
func (b *Body) Field(name string) []byte {
	for i, f := range HintFields {
		if f == name {
			r := b.hints[i]
			if r[1] > r[0] {
				return b.raw[r[0]:r[1]]
			}
			return nil
		}
	}
	return nil
}

// ParseBody checks the body is one JSON object and finds its top-level
// "model" (required, a string) and "stream" (optional) values.
func ParseBody(raw []byte) (*Body, error) {
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%w: not valid JSON", ErrBadBody)
	}
	s := scanner{b: raw}
	s.space()
	if !s.eat('{') {
		return nil, fmt.Errorf("%w: must be a JSON object", ErrBadBody)
	}
	body := &Body{raw: raw, modelStart: -1}
	seenStream := false
	s.space()
	if s.eat('}') {
		return nil, fmt.Errorf("%w: no top-level \"model\"", ErrBadBody)
	}
	for {
		s.space()
		kStart := s.i
		s.skipString()
		var key string
		if err := json.Unmarshal(raw[kStart:s.i], &key); err != nil {
			return nil, fmt.Errorf("%w: bad key", ErrBadBody)
		}
		s.space()
		s.eat(':')
		s.space()
		vStart := s.i
		s.skipValue()
		vEnd := s.i
		switch key {
		case "model":
			if body.modelStart >= 0 {
				return nil, fmt.Errorf("%w: \"model\" appears twice", ErrBadBody)
			}
			if err := json.Unmarshal(raw[vStart:vEnd], &body.Model); err != nil || raw[vStart] != '"' {
				return nil, fmt.Errorf("%w: \"model\" must be a string", ErrBadBody)
			}
			body.modelStart, body.modelEnd = vStart, vEnd
		case "stream":
			if seenStream {
				return nil, fmt.Errorf("%w: \"stream\" appears twice", ErrBadBody)
			}
			seenStream = true
			body.Stream = string(raw[vStart:vEnd]) == "true"
		default:
			for i, f := range HintFields {
				if key == f {
					body.hints[i] = [2]int{vStart, vEnd}
				}
			}
		}
		s.space()
		if s.eat(',') {
			continue
		}
		break // json.Valid guarantees the closing brace
	}
	if body.modelStart < 0 {
		return nil, fmt.Errorf("%w: no top-level \"model\"", ErrBadBody)
	}
	return body, nil
}

// Raw returns the body exactly as the client sent it. It must not be
// modified.
func (b *Body) Raw() []byte { return b.raw }

// WithModel returns the body with only the model value replaced. Every
// other byte is the client's.
func (b *Body) WithModel(model string) []byte {
	var enc bytes.Buffer
	e := json.NewEncoder(&enc)
	e.SetEscapeHTML(false)
	e.Encode(model) // a string always encodes
	v := bytes.TrimSuffix(enc.Bytes(), []byte("\n"))
	out := make([]byte, 0, len(b.raw)-(b.modelEnd-b.modelStart)+len(v))
	out = append(out, b.raw[:b.modelStart]...)
	out = append(out, v...)
	return append(out, b.raw[b.modelEnd:]...)
}

// scanner walks JSON that json.Valid has already accepted, so it only
// needs to find boundaries, not report errors.
type scanner struct {
	b []byte
	i int
}

func (s *scanner) space() {
	for s.i < len(s.b) && (s.b[s.i] == ' ' || s.b[s.i] == '\t' || s.b[s.i] == '\n' || s.b[s.i] == '\r') {
		s.i++
	}
}

func (s *scanner) eat(c byte) bool {
	if s.i < len(s.b) && s.b[s.i] == c {
		s.i++
		return true
	}
	return false
}

func (s *scanner) skipString() {
	s.i++ // opening quote
	for s.i < len(s.b) {
		switch s.b[s.i] {
		case '\\':
			s.i += 2
		case '"':
			s.i++
			return
		default:
			s.i++
		}
	}
}

func (s *scanner) skipValue() {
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
	default: // number, true, false, null
		for s.i < len(s.b) {
			switch s.b[s.i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return
			}
			s.i++
		}
	}
}
