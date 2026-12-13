package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

func TestRelayByteFidelity(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	backendBody := "{\"id\":\"x\",  \"choices\":[{\"message\":{\"content\":\"h\\u00e9llo \\\"q\\\" 世界\"}}],\"n\":1.50e+300,\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\n "
	e.oa1.set(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "up-123")
		w.Header().Set("Set-Cookie", "a=b")
		w.Header().Set("X-Internal", "secret-topology")
		w.Write([]byte(backendBody))
	})
	in := "{\"note\":\"say \\\"model\\\": \\\"x\\\"\",\"meta\":{\"model\":\"inner\"},\"model\":\"songbird\",\"text\":\"héllo \\u00e9 世界\",\"seed\":123456789012345678901234567890,\"unknown_field\":{\"keep\":[1,2.0,true,null]}}  \n"
	r := e.do("POST", "/v1/chat/completions", in, e.bearer()...)
	if r.status != 200 || string(r.body) != backendBody {
		t.Fatalf("client got %d %q", r.status, r.body)
	}
	_, got := e.oa1.got()
	want := strings.Replace(in, `"model":"songbird"`, `"model":"m1"`, 1)
	if string(got) != want {
		t.Errorf("backend got\n%q\nwant\n%q", got, want)
	}
	for k, v := range map[string]string{HeaderBackend: "oa1", HeaderModel: "m1", HeaderRule: "default",
		HeaderReason: `rule "default": local first by policy (no eval evidence yet)`, "x-songbird-upstream-request-id": "up-123"} {
		if r.header.Get(k) != v {
			t.Errorf("header %s = %q, want %q", k, r.header.Get(k), v)
		}
	}
	if r.header.Get("Set-Cookie") != "" || r.header.Get("X-Internal") != "" {
		t.Errorf("backend headers leaked to the client: %v", r.header)
	}
	rec := e.records(1)[0]
	if rec["backend"] != "oa1" || rec["backend_kind"] != "openai" || rec["where"] != "own" || rec["model"] != "m1" ||
		rec["model_asked"] != "songbird" || rec["tokens_in"] != float64(7) || rec["tokens_out"] != float64(3) ||
		rec["backend_status"] != float64(200) || rec["repo"] != "repo-a" {
		t.Errorf("record: %v", rec)
	}

	// Streamed: byte for byte too, including odd spacing and a final line without newline.
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n: comment\n\ndata: {\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":5},\"choices\":[]}\r\n\r\ndata: [DONE]"
	e.oa1.set(sse(stream[:20], stream[20:61], stream[61:]))
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird","stream":true}`, e.bearer()...)
	if string(r.body) != stream || r.header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("stream: %q", r.body)
	}
	rec = e.records(2)[1]
	if rec["streaming"] != true || rec["tokens_in"] != float64(4) || rec["tokens_out"] != float64(5) {
		t.Errorf("stream record: %v", rec)
	}
}

func TestRelayHeaderHygiene(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	e.an1.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req-up")
		fmt.Fprintf(w, `{"type":"message","usage":{"input_tokens":3,"output_tokens":1}}`)
	})
	r := e.do("POST", "/v1/messages", `{"model":"claude","max_tokens":5}`, "x-api-key", e.key, "Cookie", "c=1", "anthropic-beta", "b-1")
	if r.status != 200 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	req, _ := e.an1.got()
	if req.Header.Get("X-Api-Key") != anCred || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" ||
		req.Header.Get("Anthropic-Version") != config.DefaultAnthropicVersion || req.Header.Get("Anthropic-Beta") != "b-1" {
		t.Errorf("anthropic backend headers: %v", req.Header)
	}
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, append(e.bearer(), "x-api-key", e.key)...)
	req, _ = e.oa1.got()
	if req.Header.Get("Authorization") != "Bearer "+oaCred || req.Header.Get("X-Api-Key") != "" {
		t.Errorf("openai backend headers: %v", req.Header)
	}
	for _, out := range []string{fmt.Sprint(r.header), string(r.body), e.logs.String(), e.recs.String()} {
		if strings.Contains(out, oaCred) || strings.Contains(out, anCred) {
			t.Error("a backend credential reached the client, a log or the record")
		}
	}
	for _, f := range []*fake{e.oa1, e.an1} {
		req, body := f.got()
		if strings.Contains(fmt.Sprint(req.Header), e.key) || strings.Contains(string(body), e.key) {
			t.Error("the client's key reached a backend")
		}
	}

	// A redirect is refused, not followed.
	e.oa1.set(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, e.oa2.srv.URL+"/v1/chat/completions", http.StatusFound)
	})
	before := e.oa2.hits.Load()
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, e.bearer()...)
	if r.status != 502 || e.oa2.hits.Load() != before {
		t.Errorf("redirect: %d, oa2 hits %d->%d", r.status, before, e.oa2.hits.Load())
	}
}

// Chunks reach the client while the backend is still sending: the backend
// does not send chunk i+1 until the client has read chunk i.
func TestStreamingIsNotBuffered(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	gate := make(chan struct{})
	e.an1.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := range 4 {
			fmt.Fprintf(w, "event: e\ndata: {\"i\":%d}\n\n", i)
			rc.Flush()
			if i < 3 {
				select {
				case <-gate:
				case <-time.After(3 * time.Second):
					return // the client never saw the chunk: buffering
				}
			}
		}
	})
	req, _ := http.NewRequest("POST", e.ts.URL+"/v1/messages", strings.NewReader(`{"model":"claude","stream":true}`))
	req.Header.Set("x-api-key", e.key)
	start := time.Now()
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.Header.Get(HeaderBackend) != "an1" {
		t.Error("route headers missing before the first byte")
	}
	br := bufio.NewReader(res.Body)
	for i := range 4 {
		br.ReadString('\n')
		line, _ := br.ReadString('\n')
		br.ReadString('\n')
		if line != fmt.Sprintf("data: {\"i\":%d}\n", i) {
			t.Fatalf("chunk %d: %q", i, line)
		}
		if i < 3 {
			gate <- struct{}{}
		}
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("stream took %v: chunks were held back", el)
	}
}

func TestStreamIdleTimeoutAndBreak(t *testing.T) {
	t.Parallel()
	e := newRelay(t, func(c *config.Config) { c.Timeouts.StreamIdle = config.Duration(150 * time.Millisecond) }, nil)
	e.oa1.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: 1\n\n"))
		http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	start := time.Now()
	r := e.do("POST", "/v1/chat/completions", `{"model":"songbird","stream":true}`, e.bearer()...)
	if string(r.body) != "data: 1\n\n" || time.Since(start) > 2*time.Second {
		t.Errorf("idle: %q after %v", r.body, time.Since(start))
	}
	rec := e.records(1)[0]
	if rec["error_class"] != errStreamIdle || rec["status"] != float64(200) {
		t.Errorf("idle record: %v", rec)
	}

	// A failure after the first byte ends the stream; there is no retry.
	e.oa1.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("data: partial\n\n"))
		http.NewResponseController(w).Flush()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
	})
	before := e.oa2.hits.Load()
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird","stream":true}`, e.bearer()...)
	if !strings.HasPrefix(string(r.body), "data: partial") || e.oa2.hits.Load() != before {
		t.Errorf("broken stream: %q, oa2 hits %d", r.body, e.oa2.hits.Load()-before)
	}
	if rec := e.records(2)[1]; rec["error_class"] != errStreamBroken {
		t.Errorf("broken record: %v", rec)
	}
}

func TestClientDisconnectCancelsBackend(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	cancelled := make(chan time.Time, 1)
	e.oa1.set(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for {
			w.Write([]byte("data: tick\n\n"))
			rc.Flush()
			select {
			case <-r.Context().Done():
				cancelled <- time.Now()
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", e.ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"songbird","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+e.key)
	res, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	bufio.NewReader(res.Body).ReadString('\n')
	gone := time.Now()
	cancel()
	res.Body.Close()
	select {
	case at := <-cancelled:
		if at.Sub(gone) > time.Second {
			t.Errorf("backend cancelled %v after the client left", at.Sub(gone))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("backend request not cancelled after the client left")
	}
	if rec := e.records(1)[0]; rec["error_class"] != "client_closed" {
		t.Errorf("record: %v", rec)
	}
}

func TestStreamWithHugeLine(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	huge := "data: {\"pad\":\"" + strings.Repeat("y", 6<<20) + "\"}\n\n"
	tail := "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":9}}\n\n"
	e.oa1.set(sse("data: {\"a\":1}\n\n", huge[:1<<20], huge[1<<20:], tail))
	r := e.do("POST", "/v1/chat/completions", `{"model":"songbird","stream":true}`, e.bearer()...)
	want := "data: {\"a\":1}\n\n" + huge + tail
	if len(r.body) != len(want) || string(r.body) != want {
		t.Fatalf("huge stream: got %d bytes, want %d", len(r.body), len(want))
	}
	if rec := e.records(1)[0]; rec["tokens_in"] != float64(8) || rec["error_class"] != nil {
		t.Errorf("record: %v", rec)
	}
}

func TestFallbackMatrix(t *testing.T) {
	t.Parallel()
	type tc struct {
		name       string
		closed     bool
		handler    http.HandlerFunc
		model      string
		wantStatus int
		wantOA2    bool
		reasonPart string
	}
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}
	cases := []tc{
		{"refused allowed", true, nil, "songbird", 200, true, "oa1/m1 could not be reached; fell back to oa2/m2"},
		{"refused none", true, nil, "strict", 502, false, "oa1/m1 could not be reached; no target left"},
		{"timeout allowed", false, slow, "songbird", 200, true, "oa1/m1 gave no first byte within 200ms; fell back to oa2/m2"},
		{"timeout none", false, slow, "strict", 504, false, "no first byte"},
		{"429 allowed", false, jsonReply(429, `{"error":"slow down"}`), "songbird", 200, true, "oa1/m1 answered 429; fell back"},
		{"429 none", false, jsonReply(429, `{"error":"slow down"}`), "strict", 429, false, `rule "strict": oa1 only`},
		{"500 allowed", false, jsonReply(500, `{}`), "songbird", 200, true, "oa1/m1 answered 500"},
		{"503 none", false, jsonReply(503, `{}`), "strict", 503, false, "oa1 only"},
		{"400 never", false, jsonReply(400, `{"error":"bad"}`), "songbird", 400, false, "local first"},
		{"401 never", false, jsonReply(401, `{"error":"no"}`), "songbird", 401, false, "local first"},
		{"404 never", false, jsonReply(404, `{"error":"no"}`), "songbird", 404, false, "local first"},
		{"200 refusal passes", false, jsonReply(200, `{"refusal":"no"}`), "songbird", 200, false, "local first"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			urls := map[string]string{}
			if c.closed {
				urls["{OA1}"] = closedURL(t)
			}
			e := newRelay(t, func(cfg *config.Config) { cfg.Timeouts.FirstByte = config.Duration(200 * time.Millisecond) }, urls)
			if c.handler != nil {
				e.oa1.set(c.handler)
			}
			r := e.do("POST", "/v1/chat/completions", `{"model":"`+c.model+`"}`, e.bearer()...)
			if r.status != c.wantStatus {
				t.Errorf("status %d, want %d (%s)", r.status, c.wantStatus, r.body)
			}
			if (e.oa2.hits.Load() > 0) != c.wantOA2 {
				t.Errorf("oa2 hit = %v", e.oa2.hits.Load() > 0)
			}
			if !strings.Contains(r.header.Get(HeaderReason), c.reasonPart) {
				t.Errorf("reason %q lacks %q", r.header.Get(HeaderReason), c.reasonPart)
			}
			rec := e.records(1)[0]
			if c.wantOA2 {
				if r.header.Get(HeaderBackend) != "oa2" || rec["backend"] != "oa2" || fmt.Sprint(rec["fell_back_from"]) != "[oa1]" {
					t.Errorf("fallback headers/record: %v %v", r.header.Get(HeaderBackend), rec)
				}
			}
			if c.wantStatus >= 502 && c.wantStatus != 503 {
				var m map[string]any
				json.Unmarshal(r.body, &m)
				if m["error"] == nil || r.header.Get(HeaderBackend) != "oa1" {
					t.Errorf("gateway error not shaped: %s", r.body)
				}
			}
		})
	}
}

func TestAllTargetsFailAnthropicShape(t *testing.T) {
	t.Parallel()
	e := newRelay(t, func(c *config.Config) {
		c.Routing.Rules[2].Targets = append(c.Routing.Rules[2].Targets, config.Target{Backend: "an1", Model: "a1"})
	}, map[string]string{"{AN1}": closedURL(t)})
	r := e.do("POST", "/v1/messages", `{"model":"claude"}`, "x-api-key", e.key)
	var m map[string]any
	json.Unmarshal(r.body, &m)
	if r.status != 502 || m["type"] != "error" || !strings.Contains(fmt.Sprint(m["error"]), "could not be reached") {
		t.Errorf("%d %s", r.status, r.body)
	}
}

func TestRestingAndRecovery(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	e.oa1.set(jsonReply(500, `{}`))
	for range 2 { // backend_failures: 2
		e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, e.bearer()...)
	}
	if !e.backends.Resting("oa1") {
		t.Fatal("oa1 not resting after 2 failures")
	}
	hits := e.oa1.hits.Load()
	r := e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, e.bearer()...)
	if r.status != 200 || r.header.Get(HeaderBackend) != "oa2" || e.oa1.hits.Load() != hits {
		t.Errorf("resting backend not skipped: %d %s hits %d", r.status, r.header.Get(HeaderBackend), e.oa1.hits.Load()-hits)
	}
	if !strings.Contains(r.header.Get(HeaderReason), "oa1 is resting") {
		t.Errorf("reason does not say oa1 is resting: %q", r.header.Get(HeaderReason))
	}
	// The only allowed target is still tried while resting.
	r = e.do("POST", "/v1/chat/completions", `{"model":"strict"}`, e.bearer()...)
	if e.oa1.hits.Load() != hits+1 || r.status != 500 {
		t.Errorf("only target not tried: %d", r.status)
	}
	// After the cooldown it is tried again, and a success clears it.
	e.clock.Add(31 * time.Second)
	e.oa1.set(jsonReply(200, `{}`))
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, e.bearer()...)
	if r.header.Get(HeaderBackend) != "oa1" || e.backends.Resting("oa1") {
		t.Errorf("no recovery: %s", r.header.Get(HeaderBackend))
	}
}

func TestRoutingThroughGateway(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	r := e.do("POST", "/v1/chat/completions", `{"model":"gpt-unknown"}`, e.bearer()...)
	if r.status != 404 || !strings.Contains(string(r.body), `no route for model \"gpt-unknown\"`) {
		t.Errorf("unknown model: %d %s", r.status, r.body)
	}
	r = e.do("POST", "/v1/messages", `{"model":"nope"}`, "x-api-key", e.key)
	if r.status != 404 || !strings.Contains(string(r.body), `"not_found_error"`) {
		t.Errorf("unknown model anthropic: %d %s", r.status, r.body)
	}
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, append(e.bearer(), HeaderTask, "deploy")...)
	if r.status != 400 {
		t.Errorf("bad task: %d", r.status)
	}
	for _, b := range []string{`[]`, `{"model":3}`, `{"model":"a","model":"b"}`, `not json`} {
		if r := e.do("POST", "/v1/chat/completions", b, e.bearer()...); r.status != 400 {
			t.Errorf("body %s: %d", b, r.status)
		}
	}
	r = e.do("POST", "/v1/chat/completions", `{"model":"oa2/m2"}`, append(e.bearer(), HeaderRepo, "svc", HeaderTask, "build")...)
	_, body := e.oa2.got()
	if r.status != 200 || r.header.Get(HeaderRule) != "direct" || string(body) != `{"model":"m2"}` {
		t.Errorf("direct: %d %s %s", r.status, r.header.Get(HeaderRule), body)
	}
	recs := e.records(8)
	if recs[0]["error_class"] != errNoRoute || recs[7]["repo"] != "svc" || recs[7]["task"] != "build" {
		t.Errorf("records: %v / %v", recs[0], recs[7])
	}
}

func TestRoutingTableThroughGateway(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := dir + "/table.json"
	writeFileT(t, path, `{"version":1,"generated":"2026-12-01T00:00:00Z","source":"test",
	 "cells":[{"repo":"payments-api","task":"build","target":{"backend":"oa2","model":"m2"},"evidence":"passed 9 of 10 build tasks"}]}`)
	e := newRelay(t, func(c *config.Config) { c.Routing.TableFile = path }, nil)
	r := e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, append(e.bearer(), HeaderRepo, "payments-api", HeaderTask, "build")...)
	if r.header.Get(HeaderBackend) != "oa2" || !strings.HasPrefix(r.header.Get(HeaderReason), "table: passed 9 of 10 build tasks") {
		t.Errorf("table hit: %s %q", r.header.Get(HeaderBackend), r.header.Get(HeaderReason))
	}
	r = e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, append(e.bearer(), HeaderRepo, "other", HeaderTask, "build")...)
	if r.header.Get(HeaderBackend) != "oa1" {
		t.Errorf("table miss: %s", r.header.Get(HeaderBackend))
	}
}

func TestCountTokensPassthrough(t *testing.T) {
	t.Parallel()
	e := newRelay(t, nil, nil)
	e.an1.set(jsonReply(200, `{"input_tokens":17}`))
	r := e.do("POST", "/v1/messages/count_tokens", `{"model":"claude","messages":[]}`, "x-api-key", e.key)
	req, _ := e.an1.got()
	if r.status != 200 || string(r.body) != `{"input_tokens":17}` || req.URL.Path != "/v1/messages/count_tokens" || r.header.Get(HeaderEstimate) != "" {
		t.Errorf("count_tokens: %d %s %s", r.status, r.body, req.URL.Path)
	}
	if rec := e.records(1)[0]; rec["tokens_in"] != float64(17) || rec["relay_mode"] != "passthrough" {
		t.Errorf("record: %v", rec)
	}
}

func TestResponseTooLarge(t *testing.T) {
	t.Parallel()
	e := newRelay(t, func(c *config.Config) { c.Limits.MaxResponseBytes = 100 }, nil)
	e.oa1.set(jsonReply(200, `{"x":"`+strings.Repeat("z", 200)+`"}`))
	r := e.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, e.bearer()...)
	if r.status != 502 || e.records(1)[0]["error_class"] != errTooLarge {
		t.Errorf("%d %s", r.status, r.body)
	}
}

func TestCanaryWithRelay(t *testing.T) {
	t.Parallel()
	const prompt = "CANARY-PROMPT-51c2"
	const completion = "CANARY-COMPLETION-9be0"
	e := newRelay(t, nil, nil)
	e.oa1.set(sse(`data: {"choices":[{"delta":{"content":"`+completion+`"}}]}`+"\n\n", "data: [DONE]\n\n"))
	e.an1.set(jsonReply(200, `{"content":[{"type":"text","text":"`+completion+`"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	body := `{"model":"songbird","stream":true,"messages":[{"role":"user","content":"` + prompt + `"}],"tools":[{"name":"t","input_schema":{"x":"` + prompt + `"}}]}`
	r := e.do("POST", "/v1/chat/completions", body, append(e.bearer(), "x-custom", prompt)...)
	if !strings.Contains(string(r.body), completion) {
		t.Fatal("completion not relayed")
	}
	e.do("POST", "/v1/messages", strings.Replace(body, "songbird", "claude", 1), "x-api-key", e.key)
	e.do("POST", "/v1/chat/completions", `{"model":"`+prompt+`"}`, e.bearer()...) // unknown model: echoed only to the client
	e.records(3)
	_, secret, _ := strings.Cut(e.key[3:], "_")
	for name, out := range map[string]string{"logs": e.logs.String(), "records": e.recs.String()} {
		for _, bad := range []string{completion, secret, oaCred, anCred} {
			if strings.Contains(out, bad) {
				t.Errorf("%s contain %q", name, bad)
			}
		}
		if strings.Contains(out, prompt) && !strings.Contains(out, `"model_asked":"`+prompt) {
			t.Errorf("%s contain the prompt", name)
		}
	}
}

// 300 streaming requests at once, from 10 keys with a limit of 16 each.
func TestLoadConcurrentStreams(t *testing.T) {
	e := newRelay(t, nil, nil)
	baseline := runtime.NumGoroutine()
	var mu sync.Mutex
	inflight, maxInflight := map[string]int{}, map[string]int{}
	e.oa1.set(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var b struct{ User string }
		json.Unmarshal(body, &b)
		mu.Lock()
		inflight[b.User]++
		maxInflight[b.User] = max(maxInflight[b.User], inflight[b.User])
		mu.Unlock()
		defer func() { mu.Lock(); inflight[b.User]--; mu.Unlock() }()
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := range 5 {
			fmt.Fprintf(w, "data: {\"id\":\"c\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
			rc.Flush()
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Fprint(w, "data: {\"id\":\"c\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	keysList := []string{e.key}
	for i := 1; i < 10; i++ {
		k, _, _ := keysCreate(t, e.harness, fmt.Sprintf("k%d", i))
		keysList = append(keysList, k)
	}
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 300}}
	var ok, limited, bad atomic.Int64
	var wg sync.WaitGroup
	want := ""
	for i := range 5 {
		want += fmt.Sprintf("data: {\"id\":\"c\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%d\"}}]}\n\n", i)
	}
	want += "data: {\"id\":\"c\",\"model\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	// Half the requests come from an Anthropic-style client, so they are
	// translated to the same OpenAI-style backend and back.
	wantTranslated := `"text":"01234"`
	var translated atomic.Int64
	for i := range 300 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := keysList[i%10]
			path, body := "/v1/chat/completions", fmt.Sprintf(`{"model":"songbird","stream":true,"user":"u%d"}`, i%10)
			if i%2 == 1 {
				path = "/v1/messages"
				body = fmt.Sprintf(`{"model":"songbird","stream":true,"max_tokens":10,"metadata":{"user_id":"u%d"},"messages":[{"role":"user","content":"hi"}]}`, i%10)
			}
			req, _ := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			res, err := client.Do(req)
			if err != nil {
				bad.Add(1)
				return
			}
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			switch {
			case res.StatusCode == 200 && i%2 == 0 && string(b) == want:
				ok.Add(1)
			case res.StatusCode == 200 && i%2 == 1 && strings.Contains(joinTextDeltas(b), wantTranslated) &&
				strings.HasSuffix(string(b), "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"):
				ok.Add(1)
				translated.Add(1)
			case res.StatusCode == 429:
				limited.Add(1)
			default:
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 || ok.Load() == 0 || translated.Load() == 0 || ok.Load()+limited.Load() != 300 {
		t.Errorf("ok %d, limited %d, bad %d", ok.Load(), limited.Load(), bad.Load())
	}
	for u, m := range maxInflight {
		if m > e.cfg.Limits.MaxConcurrentPerKey {
			t.Errorf("key %s had %d streams at once at the backend, limit %d", u, m, e.cfg.Limits.MaxConcurrentPerKey)
		}
	}
	if n := len(e.records(300)); n != 300 {
		t.Errorf("records %d", n)
	}
	if len(e.srv.conc.n) != 0 {
		t.Errorf("concurrency slots leaked: %v", e.srv.conc.n)
	}
	client.CloseIdleConnections()
	e.backends.CloseIdle()
	e.ts.CloseClientConnections()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline+5 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > baseline+5 {
		t.Errorf("goroutines %d, baseline %d", n, baseline)
	}
	t.Logf("ok %d (translated %d), limited %d", ok.Load(), translated.Load(), limited.Load())
}

// joinTextDeltas concatenates the text of an Anthropic-style stream.
func joinTextDeltas(b []byte) string {
	var text strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		var ev struct {
			Delta struct{ Text string }
		}
		if d, ok := strings.CutPrefix(line, "data: "); ok && json.Unmarshal([]byte(d), &ev) == nil {
			text.WriteString(ev.Delta.Text)
		}
	}
	return `"text":"` + text.String() + `"`
}
