package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/keys"
)

func TestHealthAndReady(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	for _, p := range []string{"/healthz", "/readyz"} {
		r := h.do("GET", p, "")
		if r.status != 200 || r.header.Get(apierr.HeaderRequestID) == "" {
			t.Errorf("%s: %d %v", p, r.status, r.header)
		}
	}
	if r := h.do("GET", "/readyz", ""); string(r.body) != "{\"status\":\"ready\"}\n" {
		t.Errorf("readyz body %q", r.body)
	}
	h.srv.draining.Store(true)
	if r := h.do("GET", "/readyz", ""); r.status != 503 || string(r.body) != "{\"status\":\"not ready\"}\n" {
		t.Errorf("draining readyz: %d %q", r.status, r.body)
	}
	if r := h.do("POST", "/healthz", ""); r.status != 405 {
		t.Errorf("POST healthz: %d", r.status)
	}
	h.store.Close()
	h.srv.draining.Store(false)
	if r := h.do("GET", "/readyz", ""); r.status != 503 {
		t.Errorf("readyz with storage closed: %d", r.status)
	}
	if got := h.recs.String(); got != "" {
		t.Errorf("health probes were recorded: %q", got)
	}
}

func TestModels(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	r := h.do("GET", "/v1/models", "")
	if r.status != 401 {
		t.Fatalf("no key: %d", r.status)
	}
	if e, _ := r.json(t)["error"].(map[string]any); e["message"] != "invalid API key" || e["code"] != "invalid_api_key" {
		t.Errorf("no key body: %s", r.body)
	}
	if r := h.do("GET", "/v1/models", "", "Authorization", "Bearer sb_bad"); r.status != 401 {
		t.Errorf("bad key: %d", r.status)
	}
	r = h.do("GET", "/v1/models", "", h.bearer()...)
	if r.status != 200 {
		t.Fatalf("good key: %d %s", r.status, r.body)
	}
	data := r.json(t)["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["id"] != "songbird" {
		t.Errorf("models without allow_direct: %s", r.body)
	}

	h2 := newHarness(t, func(c *config.Config) { c.Routing.AllowDirect = true }, Handlers{})
	r = h2.do("GET", "/v1/models", "", "x-api-key", h2.key)
	m := r.json(t)
	var ids []string
	for _, d := range m["data"].([]any) {
		ids = append(ids, d.(map[string]any)["id"].(string))
	}
	if strings.Join(ids, ",") != "songbird,local/m1,frontier/big" || m["object"] != "list" || m["last_id"] != "frontier/big" {
		t.Errorf("models with allow_direct: %s", r.body)
	}
}

func TestAuthFailures(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	ctx := context.Background()
	now := time.Now()
	revoked, rk, _ := keys.Create(ctx, h.store, keys.CreateParams{Name: "r"}, now)
	if err := h.store.RevokeKey(ctx, rk.ID, now); err != nil {
		t.Fatal(err)
	}
	expired, _, _ := keys.Create(ctx, h.store, keys.CreateParams{Name: "e", TTL: time.Millisecond}, now.Add(-time.Hour))
	id, secret, _ := keys.Parse(h.key)
	wrong := keys.Prefix + id + "_" + strings.Repeat("a", len(secret))
	unknown := keys.Prefix + strings.Repeat("q", keys.IDLen) + "_" + secret

	cases := []struct {
		name, key, class string
	}{
		{"missing", "", "auth_missing"},
		{"malformed", "not-a-key", "auth_malformed"},
		{"unknown", unknown, "auth_unknown_key"},
		{"wrong", wrong, "auth_wrong_secret"},
		{"revoked", revoked, "auth_revoked"},
		{"expired", expired, "auth_expired"},
	}
	type form struct {
		name    string
		headers func(k string) []string
	}
	forms := []form{
		{"bearer", func(k string) []string { return []string{"Authorization", "Bearer " + k} }},
		{"x-api-key", func(k string) []string { return []string{"x-api-key", k} }},
	}
	bodies := map[string]string{}
	n := 0
	for _, c := range cases {
		for _, f := range forms {
			for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
				var hdrs []string
				if c.key != "" {
					hdrs = f.headers(c.key)
				}
				r := h.do("POST", path, `{"model":"songbird"}`, hdrs...)
				n++
				if r.status != 401 {
					t.Errorf("%s/%s/%s: status %d", c.name, f.name, path, r.status)
					continue
				}
				// Same body whatever the cause, apart from the request id.
				body := strings.Replace(string(r.body), r.header.Get(apierr.HeaderRequestID), "ID", 1)
				if prev, ok := bodies[path]; ok && prev != body {
					t.Errorf("%s/%s/%s: body differs: %s vs %s", c.name, f.name, path, body, prev)
				}
				bodies[path] = body
				rec := h.records(n)[n-1]
				if rec["error_class"] != c.class || rec["status"] != float64(401) {
					t.Errorf("%s/%s/%s: record %v", c.name, f.name, path, rec)
				}
				if c.name == "wrong" && rec["key_id"] != id {
					t.Errorf("wrong secret should record the key id: %v", rec)
				}
			}
		}
	}
	if !strings.Contains(bodies["/v1/messages"], `"authentication_error"`) || !strings.Contains(bodies["/v1/chat/completions"], `"invalid_api_key"`) {
		t.Errorf("bodies not protocol-shaped: %v", bodies)
	}
	// A non-bearer Authorization header is malformed, not missing.
	r := h.do("GET", "/v1/models", "", "Authorization", "Basic abc")
	if r.status != 401 || h.records(n + 1)[n]["error_class"] != "auth_malformed" {
		t.Errorf("basic auth: %d", r.status)
	}
	// Bearer scheme is case-insensitive, and x-api-key is used beside a non-bearer Authorization.
	if r := h.do("GET", "/v1/models", "", "Authorization", "bearer "+h.key); r.status != 200 {
		t.Errorf("lowercase bearer: %d", r.status)
	}
	if r := h.do("GET", "/v1/models", "", "Authorization", "Basic x", "x-api-key", h.key); r.status != 200 {
		t.Errorf("x-api-key beside basic: %d", r.status)
	}
}

func TestStubsAndShapes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	r := h.do("POST", "/v1/chat/completions", `{"model":"songbird"}`, h.bearer()...)
	if r.status != 501 {
		t.Fatalf("chat: %d", r.status)
	}
	if e := r.json(t)["error"].(map[string]any); e["code"] != "not_implemented" {
		t.Errorf("chat body: %s", r.body)
	}
	for _, p := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		r = h.do("POST", p, `{"model":"songbird"}`, "x-api-key", h.key)
		m := r.json(t)
		if r.status != 501 || m["type"] != "error" || m["request_id"] != r.header.Get(apierr.HeaderRequestID) {
			t.Errorf("%s: %d %s", p, r.status, r.body)
		}
	}
	if r := h.do("GET", "/v1/chat/completions", "", h.bearer()...); r.status != 405 || r.header.Get("Allow") != "POST" {
		t.Errorf("GET chat: %d", r.status)
	}
	if r := h.do("GET", "/v1/nope", ""); r.status != 404 {
		t.Errorf("unknown path: %d", r.status)
	}
	recs := h.records(5)
	if recs[0]["error_class"] != "not_implemented" || recs[0]["protocol"] != "openai" || recs[1]["protocol"] != "anthropic" ||
		recs[0]["key_id"] != h.keyID || recs[0]["team"] != "team-a" || recs[0]["repo"] != "repo-a" {
		t.Errorf("records: %v", recs[:2])
	}
	if recs[4]["endpoint"] != "other" || recs[4]["error_class"] != "not_found" {
		t.Errorf("unknown path record: %v", recs[4])
	}
	if recs[0]["bytes_in"] != float64(len(`{"model":"songbird"}`)) || recs[0]["bytes_out"].(float64) == 0 {
		t.Errorf("byte counts: %v", recs[0])
	}
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) { c.Limits.MaxBodyBytes = 1024 }, Handlers{})
	big := strings.Repeat("x", 2000)
	// Declared length over the limit: refused before authentication.
	r := h.do("POST", "/v1/messages", big)
	if r.status != 413 || r.json(t)["error"].(map[string]any)["type"] != "request_too_large" {
		t.Errorf("declared: %d %s", r.status, r.body)
	}
	// Streamed body with no declared length: refused when read.
	req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", io.MultiReader(strings.NewReader(big)))
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.ContentLength = -1
	res, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Errorf("chunked: %d", res.StatusCode)
	}
	if r := h.do("POST", "/v1/chat/completions", strings.Repeat("x", 1000), h.bearer()...); r.status != 501 {
		t.Errorf("under limit: %d", r.status)
	}
	recs := h.records(3)
	for i := range 2 {
		if recs[i]["error_class"] != "body_too_large" || recs[i]["status"] != float64(413) {
			t.Errorf("record %d: %v", i, recs[i])
		}
	}
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) { c.Limits.RequestsPerMinutePerKey = 2 }, Handlers{})
	for i := range 2 {
		if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
			t.Fatalf("request %d: %d", i, r.status)
		}
	}
	r := h.do("POST", "/v1/messages", "{}", h.bearer()...)
	if r.status != 429 || r.header.Get("Retry-After") == "" || r.json(t)["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Errorf("third: %d %v %s", r.status, r.header, r.body)
	}
	// Another key has its own bucket.
	other, _, _ := keys.Create(context.Background(), h.store, keys.CreateParams{Name: "o"}, time.Now())
	if r := h.do("GET", "/v1/models", "", "x-api-key", other); r.status != 200 {
		t.Errorf("other key: %d", r.status)
	}
	if rec := h.records(4)[2]; rec["error_class"] != "rate_limited" || rec["status"] != float64(429) {
		t.Errorf("record: %v", rec)
	}
}

func TestRateLimiterUnit(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	l := newRateLimiter(60, func() time.Time { return now })
	for range 60 {
		if ok, _ := l.allow("a"); !ok {
			t.Fatal("burst refused")
		}
	}
	ok, wait := l.allow("a")
	if ok || wait <= 0 || wait > time.Second {
		t.Errorf("61st: %v %v", ok, wait)
	}
	now = now.Add(time.Second)
	if ok, _ := l.allow("a"); !ok {
		t.Error("refill after a second refused")
	}
	now = now.Add(time.Hour)
	l.sweep(now)
	if len(l.buckets) != 0 {
		t.Error("full bucket not swept")
	}
}

// blocker is a handler that waits until released, counting arrivals.
type blocker struct {
	arrived chan struct{}
	release chan struct{}
}

func newBlocker() *blocker {
	return &blocker{arrived: make(chan struct{}, 100), release: make(chan struct{})}
}

func (b *blocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Read the body first, as a real handler does: only then can net/http
	// notice that the client has gone away.
	if _, ok := ReadBody(w, r); !ok {
		return
	}
	b.arrived <- struct{}{}
	select {
	case <-b.release:
	case <-r.Context().Done():
		return
	}
	w.Write([]byte(`{"ok":true}`))
}

func TestConcurrencyLimit(t *testing.T) {
	t.Parallel()
	b := newBlocker()
	h := newHarness(t, func(c *config.Config) { c.Limits.MaxConcurrentPerKey = 1 }, Handlers{ChatCompletions: b})
	done := make(chan resp)
	go func() { done <- h.do("POST", "/v1/chat/completions", "{}", h.bearer()...) }()
	<-b.arrived
	r := h.do("POST", "/v1/chat/completions", "{}", h.bearer()...)
	if r.status != 429 || r.header.Get("Retry-After") != "1" {
		t.Errorf("second at once: %d", r.status)
	}
	close(b.release)
	if r := <-done; r.status != 200 {
		t.Errorf("first: %d", r.status)
	}
	if r := h.do("POST", "/v1/chat/completions", "{}", h.bearer()...); r.status != 200 {
		t.Errorf("after release: %d", r.status)
	}
	if n := len(h.srv.conc.n); n != 0 {
		t.Errorf("concurrency slots leaked: %d", n)
	}
	recs := h.records(3)
	var limited int
	for _, rec := range recs {
		if rec["error_class"] == "concurrency_limited" {
			limited++
		}
	}
	if limited != 1 {
		t.Errorf("concurrency_limited records = %d", limited)
	}
}

func TestRevocationWindow(t *testing.T) {
	t.Parallel()
	ttl := 300 * time.Millisecond
	h := newHarness(t, func(c *config.Config) { c.Limits.KeyCacheTTL = config.Duration(ttl) }, Handlers{})
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Fatal(r.status)
	}
	revokedAt := time.Now()
	if err := h.store.RevokeKey(context.Background(), h.keyID, revokedAt); err != nil {
		t.Fatal(err)
	}
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 && time.Since(revokedAt) < ttl {
		t.Errorf("inside the cache window the key should still work: %d", r.status)
	}
	time.Sleep(ttl + 50*time.Millisecond)
	r := h.do("GET", "/v1/models", "", h.bearer()...)
	if r.status != 401 {
		t.Errorf("after the cache window: %d", r.status)
	}
	recs := h.records(3)
	if recs[2]["error_class"] != "auth_revoked" {
		t.Errorf("record: %v", recs[2])
	}
}

func TestPanicRecovery(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{
		Messages: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }),
		ChatCompletions: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte("partial"))
			panic("late boom")
		}),
	})
	r := h.do("POST", "/v1/messages", "{}", h.bearer()...)
	m := r.json(t)
	if r.status != 500 || m["type"] != "error" || m["error"].(map[string]any)["type"] != "api_error" {
		t.Errorf("panic: %d %s", r.status, r.body)
	}
	// A panic after the response began cannot change the status; the record says so.
	req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+h.key)
	if res, err := h.ts.Client().Do(req); err == nil {
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	recs := h.records(2)
	if recs[0]["error_class"] != "panic" || recs[0]["status"] != float64(500) {
		t.Errorf("record: %v", recs[0])
	}
	if recs[1]["error_class"] != "panic" || recs[1]["status"] != float64(200) {
		t.Errorf("late panic record: %v", recs[1])
	}
	if !strings.Contains(h.logs.String(), "panic serving request") {
		t.Error("panic not logged")
	}
	// The server keeps serving.
	if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
		t.Errorf("after panic: %d", r.status)
	}
}

func TestExactlyOneRecordPerRequest(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) {
		c.Limits.MaxBodyBytes = 100
		c.Limits.RequestsPerMinutePerKey = 3
	}, Handlers{Messages: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("x") })})
	var ids []string
	add := func(r resp) { ids = append(ids, r.header.Get(apierr.HeaderRequestID)) }
	add(h.do("GET", "/v1/models", ""))                                               // 401
	add(h.do("POST", "/v1/chat/completions", strings.Repeat("x", 200)))              // 413
	add(h.do("GET", "/v1/models", "", h.bearer()...))                                // 200
	add(h.do("POST", "/v1/messages", "{}", h.bearer()...))                           // panic 500
	add(h.do("POST", "/v1/chat/completions", "{}", h.bearer()...))                   // 501
	add(h.do("POST", "/v1/chat/completions", "{}", h.bearer()...))                   // 429
	add(h.do("GET", "/healthz", ""))                                                 // not recorded
	add(h.do("DELETE", "/v1/models", "", "x-api-key", "sb_"+strings.Repeat("a", 3))) // 401
	time.Sleep(50 * time.Millisecond)
	recs := h.records(7)
	if len(recs) != 7 {
		t.Fatalf("records = %d, want 7", len(recs))
	}
	wantStatus := []float64{401, 413, 200, 500, 501, 429, 401}
	seen := map[string]bool{}
	for i, rec := range recs {
		id := rec["request_id"].(string)
		if seen[id] {
			t.Errorf("request id %s recorded twice", id)
		}
		seen[id] = true
		if rec["status"] != wantStatus[i] {
			t.Errorf("record %d status %v, want %v", i, rec["status"], wantStatus[i])
		}
	}
	for i, id := range ids {
		if id == "" {
			t.Errorf("response %d has no request id", i)
		}
		if i != 6 && !seen[id] {
			t.Errorf("response %d (%s) has no record", i, id)
		}
	}
}

func TestStreamingThroughMiddleware(t *testing.T) {
	t.Parallel()
	next := make(chan struct{})
	h := newHarness(t, nil, Handlers{ChatCompletions: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			if err := rc.Flush(); err != nil {
				t.Errorf("flush: %v", err)
				return
			}
			if i < 2 {
				select {
				case <-next:
				case <-r.Context().Done():
					return
				}
			}
		}
	})})
	req, _ := http.NewRequest("POST", h.ts.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+h.key)
	res, err := h.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	br := bufio.NewReader(res.Body)
	for i := range 3 {
		line, err := br.ReadString('\n')
		if err != nil || line != fmt.Sprintf("data: %d\n", i) {
			t.Fatalf("event %d: %q %v", i, line, err)
		}
		br.ReadString('\n')
		if i < 2 {
			next <- struct{}{} // the handler is blocked until we have read this event
		}
	}
	rec := h.records(1)[0]
	if rec["first_byte_ms"] == nil || rec["status"] != float64(200) || rec["bytes_out"] != float64(3*len("data: 0\n\n")) {
		t.Errorf("record: %v", rec)
	}
}

func TestClientDisconnectAndTimeout(t *testing.T) {
	t.Parallel()
	b := newBlocker()
	h := newHarness(t, func(c *config.Config) { c.Timeouts.Total = config.Duration(5 * time.Second) }, Handlers{ChatCompletions: b})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", h.ts.URL+"/v1/chat/completions", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+h.key)
	go func() { <-b.arrived; cancel() }()
	if _, err := h.ts.Client().Do(req); err == nil {
		t.Error("cancelled request succeeded")
	}
	if rec := h.records(1)[0]; rec["error_class"] != "client_closed" {
		t.Errorf("disconnect record: %v", rec)
	}

	h2 := newHarness(t, func(c *config.Config) { c.Timeouts.Total = config.Duration(100 * time.Millisecond) }, Handlers{
		Messages: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })})
	h2.do("POST", "/v1/messages", "{}", h2.bearer()...)
	if rec := h2.records(1)[0]; rec["error_class"] != "timeout" {
		t.Errorf("timeout record: %v", rec)
	}
}

// The canary: a marker sent in the body and in headers, and the key's
// secret, must not appear in any log line or record.
func TestCanaryNothingSensitiveLogged(t *testing.T) {
	t.Parallel()
	const marker = "CANARY-7f3a9c-PROMPT-TEXT"
	h := newHarness(t, func(c *config.Config) { c.Limits.MaxBodyBytes = 4096 }, Handlers{
		Messages: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("handler failure") }),
	})
	_, secret, _ := keys.Parse(h.key)
	body := `{"model":"songbird","messages":[{"role":"user","content":"` + marker + `"}]}`
	hdrs := append(h.bearer(), "User-Agent", marker, "x-songbird-task", marker, "x-custom", marker, "Cookie", "s="+marker)
	h.do("POST", "/v1/chat/completions", body, hdrs...)
	h.do("POST", "/v1/messages", body, hdrs...)
	h.do("POST", "/v1/chat/completions", strings.Repeat(marker, 500), hdrs...) // 413
	h.do("POST", "/v1/chat/completions", body, "Authorization", "Bearer "+marker)
	h.do("POST", "/v1/messages", body, "x-api-key", marker)
	id, _, _ := keys.Parse(h.key)
	h.do("POST", "/v1/messages", body, "x-api-key", keys.Prefix+id+"_"+strings.Repeat("a", len(secret)))
	h.do("GET", "/v1/"+"models", "", "Authorization", "Bearer "+h.key, "x-custom", marker)
	h.records(7)
	time.Sleep(50 * time.Millisecond)
	for name, out := range map[string]string{"logs": h.logs.String(), "records": h.recs.String()} {
		if strings.Contains(out, marker) {
			t.Errorf("%s contain the canary marker:\n%s", name, out)
		}
		if strings.Contains(out, secret) || strings.Contains(out, h.key) {
			t.Errorf("%s contain the key secret", name)
		}
	}
	if !strings.Contains(h.recs.String(), id) {
		t.Error("the key id (public) should be recorded")
	}
}

func TestWriterDetails(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{ChatCompletions: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusContinue + 3) // 103 Early Hints: not the final status
		w.WriteHeader(http.StatusCreated)
		w.WriteHeader(http.StatusTeapot) // ignored: status already sent
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if _, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok {
			t.Error("wrapper lost Unwrap")
		}
	})})
	r := h.do("POST", "/v1/chat/completions", "{}", h.bearer()...)
	if r.status != 201 {
		t.Errorf("status %d", r.status)
	}
	if rec := h.records(1)[0]; rec["status"] != float64(201) {
		t.Errorf("record status %v", rec["status"])
	}
}

func TestNewRequiresParts(t *testing.T) {
	t.Parallel()
	if _, err := New(Options{}); err == nil {
		t.Error("New with nothing succeeded")
	}
}

func TestRequestIDsUnique(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				id := newRequestID()
				mu.Lock()
				if seen[id] || len(id) != 30 {
					t.Errorf("bad or repeated id %q", id)
				}
				seen[id] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}

func TestAuthThrottle(t *testing.T) {
	t.Parallel()
	h := newHarness(t, func(c *config.Config) { c.Limits.AuthFailuresPerMinute = 3 }, Handlers{})
	// Good keys take no tokens.
	for i := range 5 {
		if r := h.do("GET", "/v1/models", "", h.bearer()...); r.status != 200 {
			t.Fatalf("good %d: %d", i, r.status)
		}
	}
	for i := range 3 {
		if r := h.do("GET", "/v1/models", "", "Authorization", "Bearer nope"); r.status != 401 {
			t.Fatalf("bad %d: %d", i, r.status)
		}
	}
	// The address has no failures left: even a good key is refused, in the
	// endpoint's protocol, with retry-after.
	r := h.do("POST", "/v1/messages", "{}", h.bearer()...)
	if r.status != 429 || r.header.Get("Retry-After") == "" || r.json(t)["error"].(map[string]any)["type"] != "rate_limit_error" {
		t.Errorf("throttled: %d %v %s", r.status, r.header, r.body)
	}
	if rec := h.records(9)[8]; rec["error_class"] != "auth_throttled" || rec["status"] != float64(429) {
		t.Errorf("record: %v", rec)
	}
	// Off: never throttled.
	off := newHarness(t, func(c *config.Config) { c.Limits.AuthFailuresPerMinute = 0 }, Handlers{})
	for i := range 40 {
		if r := off.do("GET", "/v1/models", ""); r.status != 401 {
			t.Fatalf("off %d: %d", i, r.status)
		}
	}
}

func TestAuthThrottleUnit(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	a := newAuthThrottle(60, func() time.Time { return now })
	for range 60 {
		a.fail("1.2.3.4")
	}
	if b, wait := a.blocked("1.2.3.4"); !b || wait <= 0 || wait > time.Second {
		t.Errorf("after burst: %v %v", b, wait)
	}
	if b, _ := a.blocked("5.6.7.8"); b {
		t.Error("other address blocked")
	}
	now = now.Add(time.Second)
	if b, _ := a.blocked("1.2.3.4"); b {
		t.Error("not refilled after a second")
	}
	// Bounded: a flood of new addresses never grows past max.
	a.max = 100
	for i := range 1000 {
		a.fail(fmt.Sprintf("10.0.%d.%d", i/256, i%256))
		if a.size() > a.max {
			t.Fatalf("size %d over max", a.size())
		}
	}
	if newAuthThrottle(0, time.Now) != nil {
		t.Error("0 should turn the throttle off")
	}
	var off *authThrottle
	off.fail("x")
	if b, _ := off.blocked("x"); b {
		t.Error("nil throttle blocked")
	}
	for in, want := range map[string]string{
		"127.0.0.1:5000":          "127.0.0.1",
		"[2001:db8:1:2:3::9]:443": "2001:db8:1:2::/64",
		"[::ffff:10.0.0.1]:80":    "10.0.0.1",
		"weird":                   "weird",
	} {
		if got := remoteKey(in); got != want {
			t.Errorf("remoteKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHelloProbeAndUnknownPaths(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, Handlers{})
	for _, m := range []string{"HEAD", "GET"} {
		if r := h.do(m, "/api/hello", ""); r.status != 200 || len(r.body) != 0 {
			t.Errorf("%s /api/hello: %d %q", m, r.status, r.body)
		}
	}
	if r := h.do("POST", "/api/hello", ""); r.status != 405 {
		t.Errorf("POST /api/hello: %d", r.status)
	}
	h.do("GET", "/v1/responses?secret=1", "")
	h.do("GET", "/v1/"+strings.Repeat("x", 300), "")
	recs := h.records(2) // /api/hello is never recorded, like the health probes
	if len(recs) != 2 || recs[0]["endpoint"] != "other" || recs[0]["path"] != "/v1/responses" {
		t.Fatalf("unknown path records: %v", recs)
	}
	if p, _ := recs[1]["path"].(string); len(p) != 128 {
		t.Errorf("long path not clipped: %d", len(p))
	}
	if strings.Contains(h.recs.String()+h.logs.String(), "secret=1") {
		t.Error("query string recorded")
	}
}
