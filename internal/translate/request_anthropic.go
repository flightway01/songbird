package translate

import (
	"encoding/json"
	"strings"
)

// AnthropicToOpenAI translates an Anthropic-style Messages request into an
// OpenAI-style chat completions request for model.
func AnthropicToOpenAI(body []byte, model string, o Options) (*Request, error) {
	in, err := decodeObject(body)
	if err != nil {
		return nil, refuse("body", "%s", err)
	}
	adj := adjusted{}
	out := map[string]any{"model": model}
	res := &Request{}
	field := o.MaxTokensField
	if field == "" {
		field = "max_tokens"
	}

	for k, v := range in {
		if v == nil {
			continue
		}
		switch k {
		case "model", "messages", "system", "tools", "tool_choice":
			// handled below
		case "max_tokens":
			n, ok := asInt(v)
			if !ok {
				return nil, refuse("max_tokens", "must be a whole number")
			}
			out[field] = num(n)
		case "stream":
			b, ok := asBool(v)
			if !ok {
				return nil, refuse("stream", "must be a boolean")
			}
			res.Stream = b
			if b {
				out["stream"] = true
				if o.StreamUsage {
					out["stream_options"] = map[string]any{"include_usage": true}
				}
			}
		case "stop_sequences":
			seqs, err := stopSequences(v)
			if err != nil {
				return nil, refuse("stop_sequences", "must be an array of strings")
			}
			if len(seqs) > 0 {
				out["stop"] = seqs
			}
		case "temperature", "top_p":
			if _, ok := v.(json.Number); !ok {
				return nil, refuse(k, "must be a number")
			}
			out[k] = v
		case "top_k":
			adj.add("top_k")
		case "metadata":
			// Only tunes how the vendor tracks the caller; its user_id may
			// hold account or session details a local server has no use
			// for. Dropped and listed.
			adj.add("metadata")
		case "thinking":
			if t, _ := asString(asObjectOr(v)["type"]); t != "disabled" {
				adj.add("thinking")
			}
		case "output_config":
			if err := outputConfigToOpenAI(v, out, adj, o); err != nil {
				return nil, err
			}
		case "cache_control":
			adj.add("cache_control")
		case "mcp_servers":
			return nil, refuse("mcp_servers", "MCP servers run on the Anthropic side and are not translated")
		case "container":
			return nil, refuse("container", "containers run on the Anthropic side and are not translated")
		case "context_management":
			// Server-side context editing only manages how much history the
			// vendor's server keeps; without it the backend sees the whole
			// conversation, which changes no meaning. Dropped and listed.
			adj.add("context_management")
		default:
			// service_tier, inference_geo, speed and anything newer.
			adj.add(k)
		}
	}
	if _, ok := out[field]; !ok {
		return nil, refuse("max_tokens", "required")
	}

	tools, err := toolsToOpenAI(in["tools"], adj)
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	if err := toolChoiceToOpenAI(in["tool_choice"], out, len(tools) > 0); err != nil {
		return nil, err
	}

	var msgs []any
	if s := in["system"]; s != nil {
		sys, err := systemMessages(s, "system", adj)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, sys...)
	}
	rest, err := messagesToOpenAI(in["messages"], adj)
	if err != nil {
		return nil, err
	}
	out["messages"] = append(msgs, rest...)

	res.Body = marshal(out)
	res.Adjusted = adj.list()
	return res, nil
}

func outputConfigToOpenAI(v any, out map[string]any, adj adjusted, o Options) error {
	oc, ok := asObject(v)
	if !ok {
		return refuse("output_config", "must be an object")
	}
	for k, val := range oc {
		switch k {
		case "effort":
			if o.DropEffort {
				adj.add("output_config.effort")
				continue
			}
			switch s, _ := asString(val); s {
			case "low", "medium", "high", "xhigh":
				out["reasoning_effort"] = s
			default:
				adj.add("output_config.effort")
			}
		case "format":
			f, ok := asObject(val)
			schema, sok := asObject(f["schema"])
			if t, _ := asString(f["type"]); !ok || t != "json_schema" || !sok {
				return refuse("output_config.format", "only a json_schema format with a schema is translated")
			}
			out["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{
				"name": "output", "schema": schema, "strict": true,
			}}
		default:
			adj.add("output_config." + k)
		}
	}
	return nil
}

// systemMessages turns a system prompt (a string or an array of text
// blocks) into system messages, one per block, so block boundaries survive.
func systemMessages(v any, field string, adj adjusted) ([]any, error) {
	if s, ok := asString(v); ok {
		return []any{map[string]any{"role": "system", "content": s}}, nil
	}
	blocks, ok := asArray(v)
	if !ok {
		return nil, refuse(field, "must be a string or an array of text blocks")
	}
	var out []any
	for i, x := range blocks {
		bo, _ := asObject(x)
		if t, _ := asString(bo["type"]); t != "text" {
			return nil, refuse(path(field, i, "type"), "only text blocks are accepted, got %q", t)
		}
		noteBlockExtras(bo, adj)
		s, _ := asString(bo["text"])
		out = append(out, map[string]any{"role": "system", "content": s})
	}
	return out, nil
}

// noteBlockExtras lists per-block markers that have no equivalent.
func noteBlockExtras(bo map[string]any, adj adjusted) {
	if bo["cache_control"] != nil {
		adj.add("cache_control")
	}
	if c, ok := asArray(bo["citations"]); ok && len(c) > 0 {
		adj.add("citations")
	}
}

func toolsToOpenAI(v any, adj adjusted) ([]any, error) {
	if v == nil {
		return nil, nil
	}
	list, ok := asArray(v)
	if !ok {
		return nil, refuse("tools", "must be an array")
	}
	var out []any
	for i, t := range list {
		to, ok := asObject(t)
		if !ok {
			return nil, refuse(path("tools", i), "must be an object")
		}
		if typ, _ := asString(to["type"]); typ != "" && typ != "custom" {
			return nil, refuse(path("tools", i, "type"), "server-side and built-in tools (%s) are not translated", typ)
		}
		name, _ := asString(to["name"])
		if name == "" {
			return nil, refuse(path("tools", i, "name"), "required")
		}
		fn := map[string]any{"name": name}
		if d, ok := asString(to["description"]); ok && d != "" {
			fn["description"] = d
		}
		schema, ok := asObject(to["input_schema"])
		if !ok {
			return nil, refuse(path("tools", i, "input_schema"), "required")
		}
		fn["parameters"] = schema
		for k, val := range to {
			switch k {
			case "type", "name", "description", "input_schema":
			case "strict":
				if b, _ := asBool(val); b {
					fn["strict"] = true
				}
			default:
				// cache_control, eager_input_streaming, defer_loading,
				// input_examples, allowed_callers...
				if val != nil {
					adj.add("tools." + k)
				}
			}
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, nil
}

func toolChoiceToOpenAI(v any, out map[string]any, haveTools bool) error {
	if v == nil {
		return nil
	}
	tc, ok := asObject(v)
	if !ok {
		return refuse("tool_choice", "must be an object")
	}
	if !haveTools {
		if t, _ := asString(tc["type"]); t == "none" || t == "auto" {
			return nil
		}
		return refuse("tool_choice", "set without any tools")
	}
	switch t, _ := asString(tc["type"]); t {
	case "auto":
		out["tool_choice"] = "auto"
	case "none":
		out["tool_choice"] = "none"
	case "any":
		out["tool_choice"] = "required"
	case "tool":
		name, _ := asString(tc["name"])
		if name == "" {
			return refuse("tool_choice.name", "required")
		}
		out["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": name}}
	default:
		return refuse("tool_choice.type", "unknown type %q", t)
	}
	if b, _ := asBool(tc["disable_parallel_tool_use"]); b {
		out["parallel_tool_calls"] = false
	}
	return nil
}

func messagesToOpenAI(v any, adj adjusted) ([]any, error) {
	list, ok := asArray(v)
	if !ok || len(list) == 0 {
		return nil, refuse("messages", "must be a non-empty array")
	}
	var out []any
	// held keeps a mid-conversation system message that arrives while tool
	// calls await their results: OpenAI-style servers need the tool
	// messages right after the call, so it goes after them.
	var held []any
	awaiting := func() bool {
		if len(out) == 0 {
			return false
		}
		last, _ := out[len(out)-1].(map[string]any)
		return last["role"] == "assistant" && last["tool_calls"] != nil
	}
	for i, m := range list {
		mo, ok := asObject(m)
		if !ok {
			return nil, refuse(path("messages", i), "must be an object")
		}
		for k := range mo {
			if k != "role" && k != "content" {
				return nil, refuse(path("messages", i, k), "unrecognised message field")
			}
		}
		role, _ := asString(mo["role"])
		field := path("messages", i, "content")
		switch role {
		case "user":
			msgs, err := userToOpenAI(mo["content"], field, adj)
			if err != nil {
				return nil, err
			}
			n := 0 // tool messages come first
			for n < len(msgs) && msgs[n].(map[string]any)["role"] == "tool" {
				n++
			}
			out = append(out, msgs[:n]...)
			out = append(out, held...)
			out = append(out, msgs[n:]...)
			held = nil
		case "assistant":
			msg, err := assistantToOpenAI(mo["content"], field, adj)
			if err != nil {
				return nil, err
			}
			if msg != nil {
				out = append(out, msg)
			}
		case "system":
			// A mid-conversation system message keeps its place.
			sys, err := systemMessages(mo["content"], field, adj)
			if err != nil {
				return nil, err
			}
			if awaiting() || len(held) > 0 {
				held = append(held, sys...)
			} else {
				out = append(out, sys...)
			}
		default:
			return nil, refuse(path("messages", i, "role"), "unrecognised role %q", role)
		}
	}
	return append(out, held...), nil
}

// userToOpenAI turns one user turn into tool messages (one per tool result,
// in order) followed by a user message for the rest, if any.
func userToOpenAI(v any, field string, adj adjusted) ([]any, error) {
	if s, ok := asString(v); ok {
		return []any{map[string]any{"role": "user", "content": s}}, nil
	}
	blocks, ok := asArray(v)
	if !ok {
		return nil, refuse(field, "must be a string or an array of content blocks")
	}
	var tools, parts []any
	for i, b := range blocks {
		bo, ok := asObject(b)
		if !ok {
			return nil, refuse(path(field, i), "must be a content block object")
		}
		f := path(field, i)
		switch t, _ := asString(bo["type"]); t {
		case "text":
			noteBlockExtras(bo, adj)
			s, _ := asString(bo["text"])
			parts = append(parts, map[string]any{"type": "text", "text": s})
		case "image":
			noteBlockExtras(bo, adj)
			img, err := imageToOpenAI(bo["source"], path(f, "source"))
			if err != nil {
				return nil, err
			}
			parts = append(parts, img)
		case "tool_result":
			noteBlockExtras(bo, adj)
			id, _ := asString(bo["tool_use_id"])
			if id == "" {
				return nil, refuse(path(f, "tool_use_id"), "required")
			}
			text, err := toolResultText(bo["content"], path(f, "content"))
			if err != nil {
				return nil, err
			}
			if e, _ := asBool(bo["is_error"]); e {
				text = ToolErrorPrefix + text
			}
			tools = append(tools, map[string]any{"role": "tool", "tool_call_id": id, "content": text})
		case "document":
			return nil, refuse(path(f, "type"), "document blocks are not translated")
		case "thinking", "redacted_thinking":
			adj.add("thinking")
		default:
			return nil, refuse(path(f, "type"), "unrecognised content block %q", t)
		}
	}
	out := tools
	if len(parts) > 0 {
		out = append(out, map[string]any{"role": "user", "content": simplifyParts(parts)})
	}
	return out, nil
}

// simplifyParts sends text-only content as a plain string, which every
// OpenAI-style server accepts.
func simplifyParts(parts []any) any {
	var b strings.Builder
	for _, p := range parts {
		po := p.(map[string]any)
		if po["type"] != "text" {
			return parts
		}
		b.WriteString(po["text"].(string))
	}
	if len(parts) == 1 {
		return b.String()
	}
	return parts
}

func toolResultText(v any, field string) (string, error) {
	if s, ok := asString(v); ok || v == nil {
		return s, nil
	}
	blocks, ok := asArray(v)
	if !ok {
		return "", refuse(field, "must be a string or an array of text blocks")
	}
	var b strings.Builder
	for i, x := range blocks {
		bo, _ := asObject(x)
		if t, _ := asString(bo["type"]); t != "text" {
			return "", refuse(path(field, i, "type"), "only text tool results are translated, got %q", t)
		}
		s, _ := asString(bo["text"])
		b.WriteString(s)
	}
	return b.String(), nil
}

func imageToOpenAI(v any, field string) (map[string]any, error) {
	src, ok := asObject(v)
	if !ok {
		return nil, refuse(field, "required")
	}
	var url string
	switch t, _ := asString(src["type"]); t {
	case "base64":
		mt, _ := asString(src["media_type"])
		data, _ := asString(src["data"])
		if mt == "" || data == "" {
			return nil, refuse(field, "base64 images need media_type and data")
		}
		url = "data:" + mt + ";base64," + data
	case "url":
		url, _ = asString(src["url"])
		if url == "" {
			return nil, refuse(path(field, "url"), "required")
		}
	default:
		return nil, refuse(path(field, "type"), "image source %q is not translated", t)
	}
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}, nil
}

func assistantToOpenAI(v any, field string, adj adjusted) (map[string]any, error) {
	msg := map[string]any{"role": "assistant"}
	if s, ok := asString(v); ok {
		msg["content"] = s
		return msg, nil
	}
	blocks, ok := asArray(v)
	if !ok {
		return nil, refuse(field, "must be a string or an array of content blocks")
	}
	var text strings.Builder
	var calls []any
	for i, b := range blocks {
		bo, ok := asObject(b)
		if !ok {
			return nil, refuse(path(field, i), "must be a content block object")
		}
		switch t, _ := asString(bo["type"]); t {
		case "text":
			noteBlockExtras(bo, adj)
			s, _ := asString(bo["text"])
			text.WriteString(s)
		case "tool_use":
			noteBlockExtras(bo, adj)
			id, _ := asString(bo["id"])
			name, _ := asString(bo["name"])
			input, ok := asObject(bo["input"])
			if id == "" || name == "" || !ok {
				return nil, refuse(path(field, i), "a tool_use block needs id, name and an input object")
			}
			calls = append(calls, map[string]any{
				"id": id, "type": "function",
				"function": map[string]any{"name": name, "arguments": string(marshal(input))},
			})
		case "thinking", "redacted_thinking":
			adj.add("thinking")
		case "document":
			return nil, refuse(path(field, i, "type"), "document blocks are not translated")
		default:
			return nil, refuse(path(field, i, "type"), "unrecognised content block %q", t)
		}
	}
	if text.Len() == 0 && len(calls) == 0 {
		return nil, nil
	}
	if text.Len() > 0 || len(calls) == 0 {
		msg["content"] = text.String()
	} else {
		msg["content"] = nil
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	return msg, nil
}
