package translate

import (
	"bytes"
	"errors"
)

// Event is one server-sent event. A comment line (": keep-alive") is
// reported as an event with Comment set and nothing else.
type Event struct {
	Name    string // the event: field, if any
	Data    []byte // data: lines joined with "\n"
	Comment bool
}

// DefaultMaxEvent is the largest event a Parser accepts.
const DefaultMaxEvent = 16 << 20

// ErrEventTooLarge is set on a Parser that met an event over its limit.
var ErrEventTooLarge = errors.New("server-sent event larger than the limit")

// Parser splits a byte stream into server-sent events. It is fed arbitrary
// slices, so an event may arrive split anywhere. Lines may end in "\n" or
// "\r\n".
type Parser struct {
	Max  int // zero means DefaultMaxEvent
	Err  error
	line []byte
	ev   Event
	size int
	any  bool // the pending event has a field
}

// Feed takes the next bytes and returns the events they complete.
func (p *Parser) Feed(b []byte) []Event {
	if p.Err != nil {
		return nil
	}
	limit := p.Max
	if limit <= 0 {
		limit = DefaultMaxEvent
	}
	var out []Event
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if p.size+len(p.line)+len(chunk) > limit {
			p.Err = ErrEventTooLarge
			return out
		}
		p.line = append(p.line, chunk...)
		if i < 0 {
			break
		}
		b = b[i+1:]
		if ev, ok := p.handle(bytes.TrimSuffix(p.line, []byte("\r"))); ok {
			out = append(out, ev)
		}
		p.line = p.line[:0]
	}
	return out
}

// Close ends the stream and returns a last event that was not followed by a
// blank line, if any.
func (p *Parser) Close() []Event {
	if p.Err != nil {
		return nil
	}
	var out []Event
	if len(p.line) > 0 {
		if ev, ok := p.handle(bytes.TrimSuffix(p.line, []byte("\r"))); ok {
			out = append(out, ev)
		}
		p.line = p.line[:0]
	}
	if ev, ok := p.handle(nil); ok {
		out = append(out, ev)
	}
	return out
}

func (p *Parser) handle(line []byte) (Event, bool) {
	if len(line) == 0 {
		if !p.any {
			return Event{}, false
		}
		ev := p.ev
		p.ev, p.size, p.any = Event{}, 0, false
		return ev, true
	}
	if line[0] == ':' {
		return Event{Comment: true}, true
	}
	name, value, _ := bytes.Cut(line, []byte(":"))
	value = bytes.TrimPrefix(value, []byte(" "))
	switch string(name) {
	case "event":
		p.ev.Name = string(value)
		p.any = true
	case "data":
		if p.ev.Data != nil {
			p.ev.Data = append(p.ev.Data, '\n')
		} else {
			p.ev.Data = []byte{}
		}
		p.ev.Data = append(p.ev.Data, value...)
		p.size += len(value) + 1
		p.any = true
	}
	// id: and retry: are not needed here and are ignored.
	return Event{}, false
}

// frame writes one event in wire form.
func frame(name string, data []byte) []byte {
	var b bytes.Buffer
	if name != "" {
		b.WriteString("event: ")
		b.WriteString(name)
		b.WriteByte('\n')
	}
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return b.Bytes()
}
