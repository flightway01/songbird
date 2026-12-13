package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

func TestParseBodyAndSplice(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, in, want string
		stream         bool
	}{
		{"plain", `{"model":"songbird","x":1}`, `{"model":"local-m","x":1}`, false},
		{"whitespace and order", " {\n \"a\" : [1,2] ,\t\"model\" :  \"songbird\" , \"stream\":true }\n\n", " {\n \"a\" : [1,2] ,\t\"model\" :  \"local-m\" , \"stream\":true }\n\n", true},
		{"escaped quotes", `{"note":"say \"model\": \"x\"","model":"songbird"}`, `{"note":"say \"model\": \"x\"","model":"local-m"}`, false},
		{"nested model key", `{"meta":{"model":"inner"},"model":"songbird","tools":[{"model":"t"}]}`, `{"meta":{"model":"inner"},"model":"local-m","tools":[{"model":"t"}]}`, false},
		{"unicode", `{"text":"héllo — 世界 \u00e9","model":"songbird"}`, `{"text":"héllo — 世界 \u00e9","model":"local-m"}`, false},
		{"large numbers", `{"seed":123456789012345678901234567890,"t":1.0e-400,"model":"songbird","n":-0.0}`, `{"seed":123456789012345678901234567890,"t":1.0e-400,"model":"local-m","n":-0.0}`, false},
		{"escaped key", `{"mod\u0065l":"songbird"}`, `{"mod\u0065l":"local-m"}`, false},
		{"stream false", `{"model":"songbird","stream":false}`, `{"model":"local-m","stream":false}`, false},
		{"stream not bool", `{"model":"songbird","stream":"yes"}`, `{"model":"local-m","stream":"yes"}`, false},
	}
	for _, c := range cases {
		b, err := ParseBody([]byte(c.in))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if b.Model != "songbird" || b.Stream != c.stream {
			t.Errorf("%s: model %q stream %v", c.name, b.Model, b.Stream)
		}
		if got := string(b.WithModel("local-m")); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
	b, _ := ParseBody([]byte(`{"model":"a"}`))
	if got := string(b.WithModel(`we"ird<&>`)); got != `{"model":"we\"ird<&>"}` {
		t.Errorf("model encoding: %s", got)
	}
}

func TestParseBodyRejects(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		``, `[]`, `"model"`, `{}`, `{"model":1}`, `{"model":null}`, `{"model":"a","model":"b"}`,
		`{"model":"a","stream":true,"stream":false}`, `{"model":"a"`, `{"model":"a"} {}`, `{"x":{"model":"a"}}`,
	} {
		if _, err := ParseBody([]byte(in)); !errors.Is(err, ErrBadBody) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestUsageFromBody(t *testing.T) {
	t.Parallel()
	u := UsageFromBody([]byte(`{"id":"x","usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`))
	if *u.In != 11 || *u.Out != 7 {
		t.Errorf("openai: %v %v", *u.In, *u.Out)
	}
	u = UsageFromBody([]byte(`{"type":"message","usage":{"input_tokens":5,"output_tokens":3}}`))
	if *u.In != 5 || *u.Out != 3 {
		t.Error("anthropic")
	}
	u = UsageFromBody([]byte(`{"input_tokens":42}`))
	if *u.In != 42 || u.Out != nil {
		t.Error("count_tokens")
	}
	if u := UsageFromBody([]byte(`{"choices":[]}`)); u.In != nil || u.Out != nil {
		t.Error("no usage should stay nil")
	}
	if u := UsageFromBody([]byte(`{"usage": broken`)); u.In != nil {
		t.Error("broken JSON")
	}
}

func TestStreamSniffer(t *testing.T) {
	t.Parallel()
	anth := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":12,\"output_tokens\":1}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hi\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":9}}\n\n"
	var s StreamSniffer
	// Feed in awkward pieces.
	for i := 0; i < len(anth); i += 7 {
		s.Write([]byte(anth[i:min(i+7, len(anth))]))
	}
	if s.In == nil || *s.In != 12 || *s.Out != 9 {
		t.Errorf("anthropic stream usage: %v %v", s.In, s.Out)
	}
	oa := "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":null}\r\n\r\n" +
		"data: " + `{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4}}` + "\n\ndata: [DONE]\n\n"
	var s2 StreamSniffer
	s2.Write([]byte(oa))
	if *s2.In != 3 || *s2.Out != 4 {
		t.Error("openai stream usage")
	}
	// A line of several megabytes is skipped whole; what follows still counts.
	var s3 StreamSniffer
	huge := "data: {\"usage\":{\"prompt_tokens\":999}," + `"pad":"` + strings.Repeat("x", 5<<20) + "\"}\n"
	n, err := s3.Write([]byte(huge))
	if n != len(huge) || err != nil {
		t.Fatal("sniffer must accept every byte")
	}
	s3.Write([]byte("data: {\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n"))
	if *s3.In != 1 || *s3.Out != 2 {
		t.Errorf("after a huge line: %v", *s3.In)
	}
	if len(s3.line) > maxSniffLine {
		t.Error("sniffer kept a huge line")
	}
}

func testConfig(t *testing.T, mutate func(*config.Config)) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(`
backends:
  - {id: oa, kind: openai, base_url: "http://127.0.0.1:1/v1", where: own, models: [m], credential_env: OA_KEY}
  - {id: an, kind: anthropic, base_url: "http://127.0.0.1:1", where: frontier, models: [m], credential_env: AN_KEY}
`))
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(c)
	}
	if errs := c.Validate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	return c
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestCredentials(t *testing.T) {
	t.Parallel()
	_, err := NewSet(Options{Config: testConfig(t, nil), Getenv: env(map[string]string{"OA_KEY": "x"})})
	if err == nil || !strings.Contains(err.Error(), `backend "an"`) || !strings.Contains(err.Error(), "AN_KEY") {
		t.Errorf("missing env: %v", err)
	}
	_, err = NewSet(Options{Config: testConfig(t, nil), Getenv: env(map[string]string{"OA_KEY": " \n", "AN_KEY": "y"})})
	if err == nil || !strings.Contains(err.Error(), `backend "oa"`) {
		t.Errorf("blank env: %v", err)
	}
	dir := t.TempDir()
	f := filepath.Join(dir, "k")
	os.WriteFile(f, []byte("  secret-from-file\n"), 0o600)
	c := testConfig(t, func(c *config.Config) {
		c.Backends[0].CredentialEnv, c.Backends[0].CredentialFile = "", f
		c.Backends[1].CredentialEnv, c.Backends[1].CredentialFile = "", filepath.Join(dir, "missing")
	})
	if _, err := NewSet(Options{Config: c}); err == nil || strings.Contains(err.Error(), "secret-from-file") {
		t.Errorf("missing file: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "missing"), []byte("\n"), 0o600)
	if _, err := NewSet(Options{Config: c}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty file: %v", err)
	}
	os.WriteFile(filepath.Join(dir, "missing"), []byte("k2"), 0o600)
	s, err := NewSet(Options{Config: c})
	if err != nil {
		t.Fatal(err)
	}
	if cl, _ := s.Client("oa"); cl.cred != "secret-from-file" {
		t.Errorf("file credential not trimmed: %q", cl.cred)
	}
}

// echo records what a backend received.
type echo struct {
	mu     sync.Mutex
	header http.Header
	body   []byte
	path   string
}

func (e *echo) handler(status int, respHeader map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		e.header, e.body, e.path = r.Header.Clone(), b, r.URL.Path
		e.mu.Unlock()
		for k, v := range respHeader {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		w.Write([]byte(`{"ok":true}`))
	}
}

func TestDoHeadersAndPaths(t *testing.T) {
	t.Parallel()
	e := &echo{}
	ts := httptest.NewServer(e.handler(200, map[string]string{"Content-Type": "application/json", "Request-Id": "up-1", "Set-Cookie": "a=b", "X-Other": "1"}))
	defer ts.Close()
	c := testConfig(t, func(c *config.Config) {
		c.Backends[0].BaseURL = ts.URL + "/v1/"
		c.Backends[1].BaseURL = ts.URL
	})
	s, err := NewSet(Options{Config: c, Getenv: env(map[string]string{"OA_KEY": "oa-cred", "AN_KEY": "an-cred"}), UserAgent: "songbird/test"})
	if err != nil {
		t.Fatal(err)
	}
	in := http.Header{}
	in.Set("Authorization", "Bearer client-key")
	in.Set("X-Api-Key", "client-key")
	in.Set("Cookie", "session=1")
	in.Set("Content-Type", "application/json; charset=utf-8")
	in.Set("Accept", "text/event-stream")
	in.Set("Idempotency-Key", "idem")
	in.Set("Anthropic-Beta", "b1")
	in.Set("X-Forwarded-For", "1.2.3.4")
	in.Set("User-Agent", "client/1")

	oa, _ := s.Client("oa")
	resp, err := oa.Do(context.Background(), ChatCompletions, []byte(`{"model":"m"}`), in)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if e.path != "/v1/chat/completions" || string(e.body) != `{"model":"m"}` {
		t.Errorf("openai path/body: %s %s", e.path, e.body)
	}
	if got := e.header.Get("Authorization"); got != "Bearer oa-cred" {
		t.Errorf("openai auth: %q", got)
	}
	for _, k := range []string{"X-Api-Key", "Cookie", "X-Forwarded-For", "Anthropic-Beta", "Anthropic-Version"} {
		if e.header.Get(k) != "" {
			t.Errorf("openai backend got %s", k)
		}
	}
	if e.header.Get("User-Agent") != "songbird/test" || e.header.Get("Idempotency-Key") != "idem" ||
		e.header.Get("Accept") != "text/event-stream" || e.header.Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("forwarded headers: %v", e.header)
	}

	an, _ := s.Client("an")
	resp, err = an.Do(context.Background(), Messages, []byte(`{}`), in)
	if err != nil {
		t.Fatal(err)
	}
	out := http.Header{}
	CopyResponseHeaders(out, resp.Header)
	resp.Body.Close()
	if e.path != "/v1/messages" || e.header.Get("X-Api-Key") != "an-cred" || e.header.Get("Authorization") != "" ||
		e.header.Get("Anthropic-Version") != config.DefaultAnthropicVersion || e.header.Get("Anthropic-Beta") != "b1" || e.header.Get("Cookie") != "" {
		t.Errorf("anthropic: %s %v", e.path, e.header)
	}
	if len(out) != 2 || out.Get(UpstreamRequestIDHeader) != "up-1" || out.Get("Content-Type") != "application/json" {
		t.Errorf("headers back: %v", out)
	}
	in.Set("Anthropic-Version", "2023-06-01")
	in.Del("Content-Type")
	resp, _ = an.Do(context.Background(), CountTokens, []byte(`{}`), in)
	resp.Body.Close()
	if e.path != "/v1/messages/count_tokens" || e.header.Get("Anthropic-Version") != "2023-06-01" || e.header.Get("Content-Type") != "application/json" {
		t.Errorf("count_tokens: %s %v", e.path, e.header)
	}
}

func TestRedirectRefused(t *testing.T) {
	t.Parallel()
	var hits sync.Map
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Store("other", r.Header.Get("X-Api-Key"))
	}))
	defer other.Close()
	red := httptest.NewServer(http.RedirectHandler(other.URL+"/steal", http.StatusTemporaryRedirect))
	defer red.Close()
	c := testConfig(t, func(c *config.Config) { c.Backends[1].BaseURL = red.URL })
	s, _ := NewSet(Options{Config: c, Getenv: env(map[string]string{"OA_KEY": "a", "AN_KEY": "an-cred"})})
	an, _ := s.Client("an")
	if _, err := an.Do(context.Background(), Messages, []byte(`{}`), http.Header{}); !errors.Is(err, ErrRedirect) {
		t.Errorf("redirect: %v", err)
	}
	if _, ok := hits.Load("other"); ok {
		t.Error("the redirect was followed")
	}
}

func TestTimeouts(t *testing.T) {
	t.Parallel()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	c := testConfig(t, func(c *config.Config) {
		c.Backends[0].BaseURL = slow.URL
		c.Timeouts.FirstByte = config.Duration(100 * time.Millisecond)
	})
	s, _ := NewSet(Options{Config: c, Getenv: env(map[string]string{"OA_KEY": "a", "AN_KEY": "b"})})
	oa, _ := s.Client("oa")
	start := time.Now()
	_, err := oa.Do(context.Background(), ChatCompletions, []byte(`{}`), http.Header{})
	if err == nil || time.Since(start) > time.Second {
		t.Errorf("first-byte timeout: %v after %v", err, time.Since(start))
	}
	s.CloseIdle()
}

func TestHealth(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	h := newHealth(3, 30*time.Second, func() time.Time { return now })
	h.report("a", false)
	h.report("a", false)
	h.report("a", true) // a success clears the count
	h.report("a", false)
	h.report("a", false)
	if h.resting("a") {
		t.Fatal("rested after a cleared count")
	}
	h.report("a", false)
	if !h.resting("a") {
		t.Fatal("not resting after 3 failures")
	}
	now = now.Add(29 * time.Second)
	if !h.resting("a") {
		t.Error("rest ended early")
	}
	now = now.Add(time.Second)
	if h.resting("a") || h.resting("b") {
		t.Error("rest did not end")
	}
}

func TestEndpointPathsAndBackend(t *testing.T) {
	t.Parallel()
	if ChatCompletions.path() != "/chat/completions" || Messages.path() != "/v1/messages" || CountTokens.path() != "/v1/messages/count_tokens" {
		t.Error("paths")
	}
	s, _ := NewSet(Options{Config: testConfig(t, nil), Getenv: env(map[string]string{"OA_KEY": "a", "AN_KEY": "b"})})
	c, ok := s.Client("oa")
	if !ok || c.Backend().ID != "oa" {
		t.Error("Client/Backend")
	}
	if _, ok := s.Client("none"); ok {
		t.Error("unknown client")
	}
	if s.Resting("oa") {
		t.Error("fresh backend resting")
	}
	s.Report("oa", true)
}

func TestUpstreamIDFiltered(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"req_011CabcXYZ":         "req_011CabcXYZ",
		"a.b:c-d":                "a.b:c-d",
		"x\r\nSet-Cookie: a=b":   "",
		"<script>":               "",
		strings.Repeat("a", 129): "",
		"id with space":          "",
	} {
		src := http.Header{"X-Request-Id": {in}}
		dst := http.Header{}
		CopyResponseHeaders(dst, src)
		if got := dst.Get(UpstreamRequestIDHeader); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
