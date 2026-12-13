package backend

import (
	"bytes"
	"encoding/json"
)

// Usage is what a backend reported about tokens. Nil means not reported.
type Usage struct {
	In         *int64
	Out        *int64
	CacheRead  *int64
	CacheWrite *int64
}

// usageFields covers both protocols: OpenAI prompt/completion tokens,
// Anthropic input/output tokens.
type usageFields struct {
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	CacheRead        *int64 `json:"cache_read_input_tokens"`
	CacheCreation    *int64 `json:"cache_creation_input_tokens"`
	PromptDetails    *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *Usage) merge(f *usageFields) {
	if f == nil {
		return
	}
	if v := first(f.PromptTokens, f.InputTokens); v != nil {
		u.In = v
	}
	if v := first(f.CompletionTokens, f.OutputTokens); v != nil {
		u.Out = v
	}
	var cached *int64
	if f.PromptDetails != nil {
		cached = f.PromptDetails.CachedTokens
	}
	if v := first(f.CacheRead, cached); v != nil {
		u.CacheRead = v
	}
	if f.CacheCreation != nil {
		u.CacheWrite = f.CacheCreation
	}
}

func first(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

// usageCarrier is the part of a response or event that may hold usage:
// top-level usage (OpenAI responses and chunks, Anthropic message and
// message_delta), message.usage (Anthropic message_start), or top-level
// input_tokens (Anthropic count_tokens).
type usageCarrier struct {
	Usage       *usageFields `json:"usage"`
	InputTokens *int64       `json:"input_tokens"`
	Message     *struct {
		Usage *usageFields `json:"usage"`
	} `json:"message"`
}

func (u *Usage) scan(doc []byte) {
	if !bytes.Contains(doc, []byte(`"usage"`)) && !bytes.Contains(doc, []byte(`"input_tokens"`)) {
		return
	}
	var c usageCarrier
	if json.Unmarshal(doc, &c) != nil {
		return
	}
	if c.Message != nil {
		u.merge(c.Message.Usage)
	}
	u.merge(c.Usage)
	if c.InputTokens != nil && u.In == nil {
		u.In = c.InputTokens
	}
}

// UsageFromBody reads token usage from a complete JSON response.
func UsageFromBody(body []byte) Usage {
	var u Usage
	u.scan(body)
	return u
}

// maxSniffLine is the longest server-sent-event line the sniffer keeps.
// Longer lines are skipped whole; the relay itself is not affected.
const maxSniffLine = 64 << 10

// StreamSniffer watches a copy of a server-sent-event stream for usage.
// It is fed the bytes after they have been written to the client, so it can
// never delay, reorder or change them.
type StreamSniffer struct {
	Usage
	line     []byte
	skipping bool
}

// Write takes the next bytes of the stream. It never fails.
func (s *StreamSniffer) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.add(p)
			break
		}
		s.add(p[:i])
		if !s.skipping {
			s.handle(s.line)
		}
		s.line, s.skipping = s.line[:0], false
		p = p[i+1:]
	}
	return n, nil
}

func (s *StreamSniffer) add(p []byte) {
	if s.skipping {
		return
	}
	if len(s.line)+len(p) > maxSniffLine {
		s.skipping, s.line = true, s.line[:0]
		return
	}
	s.line = append(s.line, p...)
}

func (s *StreamSniffer) handle(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
	if !ok {
		return
	}
	s.scan(bytes.TrimSpace(data))
}
