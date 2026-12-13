package gateway

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/translate"
)

// Backend answers in each protocol, whole and streamed.
const (
	anMessage = `{"id":"msg_1","type":"message","role":"assistant","model":"a1-real","content":[{"type":"thinking","thinking":"","signature":"s"},{"type":"text","text":"Hi there"},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}}`
	oaMessage = `{"id":"chatcmpl-1","object":"chat.completion","model":"m1-real","choices":[{"index":0,"message":{"role":"assistant","content":"Hi there","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":3}}}`
)

var anStream = []string{
	"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"a1-real\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hi there\"}}\n\n",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"get_weather\",\"input\":{}}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\"}}\n\n",
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"Paris\\\"}\"}}\n\n",
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":4}}\n\n",
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
}

var oaStream = []string{
	"data: {\"id\":\"c1\",\"model\":\"m1-real\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi there\"}}]}\n\n",
	"data: {\"id\":\"c1\",\"model\":\"m1-real\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n",
	"data: {\"id\":\"c1\",\"model\":\"m1-real\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"Paris\\\"}\"}}]}}]}\n\n",
	"data: {\"id\":\"c1\",\"model\":\"m1-real\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
	"data: {\"id\":\"c1\",\"model\":\"m1-real\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4}}\n\n",
	"data: [DONE]\n\n",
}

const (
	oaBody = `{"model":"%s","stream":%s,"stream_options":{"include_usage":true},"temperature":0.3,"seed":1,"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"weather?"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`
	anBody = `{"model":"%s","stream":%s,"max_tokens":64,"top_k":5,"system":"Be brief.","messages":[{"role":"user","content":"weather?"}],"tools":[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]}`
)

func body(tmpl, model string, stream bool) string {
	s := "false"
	if stream {
		s = "true"
	}
	return strings.Replace(strings.Replace(tmpl, "%s", model, 1), "%s", s, 1)
}

// events parses a client stream into its events.
func events(t *testing.T, raw []byte) []translate.Event {
	t.Helper()
	var p translate.Parser
	return append(p.Feed(raw), p.Close()...)
}

// TestTranslatedMatrix covers the two translated cells of the relay matrix,
// whole and streamed; the passthrough cells are covered by the 1b tests.
func TestTranslatedMatrix(t *testing.T) {
	t.Parallel()
	t.Run("openai client, anthropic backend", func(t *testing.T) {
		t.Parallel()
		e := newRelay(t, nil, nil)
		e.an1.set(jsonReply(200, anMessage))
		r := e.do("POST", "/v1/chat/completions", body(oaBody, "cross", false), e.bearer()...)
		req, sent := e.an1.got()
		var out struct {
			Model   string
			Choices []struct {
				Message struct {
					Content   string
					ToolCalls []struct {
						ID       string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				FinishReason string `json:"finish_reason"`
			}
			Usage struct {
				PromptTokens int `json:"prompt_tokens"`
			}
		}
		json.Unmarshal(r.body, &out)
		if r.status != 200 || out.Model != "a1-real" || out.Choices[0].Message.Content != "Hi there" ||
			out.Choices[0].Message.ToolCalls[0].ID != "toolu_1" || out.Choices[0].FinishReason != "tool_calls" || out.Usage.PromptTokens != 15 {
			t.Errorf("%d %s", r.status, r.body)
		}
		if req.URL.Path != "/v1/messages" || req.Header.Get("X-Api-Key") != anCred || req.Header.Get("Anthropic-Version") != config.DefaultAnthropicVersion {
			t.Errorf("backend request: %s %v", req.URL.Path, req.Header)
		}
		if !strings.Contains(string(sent), `"model":"a1"`) || !strings.Contains(string(sent), `"system":[{"text":"Be brief.","type":"text"}]`) ||
			strings.Contains(string(sent), "temperature") || !strings.Contains(string(sent), `"max_tokens":16000`) {
			t.Errorf("sent: %s", sent)
		}
		if got := r.header.Get(HeaderAdjusted); got != "seed, temperature, thinking" {
			t.Errorf("adjusted header %q", got)
		}
		rec := e.records(1)[0]
		if rec["relay_mode"] != "translated" || rec["tokens_in"] != float64(10) || rec["tokens_cache_read"] != float64(3) ||
			rec["tokens_cache_write"] != float64(2) || !slices.Equal(anyStrings(rec["adjusted"]), []string{"seed", "temperature", "thinking"}) {
			t.Errorf("record %v", rec)
		}

		e.an1.set(sse(anStream...))
		r = e.do("POST", "/v1/chat/completions", body(oaBody, "cross", true), e.bearer()...)
		evs := events(t, r.body)
		last := evs[len(evs)-1]
		usage := evs[len(evs)-2]
		if r.status != 200 || r.header.Get("Content-Type") != "text/event-stream" || string(last.Data) != "[DONE]" ||
			!strings.Contains(string(usage.Data), `"usage":{"completion_tokens":4,"prompt_tokens":10,"total_tokens":14}`) {
			t.Errorf("stream: %d %s", r.status, r.body)
		}
		if !strings.Contains(string(r.body), `"tool_calls":[{"function":{"arguments":"","name":"get_weather"},"id":"toolu_1","index":0,"type":"function"}]`) {
			t.Errorf("first tool delta: %s", r.body)
		}
		if rec := e.records(2)[1]; rec["streaming"] != true || rec["tokens_out"] != float64(4) || rec["relay_mode"] != "translated" {
			t.Errorf("stream record %v", rec)
		}
	})

	t.Run("anthropic client, openai backend", func(t *testing.T) {
		t.Parallel()
		e := newRelay(t, nil, nil)
		e.oa1.set(jsonReply(200, oaMessage))
		r := e.do("POST", "/v1/messages", body(anBody, "songbird", false), "x-api-key", e.key, "anthropic-version", "2023-06-01")
		req, sent := e.oa1.got()
		var out struct {
			Type, Model string
			StopReason  string `json:"stop_reason"`
			Content     []struct{ Type, Text, ID, Name string }
			Usage       struct {
				InputTokens int `json:"input_tokens"`
				CacheRead   int `json:"cache_read_input_tokens"`
			}
		}
		json.Unmarshal(r.body, &out)
		if r.status != 200 || len(out.Content) != 2 || out.Content[1].ID != "call_1" || out.StopReason != "tool_use" || out.Usage.InputTokens != 7 || out.Usage.CacheRead != 3 {
			t.Errorf("%d %s", r.status, r.body)
		}
		if !strings.Contains(string(r.body), `"model":"m1-real"`) || !strings.Contains(string(r.body), `"type":"message"`) {
			t.Errorf("shape: %s", r.body)
		}
		if req.URL.Path != "/v1/chat/completions" || req.Header.Get("Authorization") != "Bearer "+oaCred || req.Header.Get("Anthropic-Version") != "" {
			t.Errorf("backend request: %s %v", req.URL.Path, req.Header)
		}
		if !strings.Contains(string(sent), `{"content":"Be brief.","role":"system"}`) || strings.Contains(string(sent), "top_k") || !strings.Contains(string(sent), `"max_tokens":64`) {
			t.Errorf("sent: %s", sent)
		}
		if r.header.Get(HeaderAdjusted) != "top_k" {
			t.Errorf("adjusted %q", r.header.Get(HeaderAdjusted))
		}

		e.oa1.set(sse(oaStream...))
		r = e.do("POST", "/v1/messages", body(anBody, "songbird", true), "x-api-key", e.key)
		_, sent = e.oa1.got()
		var names []string
		for _, ev := range events(t, r.body) {
			names = append(names, ev.Name)
		}
		want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop",
			"content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
		if r.status != 200 || !slices.Equal(names, want) {
			t.Errorf("stream %d %v\n%s", r.status, names, r.body)
		}
		if !strings.Contains(string(sent), `"stream_options":{"include_usage":true}`) {
			t.Errorf("stream_usage not asked for: %s", sent)
		}
		if !strings.Contains(string(r.body), `"usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"input_tokens":10,"output_tokens":4}`) {
			t.Errorf("usage: %s", r.body)
		}
	})
}

func anyStrings(v any) []string {
	l, _ := v.([]any)
	var out []string
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func TestTranslatedBackendErrors(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	// A backend 4xx keeps its status and message, in the client's shape.
	e.an1.set(jsonReply(400, `{"type":"error","error":{"type":"invalid_request_error","message":"tools: bad schema"},"request_id":"req_x"}`))
	r := e.do("POST", "/v1/chat/completions", body(oaBody, "cross", false), e.bearer()...)
	if r.status != 400 || !strings.Contains(string(r.body), `"error":{"code":null,"message":"tools: bad schema","type":"invalid_request_error"}`) {
		t.Errorf("%d %s", r.status, r.body)
	}
	e.oa1.set(jsonReply(404, `{"error":{"message":"model \"m1\" not found","type":"api_error"}}`))
	r = e.do("POST", "/v1/messages", body(anBody, "songbird", false), "x-api-key", e.key)
	m := r.json(t)
	if r.status != 404 || m["type"] != "error" || !strings.Contains(string(r.body), `model \"m1\" not found`) || m["request_id"] != r.header.Get("x-songbird-request-id") {
		t.Errorf("%d %s", r.status, r.body)
	}
	// A 2xx that is not the protocol it claims is a 502.
	e.oa1.set(jsonReply(200, `{"surprise":true}`))
	r = e.do("POST", "/v1/messages", body(anBody, "songbird", false), "x-api-key", e.key)
	if r.status != 502 || e.records(3)[2]["error_class"] != errUntranslatable {
		t.Errorf("%d %s", r.status, r.body)
	}
}

// TestMidStreamErrors: a backend failure after the first byte reaches the
// client as an error frame in its own protocol, and the record says so.
func TestMidStreamErrors(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	e.an1.set(sse(anStream[0], anStream[1], anStream[2], "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"))
	r := e.do("POST", "/v1/chat/completions", body(oaBody, "cross", true), e.bearer()...)
	evs := events(t, r.body)
	if last := evs[len(evs)-1]; !strings.Contains(string(last.Data), `"error":{"code":null,"message":"Overloaded"`) {
		t.Errorf("openai client: %s", r.body)
	}
	e.oa1.set(sse(oaStream[0], "data: {\"error\":{\"message\":\"model crashed\"}}\n\n"))
	r = e.do("POST", "/v1/messages", body(anBody, "songbird", true), "x-api-key", e.key)
	evs = events(t, r.body)
	if last := evs[len(evs)-1]; last.Name != "error" || !strings.Contains(string(last.Data), "model crashed") {
		t.Errorf("anthropic client: %s", r.body)
	}
	// A backend that just stops is reported too.
	e.oa1.set(sse(oaStream[0]))
	r = e.do("POST", "/v1/messages", body(anBody, "songbird", true), "x-api-key", e.key)
	if !strings.Contains(string(r.body), "event: error") {
		t.Errorf("cut stream: %s", r.body)
	}
	for i, rec := range e.records(3) {
		if rec["error_class"] != errStreamBroken || rec["status"] != float64(200) {
			t.Errorf("record %d: %v", i, rec)
		}
	}
}

// crossRules adds rules whose targets mix the two kinds.
func crossRules(c *config.Config) {
	c.Routing.Rules = append(c.Routing.Rules,
		config.Rule{Name: "an-then-oa", Match: config.Match{Model: "an-then-oa"}, Fallback: "unavailable", Reason: "frontier first",
			Targets: []config.Target{{Backend: "an1", Model: "a1"}, {Backend: "oa1", Model: "m1"}}},
		config.Rule{Name: "an-only", Match: config.Match{Model: "an-only"}, Fallback: "none", Reason: "frontier only",
			Targets: []config.Target{{Backend: "an1", Model: "a1"}}},
	)
}

func TestCrossProtocolFallback(t *testing.T) {
	t.Parallel()
	e := newRelay(t, crossRules, nil)
	// OpenAI client: oa1 is down, an1 answers through translation.
	e.oa1.set(jsonReply(503, `{"error":"busy"}`))
	e.an1.set(jsonReply(200, anMessage))
	r := e.do("POST", "/v1/chat/completions", body(oaBody, "tocross", false), e.bearer()...)
	if r.status != 200 || r.header.Get(HeaderBackend) != "an1" || !strings.Contains(r.header.Get(HeaderReason), "fell back to an1/a1") {
		t.Errorf("%d %v %s", r.status, r.header, r.body)
	}
	// Anthropic client: an1 is down, oa1 answers through translation.
	e.an1.set(jsonReply(529, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))
	e.oa1.set(jsonReply(200, oaMessage))
	r = e.do("POST", "/v1/messages", body(anBody, "an-then-oa", false), "x-api-key", e.key)
	if r.status != 200 || r.header.Get(HeaderBackend) != "oa1" || r.json(t)["type"] != "message" {
		t.Errorf("%d %s", r.status, r.body)
	}
	recs := e.records(2)
	if recs[0]["relay_mode"] != "translated" || !slices.Equal(anyStrings(recs[1]["fell_back_from"]), []string{"an1"}) {
		t.Errorf("records %v", recs)
	}
}

// TestRefusalPerTarget: a request one target cannot take faithfully moves
// on to a target that needs no translation; with nowhere to go it is a 400
// in the client's shape, and no backend is contacted.
func TestRefusalPerTarget(t *testing.T) {
	t.Parallel()
	e := newRelay(t, crossRules, nil)
	e.oa1.set(jsonReply(200, oaMessage))
	r := e.do("POST", "/v1/chat/completions", `{"model":"an-then-oa","n":2,"messages":[{"role":"user","content":"hi"}]}`, e.bearer()...)
	if r.status != 200 || r.header.Get(HeaderBackend) != "oa1" || !strings.Contains(r.header.Get(HeaderReason), "an1/a1 cannot take this request (n)") {
		t.Errorf("fallback past refusal: %d %v", r.status, r.header)
	}
	if _, sent := e.oa1.got(); !strings.Contains(string(sent), `"n":2`) {
		t.Errorf("passthrough changed the body: %s", sent)
	}
	r = e.do("POST", "/v1/chat/completions", `{"model":"an-only","n":2,"messages":[{"role":"user","content":"hi"}]}`, e.bearer()...)
	m := r.json(t)
	errObj, _ := m["error"].(map[string]any)
	if r.status != 400 || errObj["type"] != "invalid_request_error" || !strings.HasPrefix(errObj["message"].(string), "n: ") {
		t.Errorf("refusal: %d %s", r.status, r.body)
	}
	r = e.do("POST", "/v1/messages", `{"model":"songbird","max_tokens":5,"messages":[{"role":"user","content":[{"type":"document","source":{}}]}]}`, "x-api-key", e.key)
	if r.status != 400 || r.json(t)["type"] != "error" || !strings.Contains(string(r.body), "messages[0].content[0].type: document blocks are not translated") {
		t.Errorf("anthropic refusal: %d %s", r.status, r.body)
	}
	if e.an1.hits.Load() != 0 || e.oa1.hits.Load() != 1 {
		t.Errorf("backend hits an1 %d oa1 %d", e.an1.hits.Load(), e.oa1.hits.Load())
	}
	if recs := e.records(3); recs[1]["error_class"] != errRefused || recs[2]["error_class"] != errRefused {
		t.Errorf("records %v", recs)
	}
}

func TestCountTokensEstimate(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	r := e.do("POST", "/v1/messages/count_tokens", `{"model":"songbird","messages":[{"role":"user","content":"`+strings.Repeat("abcd", 100)+`"}]}`, "x-api-key", e.key)
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	json.Unmarshal(r.body, &out)
	if r.status != 200 || r.header.Get(HeaderEstimate) != "true" || out.InputTokens < 100 || out.InputTokens > 130 || e.oa1.hits.Load() != 0 {
		t.Errorf("%d %v %s", r.status, r.header, r.body)
	}
	if !strings.Contains(r.header.Get(HeaderReason), "estimated locally") {
		t.Errorf("reason %q", r.header.Get(HeaderReason))
	}
	if rec := e.records(1)[0]; rec["relay_mode"] != "estimate" || rec["backend"] != "oa1" {
		t.Errorf("record %v", rec)
	}
}

// TestCanaryTranslated: a marker in the body and headers, and the key's
// secret, appear in no log or record line on either translated path.
func TestCanaryTranslated(t *testing.T) {
	t.Parallel()
	const marker = "CANARY-TRANSLATED-7d1e"
	e := newRelay(t, nil, nil)
	e.an1.set(sse(strings.ReplaceAll(strings.Join(anStream, ""), "Hi there", marker)))
	e.oa1.set(jsonReply(200, strings.ReplaceAll(oaMessage, "Hi there", marker)))
	oa := strings.Replace(body(oaBody, "cross", true), "weather?", marker, 1)
	an := strings.Replace(body(anBody, "songbird", false), "weather?", marker, 1)
	for _, c := range []struct{ path, body string }{{"/v1/chat/completions", oa}, {"/v1/messages", an}} {
		r := e.do("POST", c.path, c.body, "Authorization", "Bearer "+e.key, "x-custom", marker)
		if !strings.Contains(string(r.body), marker) {
			t.Fatalf("%s: answer not relayed: %s", c.path, r.body)
		}
	}
	// A refused request quotes no content either.
	e.do("POST", "/v1/chat/completions", `{"model":"cross","n":2,"messages":[{"role":"user","content":"`+marker+`"}]}`, e.bearer()...)
	e.records(3)
	_, secret, _ := strings.Cut(e.key[3:], "_")
	for name, out := range map[string]string{"logs": e.logs.String(), "records": e.recs.String()} {
		if strings.Contains(out, marker) || strings.Contains(out, secret) {
			t.Errorf("%s leaked content or the key secret", name)
		}
	}
}

func TestTranslateOptionsFromConfig(t *testing.T) {
	no := false
	o := translateOptions(config.Backend{Kind: "openai", MaxTokensField: "max_completion_tokens", StreamUsage: &no})
	if o.MaxTokensField != "max_completion_tokens" || o.StreamUsage || o.DefaultMaxTokens != config.DefaultMaxTokens {
		t.Errorf("%+v", o)
	}
	o = translateOptions(config.Backend{Kind: "anthropic", Sampling: "keep", DefaultMaxTokens: 9})
	if !o.KeepSampling || o.DefaultMaxTokens != 9 || !o.StreamUsage {
		t.Errorf("%+v", o)
	}
}
