package translate

import (
	"encoding/json"
	"strings"
)

// OpenAIToAnthropic translates an OpenAI-style chat completions request into
// an Anthropic-style Messages request for model.
func OpenAIToAnthropic(body []byte, model string, o Options) (*Request, error) {
	in, err := decodeObject(body)
	if err != nil {
		return nil, refuse("body", "%s", err)
	}
	adj := adjusted{}
	out := map[string]any{"model": model}
	res := &Request{}

	for k, v := range in {
		if v == nil {
			continue // an explicit null means "not set" in this protocol
		}
		switch k {
		case "model", "messages", "tools", "tool_choice", "parallel_tool_calls",
			"stream_options", "max_tokens", "max_completion_tokens":
			// handled below
		case "stream":
			b, ok := asBool(v)
			if !ok {
				return nil, refuse("stream", "must be a boolean")
			}
			res.Stream = b
			if b {
				out["stream"] = true
			}
		case "stop":
			seqs, err := stopSequences(v)
			if err != nil {
				return nil, err
			}
			if len(seqs) > 0 {
				out["stop_sequences"] = seqs
			}
		case "temperature", "top_p":
			if !o.KeepSampling {
				adj.add(k)
				continue
			}
			n, ok := v.(json.Number)
			if !ok {
				return nil, refuse(k, "must be a number")
			}
			if f, _ := n.Float64(); k == "temperature" && f > 1 {
				return nil, refuse(k, "%s is above 1, the highest value the backend accepts", n)
			}
			out[k] = n
		case "n":
			if n, ok := asInt(v); !ok || n != 1 {
				return nil, refuse("n", "only one choice per request is supported")
			}
		case "logprobs":
			if b, _ := asBool(v); b {
				return nil, refuse("logprobs", "the backend does not return log probabilities")
			}
		case "top_logprobs":
			return nil, refuse("top_logprobs", "the backend does not return log probabilities")
		case "audio":
			return nil, refuse("audio", "audio output is not supported by the backend")
		case "modalities":
			mods, _ := asArray(v)
			for _, m := range mods {
				if s, _ := asString(m); s != "text" {
					return nil, refuse("modalities", "only text output is supported by the backend")
				}
			}
		case "web_search_options":
			return nil, refuse("web_search_options", "server-side tools are not translated")
		case "response_format":
			f, err := responseFormatToAnthropic(v)
			if err != nil {
				return nil, err
			}
			if f != nil {
				outputConfig(out)["format"] = f
			}
		case "reasoning_effort":
			s, _ := asString(v)
			switch s {
			case "low", "medium", "high", "xhigh":
				outputConfig(out)["effort"] = s
			default:
				adj.add("reasoning_effort")
			}
		case "user":
			s, ok := asString(v)
			if !ok {
				return nil, refuse("user", "must be a string")
			}
			out["metadata"] = map[string]any{"user_id": s}
		default:
			// seed, penalties, logit_bias, store, metadata, service_tier,
			// prediction and anything newer: no equivalent, dropped.
			adj.add(k)
		}
	}

	if err := maxTokensToAnthropic(in, out, o); err != nil {
		return nil, err
	}
	if b, _ := asBool(asObjectOr(in["stream_options"])["include_usage"]); b && res.Stream {
		res.IncludeUsage = true
	}

	tools, err := toolsToAnthropic(in["tools"])
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	if tc, err := toolChoiceToAnthropic(in["tool_choice"], in["parallel_tool_calls"], len(tools) > 0); err != nil {
		return nil, err
	} else if tc != nil {
		out["tool_choice"] = tc
	}

	system, msgs, err := messagesToAnthropic(in["messages"], adj)
	if err != nil {
		return nil, err
	}
	if system != nil {
		out["system"] = system
	}
	out["messages"] = msgs

	res.Body = marshal(out)
	res.Adjusted = adj.list()
	return res, nil
}

func asObjectOr(v any) map[string]any {
	m, _ := asObject(v)
	return m
}

func outputConfig(out map[string]any) map[string]any {
	oc, ok := out["output_config"].(map[string]any)
	if !ok {
		oc = map[string]any{}
		out["output_config"] = oc
	}
	return oc
}

func stopSequences(v any) ([]string, error) {
	switch s := v.(type) {
	case string:
		return []string{s}, nil
	case []any:
		out := make([]string, 0, len(s))
		for i, x := range s {
			str, ok := asString(x)
			if !ok {
				return nil, refuse(path("stop", i), "must be a string")
			}
			out = append(out, str)
		}
		return out, nil
	}
	return nil, refuse("stop", "must be a string or an array of strings")
}

func maxTokensToAnthropic(in, out map[string]any, o Options) error {
	for _, k := range []string{"max_completion_tokens", "max_tokens"} {
		if v, ok := in[k]; ok && v != nil {
			n, ok := asInt(v)
			if !ok || n == 0 {
				return refuse(k, "must be a positive whole number")
			}
			out["max_tokens"] = num(n)
			return nil
		}
	}
	out["max_tokens"] = num(o.DefaultMaxTokens)
	return nil
}

func responseFormatToAnthropic(v any) (any, error) {
	rf, ok := asObject(v)
	if !ok {
		return nil, refuse("response_format", "must be an object")
	}
	switch t, _ := asString(rf["type"]); t {
	case "text":
		return nil, nil
	case "json_schema":
		js, _ := asObject(rf["json_schema"])
		schema, ok := asObject(js["schema"])
		if !ok {
			return nil, refuse("response_format.json_schema.schema", "a JSON schema object is required")
		}
		return map[string]any{"type": "json_schema", "schema": schema}, nil
	case "json_object":
		return nil, refuse("response_format", "json_object has no equivalent without a schema; use json_schema")
	default:
		return nil, refuse("response_format.type", "unknown type %q", t)
	}
}

func toolsToAnthropic(v any) ([]any, error) {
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
		if typ, _ := asString(to["type"]); typ != "function" {
			return nil, refuse(path("tools", i, "type"), "only function tools are translated, got %q", typ)
		}
		fn, ok := asObject(to["function"])
		if !ok {
			return nil, refuse(path("tools", i, "function"), "required")
		}
		name, ok := asString(fn["name"])
		if !ok || name == "" {
			return nil, refuse(path("tools", i, "function", "name"), "required")
		}
		tool := map[string]any{"name": name}
		if d, ok := asString(fn["description"]); ok && d != "" {
			tool["description"] = d
		}
		schema, ok := asObject(fn["parameters"])
		if !ok {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		tool["input_schema"] = schema
		if s, ok := asBool(fn["strict"]); ok && s {
			tool["strict"] = true
		}
		out = append(out, tool)
	}
	return out, nil
}

func toolChoiceToAnthropic(choice, parallel any, haveTools bool) (map[string]any, error) {
	var tc map[string]any
	switch c := choice.(type) {
	case nil:
	case string:
		switch c {
		case "auto":
			tc = map[string]any{"type": "auto"}
		case "none":
			tc = map[string]any{"type": "none"}
		case "required":
			tc = map[string]any{"type": "any"}
		default:
			return nil, refuse("tool_choice", "unknown value %q", c)
		}
	case map[string]any:
		fn, _ := asObject(c["function"])
		name, _ := asString(fn["name"])
		if t, _ := asString(c["type"]); t != "function" || name == "" {
			return nil, refuse("tool_choice", "must name a function tool")
		}
		tc = map[string]any{"type": "tool", "name": name}
	default:
		return nil, refuse("tool_choice", "must be a string or an object")
	}
	if p, ok := asBool(parallel); ok && !p && haveTools {
		if tc == nil {
			tc = map[string]any{"type": "auto"}
		}
		if tc["type"] != "none" {
			tc["disable_parallel_tool_use"] = true
		}
	}
	if !haveTools && tc != nil && tc["type"] != "none" {
		return nil, refuse("tool_choice", "set without any tools")
	}
	if !haveTools {
		return nil, nil
	}
	return tc, nil
}

// messagesToAnthropic turns the message list into a system prompt and
// alternating user and assistant turns. Leading system and developer
// messages become the system prompt; consecutive tool messages become one
// user turn of tool results, in order.
func messagesToAnthropic(v any, adj adjusted) (any, []any, error) {
	list, ok := asArray(v)
	if !ok || len(list) == 0 {
		return nil, nil, refuse("messages", "must be a non-empty array")
	}
	var system []any
	var turns []map[string]any
	push := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(turns); n > 0 && turns[n-1]["role"] == role {
			turns[n-1]["content"] = append(turns[n-1]["content"].([]any), blocks...)
			return
		}
		turns = append(turns, map[string]any{"role": role, "content": blocks})
	}
	started := false
	for i, m := range list {
		mo, ok := asObject(m)
		if !ok {
			return nil, nil, refuse(path("messages", i), "must be an object")
		}
		role, _ := asString(mo["role"])
		for k, val := range mo {
			if val == nil {
				continue
			}
			switch k {
			case "role", "content", "tool_calls", "tool_call_id":
			case "name":
				adj.add("messages.name")
			case "reasoning_content", "reasoning":
				adj.add("messages." + k)
			case "refusal":
				// A past refusal is kept as the assistant's text below.
			case "function_call":
				return nil, nil, refuse(path("messages", i, k), "legacy function calls are not translated; use tool_calls")
			case "audio":
				return nil, nil, refuse(path("messages", i, k), "audio is not supported by the backend")
			default:
				return nil, nil, refuse(path("messages", i, k), "unrecognised message field")
			}
		}
		switch role {
		case "system", "developer":
			if started {
				return nil, nil, refuse(path("messages", i), "a %s message after the conversation has started has no equivalent on the backend", role)
			}
			text, err := textOf(mo["content"], path("messages", i, "content"))
			if err != nil {
				return nil, nil, err
			}
			system = append(system, map[string]any{"type": "text", "text": text})
		case "user":
			started = true
			blocks, err := userContentToAnthropic(mo["content"], path("messages", i, "content"), adj)
			if err != nil {
				return nil, nil, err
			}
			push("user", blocks)
		case "assistant":
			started = true
			blocks, err := assistantToAnthropic(mo, i)
			if err != nil {
				return nil, nil, err
			}
			push("assistant", blocks)
		case "tool":
			started = true
			id, ok := asString(mo["tool_call_id"])
			if !ok || id == "" {
				return nil, nil, refuse(path("messages", i, "tool_call_id"), "required")
			}
			text, err := textOf(mo["content"], path("messages", i, "content"))
			if err != nil {
				return nil, nil, err
			}
			res := map[string]any{"type": "tool_result", "tool_use_id": id}
			if rest, ok := strings.CutPrefix(text, ToolErrorPrefix); ok {
				res["is_error"] = true
				text = rest
			}
			if text != "" {
				res["content"] = text
			}
			push("user", []any{res})
		case "function":
			return nil, nil, refuse(path("messages", i, "role"), "legacy function messages are not translated; use tool messages")
		default:
			return nil, nil, refuse(path("messages", i, "role"), "unrecognised role %q", role)
		}
	}
	if len(turns) == 0 {
		return nil, nil, refuse("messages", "needs at least one user, assistant or tool message")
	}
	msgs := make([]any, len(turns))
	for i, t := range turns {
		msgs[i] = t
	}
	if len(system) == 0 {
		return nil, msgs, nil
	}
	return system, msgs, nil
}

func userContentToAnthropic(v any, field string, adj adjusted) ([]any, error) {
	switch c := v.(type) {
	case string:
		return []any{map[string]any{"type": "text", "text": c}}, nil
	case []any:
		var out []any
		for i, p := range c {
			po, ok := asObject(p)
			if !ok {
				return nil, refuse(path(field, i), "must be a content part object")
			}
			t, _ := asString(po["type"])
			switch t {
			case "text":
				s, ok := asString(po["text"])
				if !ok {
					return nil, refuse(path(field, i, "text"), "must be a string")
				}
				out = append(out, map[string]any{"type": "text", "text": s})
			case "image_url":
				img, err := imageToAnthropic(po["image_url"], path(field, i, "image_url"), adj)
				if err != nil {
					return nil, err
				}
				out = append(out, img)
			case "input_audio":
				return nil, refuse(path(field, i), "audio input is not supported by the backend")
			case "file":
				return nil, refuse(path(field, i), "file and document input is not translated")
			default:
				return nil, refuse(path(field, i, "type"), "unrecognised content part %q", t)
			}
		}
		return out, nil
	}
	return nil, refuse(field, "must be a string or an array of content parts")
}

func imageToAnthropic(v any, field string, adj adjusted) (map[string]any, error) {
	io, ok := asObject(v)
	if !ok {
		return nil, refuse(field, "must be an object with a url")
	}
	url, ok := asString(io["url"])
	if !ok || url == "" {
		return nil, refuse(path(field, "url"), "required")
	}
	if d, ok := asString(io["detail"]); ok && d != "auto" {
		adj.add("image_url.detail")
	}
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		meta, data, ok := strings.Cut(rest, ",")
		mediaType, isB64 := strings.CutSuffix(meta, ";base64")
		if !ok || !isB64 || mediaType == "" {
			return nil, refuse(path(field, "url"), "a data URL must be base64 with a media type")
		}
		return map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": mediaType, "data": data,
		}}, nil
	}
	if strings.HasPrefix(url, "https://") || strings.HasPrefix(url, "http://") {
		return map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": url}}, nil
	}
	return nil, refuse(path(field, "url"), "must be a data URL or an http(s) URL")
}

func assistantToAnthropic(mo map[string]any, i int) ([]any, error) {
	var out []any
	text, err := textOrRefusal(mo["content"], path("messages", i, "content"))
	if err != nil {
		return nil, err
	}
	if r, ok := asString(mo["refusal"]); ok && r != "" && text == "" {
		text = r
	}
	if text != "" {
		out = append(out, map[string]any{"type": "text", "text": text})
	}
	if mo["tool_calls"] == nil {
		return out, nil
	}
	calls, ok := asArray(mo["tool_calls"])
	if !ok {
		return nil, refuse(path("messages", i, "tool_calls"), "must be an array")
	}
	for j, c := range calls {
		f := path("messages", i, "tool_calls", j)
		co, ok := asObject(c)
		if !ok {
			return nil, refuse(f, "must be an object")
		}
		if t, _ := asString(co["type"]); t != "function" {
			return nil, refuse(path(f, "type"), "only function calls are translated")
		}
		id, _ := asString(co["id"])
		fn, _ := asObject(co["function"])
		name, _ := asString(fn["name"])
		if id == "" || name == "" {
			return nil, refuse(f, "needs an id and a function name")
		}
		input, err := argumentsToInput(fn["arguments"], path(f, "function", "arguments"))
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
	}
	return out, nil
}

// textOrRefusal reads assistant content, which may also hold refusal parts.
func textOrRefusal(v any, field string) (string, error) {
	parts, ok := asArray(v)
	if !ok {
		return textOf(v, field)
	}
	var b strings.Builder
	for i, p := range parts {
		po, _ := asObject(p)
		switch t, _ := asString(po["type"]); t {
		case "text":
			s, _ := asString(po["text"])
			b.WriteString(s)
		case "refusal":
			s, _ := asString(po["refusal"])
			b.WriteString(s)
		default:
			return "", refuse(path(field, i, "type"), "unrecognised content part %q", t)
		}
	}
	return b.String(), nil
}

// argumentsToInput parses a tool call's JSON-encoded arguments into the
// object the other protocol carries.
func argumentsToInput(v any, field string) (map[string]any, error) {
	s, _ := asString(v)
	if strings.TrimSpace(s) == "" {
		return map[string]any{}, nil
	}
	in, err := decodeObject([]byte(s))
	if err != nil {
		return nil, refuse(field, "must be a JSON object encoded as a string")
	}
	return in, nil
}
