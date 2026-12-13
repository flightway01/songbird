package translate

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// Stop reasons, Anthropic to OpenAI. pause_turn only follows server-side
// tools, which are refused, so it is treated as an ordinary stop.
var stopToOpenAI = map[string]string{
	"end_turn":                      "stop",
	"stop_sequence":                 "stop",
	"pause_turn":                    "stop",
	"max_tokens":                    "length",
	"model_context_window_exceeded": "length",
	"tool_use":                      "tool_calls",
	"refusal":                       "content_filter",
}

// Stop reasons, OpenAI to Anthropic. OpenAI says only "stop" whether the
// model ended its turn or hit a stop sequence; end_turn is the honest choice.
var stopToAnthropic = map[string]string{
	"stop":           "end_turn",
	"length":         "max_tokens",
	"tool_calls":     "tool_use",
	"function_call":  "tool_use",
	"content_filter": "refusal",
}

func finishReason(anthropic string) any {
	if anthropic == "" {
		return nil
	}
	if r, ok := stopToOpenAI[anthropic]; ok {
		return r
	}
	return "stop"
}

func stopReason(openai string) any {
	if openai == "" {
		return nil
	}
	if r, ok := stopToAnthropic[openai]; ok {
		return r
	}
	return "end_turn"
}

// ErrBadResponse means a 2xx backend response could not be read as the
// protocol it claims to be.
var ErrBadResponse = errors.New("backend response is not in the expected format")

// anthropicUsage reads an Anthropic usage object.
func anthropicUsage(v any) Usage {
	u, _ := asObject(v)
	return Usage{
		In:         intPtr(u["input_tokens"]),
		Out:        intPtr(u["output_tokens"]),
		CacheRead:  intPtr(u["cache_read_input_tokens"]),
		CacheWrite: intPtr(u["cache_creation_input_tokens"]),
	}
}

// openAIUsageFromAnthropic builds an OpenAI usage object. OpenAI counts
// cached input inside prompt_tokens; Anthropic counts it separately.
func openAIUsageFromAnthropic(u Usage) map[string]any {
	prompt := addInt(addInt(u.In, u.CacheRead), u.CacheWrite)
	var p, c int64
	if prompt != nil {
		p = *prompt
	}
	if u.Out != nil {
		c = *u.Out
	}
	out := map[string]any{"prompt_tokens": num(p), "completion_tokens": num(c), "total_tokens": num(p + c)}
	if u.CacheRead != nil {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": num(*u.CacheRead)}
	}
	return out
}

// openAIUsage reads an OpenAI usage object.
func openAIUsage(v any) Usage {
	u, _ := asObject(v)
	det, _ := asObject(u["prompt_tokens_details"])
	return Usage{In: intPtr(u["prompt_tokens"]), Out: intPtr(u["completion_tokens"]), CacheRead: intPtr(det["cached_tokens"])}
}

// anthropicUsageFromOpenAI builds an Anthropic usage object, taking cached
// tokens out of the input count.
func anthropicUsageFromOpenAI(u Usage) map[string]any {
	var in, out, cached int64
	if u.In != nil {
		in = *u.In
	}
	if u.Out != nil {
		out = *u.Out
	}
	if u.CacheRead != nil {
		cached = min(*u.CacheRead, in)
	}
	return map[string]any{
		"input_tokens": num(in - cached), "output_tokens": num(out),
		"cache_read_input_tokens": num(cached), "cache_creation_input_tokens": num(0),
	}
}

// AnthropicResponseToOpenAI translates a complete Messages response into a
// chat completion. Reasoning blocks have no place in it and are dropped and
// listed.
func AnthropicResponseToOpenAI(data []byte, now time.Time) ([]byte, Usage, []string, error) {
	in, err := decodeObject(data)
	if err != nil {
		return nil, Usage{}, nil, ErrBadResponse
	}
	if t, _ := asString(in["type"]); t != "message" {
		return nil, Usage{}, nil, ErrBadResponse
	}
	adj := adjusted{}
	blocks, _ := asArray(in["content"])
	var text strings.Builder
	var calls []any
	for _, b := range blocks {
		bo, _ := asObject(b)
		switch t, _ := asString(bo["type"]); t {
		case "text":
			s, _ := asString(bo["text"])
			text.WriteString(s)
		case "tool_use":
			id, _ := asString(bo["id"])
			name, _ := asString(bo["name"])
			input := bo["input"]
			if input == nil {
				input = map[string]any{}
			}
			calls = append(calls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": name, "arguments": string(marshal(input))},
			})
		case "thinking", "redacted_thinking":
			adj.add("thinking")
		default:
			adj.add("content." + t)
		}
	}
	stop, _ := asString(in["stop_reason"])
	msg := map[string]any{"role": "assistant", "content": nil}
	if text.Len() > 0 || len(calls) == 0 {
		msg["content"] = text.String()
	}
	if stop == "refusal" {
		msg["refusal"] = text.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	u := anthropicUsage(in["usage"])
	id, _ := asString(in["id"])
	model, _ := asString(in["model"])
	out := map[string]any{
		"id": id, "object": "chat.completion", "created": num(now.Unix()), "model": model,
		"choices": []any{map[string]any{
			"index": num(0), "message": msg, "finish_reason": finishReason(stop), "logprobs": nil,
		}},
		"usage": openAIUsageFromAnthropic(u),
	}
	return marshal(out), u, adj.list(), nil
}

// OpenAIResponseToAnthropic translates a complete chat completion into a
// Messages response. Reasoning text has no faithful Anthropic form (no
// signature) and is dropped and listed rather than invented.
func OpenAIResponseToAnthropic(data []byte) ([]byte, Usage, []string, error) {
	in, err := decodeObject(data)
	if err != nil {
		return nil, Usage{}, nil, ErrBadResponse
	}
	choices, _ := asArray(in["choices"])
	if len(choices) == 0 {
		return nil, Usage{}, nil, ErrBadResponse
	}
	adj := adjusted{}
	ch, _ := asObject(choices[0])
	msg, _ := asObject(ch["message"])
	var content []any
	text, _ := asString(msg["content"])
	if text == "" {
		text, _ = asString(msg["refusal"])
	}
	for _, k := range []string{"reasoning", "reasoning_content"} {
		if s, _ := asString(msg[k]); s != "" {
			adj.add("reasoning")
		}
	}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	calls, _ := asArray(msg["tool_calls"])
	for i, c := range calls {
		co, _ := asObject(c)
		fn, _ := asObject(co["function"])
		id, _ := asString(co["id"])
		name, _ := asString(fn["name"])
		input, err := argumentsToInput(fn["arguments"], path("choices[0].message.tool_calls", i, "function.arguments"))
		if err != nil {
			return nil, Usage{}, nil, ErrBadResponse
		}
		if id == "" {
			id = syntheticToolID(i)
		}
		content = append(content, map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
	}
	if content == nil {
		content = []any{}
	}
	finish, _ := asString(ch["finish_reason"])
	if len(calls) > 0 && (finish == "stop" || finish == "") {
		// Some servers say "stop" after a tool call.
		finish = "tool_calls"
	}
	u := openAIUsage(in["usage"])
	id, _ := asString(in["id"])
	model, _ := asString(in["model"])
	out := map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": model,
		"content": content, "stop_reason": stopReason(finish), "stop_sequence": nil,
		"usage": anthropicUsageFromOpenAI(u),
	}
	return marshal(out), u, adj.list(), nil
}

// syntheticToolID names a tool call whose backend gave it no id. Ids that
// are given always pass through unchanged.
func syntheticToolID(i int) string { return "call_songbird_" + string(num(int64(i))) }

// errorMessage pulls a human message out of any error body: either
// protocol's shape, a bare {"error":"text"}, or plain text.
func errorMessage(data []byte, status int) (msg, typ string) {
	if in, err := decodeObject(data); err == nil {
		switch e := in["error"].(type) {
		case string:
			return e, ""
		case map[string]any:
			m, _ := asString(e["message"])
			t, _ := asString(e["type"])
			if m != "" {
				return m, t
			}
		}
		if m, _ := asString(in["message"]); m != "" {
			return m, ""
		}
	}
	s := strings.TrimSpace(string(data))
	if s == "" || len(s) > 2000 {
		s = http.StatusText(status)
	}
	return s, ""
}

// anthropicErrorTypes by status, from the Anthropic error reference.
func anthropicErrorType(status int) string {
	switch status {
	case 400:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 402:
		return "billing_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 504:
		return "timeout_error"
	case 529, 503:
		return "overloaded_error"
	}
	if status >= 500 {
		return "api_error"
	}
	return "invalid_request_error"
}

func openAIErrorType(status int) (typ, code string) {
	switch status {
	case 400, 404, 413:
		return "invalid_request_error", ""
	case 401:
		return "authentication_error", "invalid_api_key"
	case 403:
		return "permission_error", ""
	case 429:
		return "rate_limit_error", "rate_limit_exceeded"
	}
	if status >= 500 {
		return "api_error", ""
	}
	return "invalid_request_error", ""
}

// ErrorToOpenAI reshapes a backend error body of any shape into an
// OpenAI-style error, keeping its message.
func ErrorToOpenAI(status int, data []byte) []byte {
	msg, _ := errorMessage(data, status)
	typ, code := openAIErrorType(status)
	var c any
	if code != "" {
		c = code
	}
	return marshal(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": c}})
}

// ErrorToAnthropic reshapes a backend error body of any shape into an
// Anthropic-style error, keeping its message.
func ErrorToAnthropic(status int, data []byte, requestID string) []byte {
	msg, _ := errorMessage(data, status)
	return marshal(map[string]any{
		"type":       "error",
		"error":      map[string]any{"type": anthropicErrorType(status), "message": msg},
		"request_id": requestID,
	})
}

// EstimateTokens estimates the input tokens of an Anthropic-style request
// body from its size, about four bytes a token, with base64 image data
// counted at a flat rate instead of by its length. It is a rough guide for
// backends that cannot count, never an exact figure.
func EstimateTokens(body []byte) int64 {
	n, images, ok := scanImages(body)
	if !ok {
		n, images = len(body), 0
	}
	return (int64(n)+3)/4 + int64(images)*imageTokens
}

// imageTokens is a flat allowance for one image in an estimate.
const imageTokens = 1600

// maxScanDepth bounds the nesting scanImages follows; deeper bodies are
// estimated from their raw size.
const maxScanDepth = 256

// scanImages walks JSON text once without building it, counting objects
// with "type": "base64" and a "data" member (images), and returns the
// body's length less the length of those data values. It allocates only a
// stack bounded by maxScanDepth, whatever the body holds. ok is false for
// text it cannot follow.
func scanImages(b []byte) (n, images int, ok bool) {
	type frame struct {
		obj, wantKey, base64, hasData bool
		key                           []byte
		dataLen                       int
	}
	var stack [maxScanDepth]frame
	depth := 0
	stripped := 0
	// value notes a value of length l (0 for a container) in the open object.
	value := func(s []byte, l int, isString bool) {
		if depth == 0 || !stack[depth-1].obj {
			return
		}
		f := &stack[depth-1]
		switch string(f.key) {
		case "type":
			if isString && string(s) == "base64" {
				f.base64 = true
			}
		case "data":
			f.hasData, f.dataLen = true, l
		}
		f.key = nil
	}
	for i := 0; i < len(b); {
		switch c := b[i]; c {
		case ' ', '\t', '\n', '\r', ',', ':':
			if depth > 0 && stack[depth-1].obj {
				if c == ',' {
					stack[depth-1].wantKey = true
				} else if c == ':' {
					stack[depth-1].wantKey = false
				}
			}
			i++
		case '{', '[':
			value(nil, 0, false)
			if depth == maxScanDepth {
				return 0, 0, false
			}
			stack[depth] = frame{obj: c == '{', wantKey: c == '{'}
			depth++
			i++
		case '}', ']':
			if depth == 0 {
				return 0, 0, false
			}
			depth--
			if f := stack[depth]; f.obj && f.base64 && f.hasData {
				images++
				stripped += f.dataLen
			}
			i++
		case '"':
			j := i + 1
			for j < len(b) && b[j] != '"' {
				if b[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(b) {
				return 0, 0, false
			}
			s := b[i+1 : j]
			if depth > 0 && stack[depth-1].obj && stack[depth-1].wantKey {
				stack[depth-1].key = s
			} else {
				value(s, j+1-i, true)
			}
			i = j + 1
		default:
			j := i
			for j < len(b) && !strings.ContainsRune(" \t\n\r,:]}", rune(b[j])) {
				j++
			}
			value(nil, j-i, false)
			i = j
		}
	}
	if depth != 0 {
		return 0, 0, false
	}
	return len(b) - stripped, images, true
}

// IsErrorBody reports whether data has the JSON error shape a backend of
// kind ("openai" or "anthropic") documents: {"error": {"message": ...}} for
// OpenAI style, {"type": "error", "error": {"type": ..., "message": ...}} for
// Anthropic style. Anything else is not passed to a client.
func IsErrorBody(kind string, data []byte) bool {
	in, err := decodeObject(data)
	if err != nil {
		return false
	}
	e, ok := asObject(in["error"])
	if !ok {
		return false
	}
	if _, ok := asString(e["message"]); !ok {
		return false
	}
	if kind == "anthropic" {
		t, _ := asString(in["type"])
		_, ok := asString(e["type"])
		return t == "error" && ok
	}
	return true
}
