// Package translate converts requests, responses, errors and event streams
// between the OpenAI-style chat completions protocol and the Anthropic-style
// Messages protocol.
//
// Everything here is pure: functions take bytes and return bytes, and the two
// stream translators are small state machines fed one event at a time. There
// is no I/O and no global state, so the gateway decides what to send where and
// this package only decides what the bytes say.
//
// Three outcomes are possible for each part of a request:
//
//   - translated: it has a faithful equivalent on the other side;
//   - adjusted: it has none but leaving it out keeps the request's meaning
//     close enough to serve, so it is dropped and its name is listed;
//   - refused: leaving it out would change the answer in a way the client
//     cannot see, so the request is refused with a *Refusal naming the field.
//
// Nothing is dropped without being listed.
package translate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Options are the per-backend settings that shape a translated request.
type Options struct {
	// DefaultMaxTokens is sent to an Anthropic-style backend when the
	// OpenAI-style client set no output limit; that protocol requires one.
	DefaultMaxTokens int64
	// KeepSampling sends temperature and top_p to an Anthropic-style backend.
	// When false they are dropped and listed, because current API versions
	// reject them.
	KeepSampling bool
	// MaxTokensField names the output-limit field toward an OpenAI-style
	// backend: "max_tokens" (default) or "max_completion_tokens".
	MaxTokensField string
	// StreamUsage asks an OpenAI-style backend for a final usage chunk on a
	// streamed request (stream_options.include_usage).
	StreamUsage bool
	// DropEffort drops (and lists) the effort setting instead of sending it
	// as reasoning_effort, for OpenAI-style servers that reject it on models
	// without reasoning.
	DropEffort bool
}

// Request is a translated request body and what the translation learned.
type Request struct {
	Body []byte
	// Stream is true when the client asked for a stream.
	Stream bool
	// IncludeUsage is true when an OpenAI-style client asked for a final
	// usage chunk in its stream.
	IncludeUsage bool
	// Adjusted names every request field that was dropped, sorted.
	Adjusted []string
}

// Refusal means the request cannot be translated faithfully. It becomes a 400
// in the client's protocol, before any backend is contacted.
type Refusal struct {
	Field  string // where, in the client's own field names
	Reason string
}

func (r *Refusal) Error() string { return fmt.Sprintf("%s: %s", r.Field, r.Reason) }

func refuse(field, format string, args ...any) error {
	return &Refusal{Field: field, Reason: fmt.Sprintf(format, args...)}
}

// IsRefusal reports whether err is a *Refusal and returns it.
func IsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}

// Usage is token usage as the backend reported it. Nil means not reported.
type Usage struct {
	In         *int64 // uncached input on Anthropic; prompt tokens on OpenAI
	Out        *int64
	CacheRead  *int64
	CacheWrite *int64
}

// adjusted is a set of dropped field names.
type adjusted map[string]bool

// add notes a dropped part. Only names from Vocabulary are kept; anything
// else becomes UnknownBlock (a content block type) or UnknownField, so no
// client or backend text reaches a header or the route record this way.
func (a adjusted) add(name string) {
	switch {
	case Vocabulary[name]:
		a[name] = true
	case strings.HasPrefix(name, "content."):
		a[UnknownBlock] = true
	default:
		a[UnknownField] = true
	}
}

// Names recorded for dropped parts outside the vocabulary.
const (
	UnknownField = "unknown_field"
	UnknownBlock = "unknown_block"
)

// Vocabulary is every name an adjusted list may carry: fields of the two
// protocols the gateway knows it drops. It is fixed at build time.
var Vocabulary = func() map[string]bool {
	m := map[string]bool{UnknownField: true, UnknownBlock: true}
	for _, n := range []string{
		// OpenAI-style requests
		"temperature", "top_p", "seed", "frequency_penalty", "presence_penalty", "logit_bias", "store",
		"metadata", "service_tier", "prediction", "parallel_tool_calls", "reasoning_effort", "verbosity",
		"prompt_cache_key", "prompt_cache_retention", "safety_identifier", "user", "functions", "function_call",
		"messages.name", "messages.reasoning_content", "messages.reasoning", "image_url.detail",
		// Anthropic-style requests
		"top_k", "thinking", "cache_control", "citations", "inference_geo", "speed", "context_management",
		"output_config.effort", "output_config.task_budget", "anthropic_beta",
		"tools.cache_control", "tools.eager_input_streaming", "tools.defer_loading", "tools.input_examples",
		"tools.allowed_callers", "tools.strict",
		// answers
		"reasoning", "content.server_tool_use", "content.web_search_tool_result", "content.web_fetch_tool_result",
		"content.code_execution_tool_result", "content.mcp_tool_use", "content.mcp_tool_result",
		"content.container_upload", "content.document",
	} {
		m[n] = true
	}
	return m
}()

func (a adjusted) list() []string {
	if len(a) == 0 {
		return nil
	}
	out := make([]string, 0, len(a))
	for k := range a {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// MergeAdjusted joins adjustment lists into one sorted list without repeats.
func MergeAdjusted(lists ...[]string) []string {
	a := adjusted{}
	for _, l := range lists {
		for _, n := range l {
			a.add(n)
		}
	}
	return a.list()
}

// decodeObject decodes one JSON object, keeping numbers exact.
func decodeObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("not valid JSON")
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("must be a JSON object")
	}
	return m, nil
}

func marshal(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		// Only values built here are encoded; they always marshal.
		panic(err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func asString(v any) (string, bool) { s, ok := v.(string); return s, ok }
func asArray(v any) ([]any, bool)   { a, ok := v.([]any); return a, ok }
func asObject(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

// asBool reads a JSON boolean; null counts as absent.
func asBool(v any) (bool, bool) { b, ok := v.(bool); return b, ok }

// asInt reads a non-negative whole JSON number.
func asInt(v any) (int64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil && i >= 0
}

func intPtr(v any) *int64 {
	if i, ok := asInt(v); ok {
		return &i
	}
	return nil
}

func addInt(a, b *int64) *int64 {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	s := *a + *b
	return &s
}

func num(i int64) json.Number { return json.Number(fmt.Sprint(i)) }

// path joins field path parts: path("messages", 2, "content") is
// "messages[2].content".
func path(parts ...any) string {
	var b strings.Builder
	for _, p := range parts {
		switch v := p.(type) {
		case int:
			fmt.Fprintf(&b, "[%d]", v)
		case string:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(v)
		}
	}
	return b.String()
}

// textOf reads content that must be plain text: a string, or an array of text
// parts ({"type":"text","text":...}). field names it in errors.
func textOf(v any, field string) (string, error) {
	switch c := v.(type) {
	case nil:
		return "", nil
	case string:
		return c, nil
	case []any:
		var b strings.Builder
		for i, p := range c {
			po, ok := asObject(p)
			if !ok {
				return "", refuse(path(field, i), "must be a content part object")
			}
			if t, _ := asString(po["type"]); t != "text" {
				return "", refuse(path(field, i, "type"), "only text is accepted here, got %q", t)
			}
			s, ok := asString(po["text"])
			if !ok {
				return "", refuse(path(field, i, "text"), "must be a string")
			}
			b.WriteString(s)
		}
		return b.String(), nil
	}
	return "", refuse(field, "must be a string or an array of text parts")
}

// ToolErrorPrefix marks a tool result that the Anthropic-style client flagged
// as an error, on its way to an OpenAI-style backend, which has no such flag.
// A tool message that starts with it comes back with the flag set.
const ToolErrorPrefix = "[tool error] "
