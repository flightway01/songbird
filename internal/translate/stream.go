package translate

import (
	"bytes"
	"fmt"
	"time"
)

// A StreamTranslator turns a backend's server-sent events into the client's
// stream format. Event is called for each backend event, Finish once when the
// backend stream ends; both return the bytes to write to the client, which
// may be none. After Finish, Failed reports whether the stream ended badly
// (a backend error event or an incomplete stream); the client has then been
// sent an error in its own protocol.
type StreamTranslator interface {
	Event(Event) []byte
	Finish() []byte
	Failed() bool
	Usage() Usage
	Adjusted() []string
}

// streamIncomplete is the message sent when a backend stream stops early.
const streamIncomplete = "the backend stream ended before the message was complete"

// badEvent is the message sent when a backend stream event is not a JSON
// object: the stream is broken, and a half answer must not look whole.
const badEvent = "the backend sent a stream event that is not valid JSON; the answer is incomplete"

// ToOpenAIStream translates an Anthropic-style Messages stream into
// OpenAI-style chat completion chunks ending in "data: [DONE]".
type ToOpenAIStream struct {
	// IncludeUsage adds the final usage chunk the client asked for.
	IncludeUsage bool
	// Created is the chunk timestamp; the stream start when zero.
	Created time.Time

	id, model string
	started   bool
	done      bool
	failed    bool
	tools     map[int64]int64 // Anthropic block index -> OpenAI tool call index
	usage     Usage
	adj       adjusted
}

// NewToOpenAIStream returns a translator for an OpenAI-style client.
func NewToOpenAIStream(includeUsage bool, now time.Time) *ToOpenAIStream {
	return &ToOpenAIStream{IncludeUsage: includeUsage, Created: now, tools: map[int64]int64{}, adj: adjusted{}}
}

func (s *ToOpenAIStream) chunk(delta map[string]any, finish any) []byte {
	return frame("", marshal(map[string]any{
		"id": s.id, "object": "chat.completion.chunk", "created": num(s.Created.Unix()), "model": s.model,
		"choices": []any{map[string]any{"index": num(0), "delta": delta, "finish_reason": finish, "logprobs": nil}},
	}))
}

func (s *ToOpenAIStream) fail(status int, msg string) []byte {
	s.failed, s.done = true, true
	typ, _ := openAIErrorType(status)
	return frame("", marshal(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": nil}}))
}

// Event implements StreamTranslator.
func (s *ToOpenAIStream) Event(ev Event) []byte {
	if s.done {
		return nil
	}
	if ev.Comment {
		return []byte(": keep-alive\n\n")
	}
	if len(bytes.TrimSpace(ev.Data)) == 0 {
		return nil // an event with no data carries nothing to translate
	}
	in, err := decodeObject(ev.Data)
	if err != nil {
		return s.fail(502, badEvent)
	}
	switch t, _ := asString(in["type"]); t {
	case "message_start":
		m, _ := asObject(in["message"])
		s.id, _ = asString(m["id"])
		s.model, _ = asString(m["model"])
		s.usage = anthropicUsage(m["usage"])
		s.started = true
		return s.chunk(map[string]any{"role": "assistant", "content": ""}, nil)
	case "content_block_start":
		idx, _ := asInt(in["index"])
		cb, _ := asObject(in["content_block"])
		switch bt, _ := asString(cb["type"]); bt {
		case "tool_use":
			n := int64(len(s.tools))
			s.tools[idx] = n
			id, _ := asString(cb["id"])
			name, _ := asString(cb["name"])
			return s.chunk(map[string]any{"tool_calls": []any{map[string]any{
				"index": num(n), "id": id, "type": "function",
				"function": map[string]any{"name": name, "arguments": ""},
			}}}, nil)
		case "text":
			if txt, _ := asString(cb["text"]); txt != "" {
				return s.chunk(map[string]any{"content": txt}, nil)
			}
		case "thinking", "redacted_thinking":
			s.adj.add("thinking")
		default:
			s.adj.add("content." + bt)
		}
	case "content_block_delta":
		idx, _ := asInt(in["index"])
		d, _ := asObject(in["delta"])
		switch dt, _ := asString(d["type"]); dt {
		case "text_delta":
			if txt, _ := asString(d["text"]); txt != "" {
				return s.chunk(map[string]any{"content": txt}, nil)
			}
		case "input_json_delta":
			n, ok := s.tools[idx]
			part, _ := asString(d["partial_json"])
			if ok && part != "" {
				return s.chunk(map[string]any{"tool_calls": []any{map[string]any{
					"index": num(n), "function": map[string]any{"arguments": part},
				}}}, nil)
			}
		}
	case "message_delta":
		d, _ := asObject(in["delta"])
		u := anthropicUsage(in["usage"])
		s.usage.Out = u.Out
		for _, p := range []struct{ dst, src **int64 }{{&s.usage.In, &u.In}, {&s.usage.CacheRead, &u.CacheRead}, {&s.usage.CacheWrite, &u.CacheWrite}} {
			if *p.src != nil {
				*p.dst = *p.src
			}
		}
		stop, _ := asString(d["stop_reason"])
		if stop != "" {
			return s.chunk(map[string]any{}, finishReason(stop))
		}
	case "message_stop":
		s.done = true
		var out []byte
		if s.IncludeUsage {
			out = append(out, frame("", marshal(map[string]any{
				"id": s.id, "object": "chat.completion.chunk", "created": num(s.Created.Unix()), "model": s.model,
				"choices": []any{}, "usage": openAIUsageFromAnthropic(s.usage),
			}))...)
		}
		return append(out, frame("", []byte("[DONE]"))...)
	case "error":
		e, _ := asObject(in["error"])
		msg, _ := asString(e["message"])
		return s.fail(statusForAnthropicType(e["type"]), msg)
	}
	// ping and anything newer carry nothing to translate.
	return nil
}

// statusForAnthropicType maps an Anthropic error type back to its status.
func statusForAnthropicType(v any) int {
	switch t, _ := asString(v); t {
	case "invalid_request_error":
		return 400
	case "rate_limit_error":
		return 429
	case "overloaded_error":
		return 529
	}
	return 500
}

// Finish implements StreamTranslator.
func (s *ToOpenAIStream) Finish() []byte {
	if s.done {
		return nil
	}
	return s.fail(502, streamIncomplete)
}

// Failed implements StreamTranslator.
func (s *ToOpenAIStream) Failed() bool { return s.failed }

// Usage implements StreamTranslator.
func (s *ToOpenAIStream) Usage() Usage { return s.usage }

// Adjusted implements StreamTranslator.
func (s *ToOpenAIStream) Adjusted() []string { return s.adj.list() }

// ToAnthropicStream translates an OpenAI-style chunk stream into an
// Anthropic-style Messages event stream: message_start, content blocks with
// start, deltas and stop, message_delta with the stop reason and usage, and
// message_stop. Every frame carries an event: line.
type ToAnthropicStream struct {
	// MaxToolBuffer bounds held tool-call arguments; DefaultMaxToolBuffer
	// when 0.
	MaxToolBuffer int

	started, done, failed bool
	id, model             string
	open                  int64 // index of the open content block, -1 when none
	openKind              string
	openTool              int64 // OpenAI tool index of the open block
	next                  int64
	tools                 map[int64]*toolState
	order                 []int64 // tool indexes in order of first appearance
	held                  int     // argument bytes held for calls not yet started
	finish                string
	usage                 Usage
	adj                   adjusted
}

type toolState struct {
	id, name string
	args     bytes.Buffer // arguments held until the block can start
	scan     jsonEnd      // whether the arguments so far are a complete value
	started  bool
	closed   bool
}

// DefaultMaxToolBuffer bounds the tool-call arguments a ToAnthropicStream
// holds while reordering interleaved parallel calls.
const DefaultMaxToolBuffer = 8 << 20

// jsonEnd follows a stream of JSON text just far enough to tell when a
// top-level object or array has closed. It keeps no text.
type jsonEnd struct {
	depth            int
	began, done, bad bool
	inStr, esc       bool
}

func (j *jsonEnd) feed(s string) {
	for i := 0; i < len(s) && !j.bad; i++ {
		c := s[i]
		if j.inStr {
			switch {
			case j.esc:
				j.esc = false
			case c == '\\':
				j.esc = true
			case c == '"':
				j.inStr = false
			}
			continue
		}
		switch c {
		case ' ', '\t', '\n', '\r':
		case '{', '[':
			if j.done {
				j.bad = true
			}
			j.began = true
			j.depth++
		case '}', ']':
			j.depth--
			if j.depth == 0 {
				j.done = true
			} else if j.depth < 0 {
				j.bad = true
			}
		case '"':
			j.inStr = true
		default:
			if !j.began {
				j.bad = true // not an object or array; never call it complete
			}
		}
	}
}

func (j *jsonEnd) complete() bool { return j.done && !j.bad && !j.inStr }

// NewToAnthropicStream returns a translator for an Anthropic-style client.
func NewToAnthropicStream() *ToAnthropicStream {
	return &ToAnthropicStream{open: -1, tools: map[int64]*toolState{}, adj: adjusted{}}
}

func event(name string, v map[string]any) []byte {
	v["type"] = name
	return frame(name, marshal(v))
}

func (s *ToAnthropicStream) start(id, model string) []byte {
	s.started = true
	if id == "" {
		id = "msg_songbird"
	}
	s.id, s.model = id, model
	return event("message_start", map[string]any{"message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": num(0), "output_tokens": num(0)},
	}})
}

func (s *ToAnthropicStream) closeBlock() []byte {
	if s.open < 0 {
		return nil
	}
	out := event("content_block_stop", map[string]any{"index": num(s.open)})
	if s.openKind == "tool" {
		s.tools[s.openTool].closed = true
	}
	s.open, s.openKind = -1, ""
	return out
}

func (s *ToAnthropicStream) openBlock(kind string, block map[string]any) []byte {
	out := s.closeBlock()
	s.open, s.openKind = s.next, kind
	s.next++
	return append(out, event("content_block_start", map[string]any{"index": num(s.open), "content_block": block})...)
}

func (s *ToAnthropicStream) fail(status int, msg string) []byte {
	s.failed, s.done = true, true
	return event("error", map[string]any{"error": map[string]any{"type": anthropicErrorType(status), "message": msg}})
}

// Event implements StreamTranslator.
func (s *ToAnthropicStream) Event(ev Event) []byte {
	if s.done {
		return nil
	}
	if ev.Comment {
		// A ping before message_start would break the event order.
		if !s.started {
			return nil
		}
		return event("ping", map[string]any{})
	}
	if bytes.Equal(bytes.TrimSpace(ev.Data), []byte("[DONE]")) {
		return s.complete()
	}
	if len(bytes.TrimSpace(ev.Data)) == 0 {
		return nil
	}
	in, err := decodeObject(ev.Data)
	if err != nil {
		return s.fail(502, badEvent)
	}
	if e := in["error"]; e != nil {
		msg, _ := errorMessage(ev.Data, 500)
		return s.fail(500, msg)
	}
	var out []byte
	if !s.started {
		id, _ := asString(in["id"])
		model, _ := asString(in["model"])
		out = s.start(id, model)
	}
	if in["usage"] != nil {
		s.usage = openAIUsage(in["usage"])
	}
	choices, _ := asArray(in["choices"])
	if len(choices) == 0 {
		return out
	}
	ch, _ := asObject(choices[0])
	d, _ := asObject(ch["delta"])
	for _, k := range []string{"reasoning", "reasoning_content"} {
		if r, _ := asString(d[k]); r != "" {
			s.adj.add("reasoning")
		}
	}
	text, _ := asString(d["content"])
	if text == "" {
		text, _ = asString(d["refusal"])
	}
	if text != "" {
		if s.openKind != "text" {
			out = append(out, s.openBlock("text", map[string]any{"type": "text", "text": ""})...)
		}
		out = append(out, event("content_block_delta", map[string]any{
			"index": num(s.open), "delta": map[string]any{"type": "text_delta", "text": text},
		})...)
	}
	calls, _ := asArray(d["tool_calls"])
	for i, c := range calls {
		b, failed := s.toolDelta(c, i)
		out = append(out, b...)
		if failed {
			return out
		}
	}
	if f, _ := asString(ch["finish_reason"]); f != "" {
		s.finish = f
	}
	return out
}

// toolDelta handles one tool call delta.
//
// An Anthropic-style client needs each tool call as one block: start, its
// argument deltas, stop. An OpenAI-style backend may interleave the
// arguments of parallel calls. So one call streams live at a time; a call
// that shows up while another is still open is held, and goes live once
// the open call's arguments form a complete JSON value (or at the end of
// the stream). Held arguments are bounded by MaxToolBuffer; going over is
// an error frame.
func (s *ToAnthropicStream) toolDelta(c any, pos int) ([]byte, bool) {
	co, _ := asObject(c)
	idx, ok := asInt(co["index"])
	if !ok {
		idx = int64(pos)
	}
	t := s.tools[idx]
	if t == nil {
		t = &toolState{}
		s.tools[idx] = t
		s.order = append(s.order, idx)
	}
	if id, _ := asString(co["id"]); id != "" && t.id == "" {
		t.id = id
	}
	fn, _ := asObject(co["function"])
	if name, _ := asString(fn["name"]); name != "" && t.name == "" {
		t.name = name
	}
	args, _ := asString(fn["arguments"])
	t.scan.feed(args)
	switch {
	case t.closed:
		if args != "" {
			return s.fail(502, "the backend sent more arguments for a tool call after its block had ended"), true
		}
		return nil, false
	case t.started:
		if args == "" {
			return s.advance(), false
		}
		return append(event("content_block_delta", map[string]any{
			"index": num(s.open), "delta": map[string]any{"type": "input_json_delta", "partial_json": args},
		}), s.advance()...), false
	}
	t.args.WriteString(args)
	s.held += len(args)
	if s.held > s.maxHeld() {
		return s.fail(502, fmt.Sprintf("the backend interleaved parallel tool calls beyond the %d-byte reorder buffer", s.maxHeld())), true
	}
	return s.advance(), false
}

func (s *ToAnthropicStream) maxHeld() int {
	if s.MaxToolBuffer > 0 {
		return s.MaxToolBuffer
	}
	return DefaultMaxToolBuffer
}

// advance starts held tool calls, in the order they first appeared, for as
// long as no tool call is open with incomplete arguments.
func (s *ToAnthropicStream) advance() []byte {
	var out []byte
	for {
		if s.openKind == "tool" && !s.tools[s.openTool].scan.complete() {
			return out
		}
		idx, t := s.nextHeld()
		if t == nil {
			return out
		}
		out = append(out, s.startTool(idx, t)...)
	}
}

// nextHeld returns the first tool call not yet started whose name is known.
func (s *ToAnthropicStream) nextHeld() (int64, *toolState) {
	for _, idx := range s.order {
		if t := s.tools[idx]; !t.started && t.name != "" {
			return idx, t
		}
	}
	return 0, nil
}

func (s *ToAnthropicStream) startTool(idx int64, t *toolState) []byte {
	if t.id == "" {
		t.id = syntheticToolID(int(idx))
	}
	t.started = true
	out := s.openBlock("tool", map[string]any{"type": "tool_use", "id": t.id, "name": t.name, "input": map[string]any{}})
	s.openTool = idx
	if t.args.Len() > 0 {
		out = append(out, event("content_block_delta", map[string]any{
			"index": num(s.open), "delta": map[string]any{"type": "input_json_delta", "partial_json": t.args.String()},
		})...)
		s.held -= t.args.Len()
		t.args = bytes.Buffer{}
	}
	return out
}

func (s *ToAnthropicStream) complete() []byte {
	var out []byte
	if !s.started {
		out = s.start("", "")
	}
	for _, t := range s.tools {
		if !t.started && t.name == "" {
			return append(out, s.fail(502, "the backend sent a tool call without a name")...)
		}
	}
	// Held calls go out now, each as a whole block, in order of appearance.
	for idx, t := s.nextHeld(); t != nil; idx, t = s.nextHeld() {
		out = append(out, s.startTool(idx, t)...)
	}
	out = append(out, s.closeBlock()...)
	stop := stopReason(s.finish)
	if len(s.tools) > 0 && (s.finish == "stop" || s.finish == "") {
		stop = "tool_use"
	}
	if stop == nil {
		stop = "end_turn"
	}
	out = append(out, event("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": anthropicUsageFromOpenAI(s.usage),
	})...)
	out = append(out, event("message_stop", map[string]any{})...)
	s.done = true
	return out
}

// Finish implements StreamTranslator. A stream that gave a finish reason but
// no "[DONE]" is complete; one that gave neither is not.
func (s *ToAnthropicStream) Finish() []byte {
	if s.done {
		return nil
	}
	if s.finish != "" {
		return s.complete()
	}
	return s.fail(502, streamIncomplete)
}

// Failed implements StreamTranslator.
func (s *ToAnthropicStream) Failed() bool { return s.failed }

// Usage implements StreamTranslator.
func (s *ToAnthropicStream) Usage() Usage { return s.usage }

// Adjusted implements StreamTranslator.
func (s *ToAnthropicStream) Adjusted() []string { return s.adj.list() }
