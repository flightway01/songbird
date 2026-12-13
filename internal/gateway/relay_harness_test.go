package gateway

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/store"
)

// Backend credentials used by the fakes. They are made up, never real.
const (
	oaCred = "backend-cred-openai-0001"
	anCred = "backend-cred-anthropic-0002"
)

const relayConfig = `
data_dir: "./data"
log: {level: debug}
limits: {backend_failures: 2, backend_cooldown: 30s}
backends:
  - {id: oa1, kind: openai, base_url: "{OA1}/v1", where: own, models: [m1], credential_env: OA_CRED}
  - {id: oa2, kind: openai, base_url: "{OA2}/v1", where: rented, models: [m2]}
  - {id: an1, kind: anthropic, base_url: "{AN1}", where: frontier, models: [a1], credential_env: AN_CRED}
routing:
  allow_direct: true
  rules:
    - name: default
      match: {model: songbird}
      targets: [{backend: oa1, model: m1}, {backend: oa2, model: m2}]
      fallback: unavailable
      reason: "local first by policy (no eval evidence yet)"
    - name: strict
      match: {model: strict}
      targets: [{backend: oa1, model: m1}, {backend: oa2, model: m2}]
      fallback: none
      reason: "oa1 only"
    - name: claude
      match: {model: claude}
      targets: [{backend: an1, model: a1}]
      reason: "anthropic style"
    - name: cross
      match: {model: cross}
      targets: [{backend: an1, model: a1}]
      reason: "needs translation"
    - name: tocross
      match: {model: tocross}
      targets: [{backend: oa1, model: m1}, {backend: an1, model: a1}]
      fallback: unavailable
`

// closedURL is an address nothing listens on.
func closedURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return "http://" + addr
}

// fake is a programmable backend that counts hits.
type fake struct {
	srv  *httptest.Server
	hits atomic.Int64
	mu   sync.Mutex
	h    http.HandlerFunc
	last *http.Request
	body []byte
}

func newFake(t *testing.T, h http.HandlerFunc) *fake {
	f := &fake{h: h}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		b := make([]byte, 0, 512)
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Body.Read(buf)
			b = append(b, buf[:n]...)
			if err != nil {
				break
			}
		}
		f.mu.Lock()
		f.last, f.body = r.Clone(context.Background()), b
		h := f.h
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(b))
		h(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) set(h http.HandlerFunc) { f.mu.Lock(); f.h = h; f.mu.Unlock() }

func (f *fake) got() (*http.Request, []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last, f.body
}

func jsonReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

type relayEnv struct {
	*harness
	oa1, oa2, an1 *fake
	backends      *backend.Set
	clock         *testClock
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// newRelay starts three fake backends and a gateway routing to them.
// urls may replace a fake's address (for example with closedURL).
func newRelay(t *testing.T, mutate func(*config.Config), urls map[string]string) *relayEnv {
	t.Helper()
	ok := jsonReply(200, `{"id":"r","usage":{"prompt_tokens":1,"completion_tokens":2}}`)
	e := &relayEnv{oa1: newFake(t, ok), oa2: newFake(t, ok), an1: newFake(t, ok), clock: &testClock{t: time.Unix(1e9, 0)}}
	text := relayConfig
	for k, f := range map[string]*fake{"{OA1}": e.oa1, "{OA2}": e.oa2, "{AN1}": e.an1} {
		u := f.srv.URL
		if v, ok := urls[k]; ok {
			u = v
		}
		text = strings.ReplaceAll(text, k, u)
	}
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	// Most tests send identical requests and expect each to be decided
	// afresh; the affinity tests turn it back on.
	cfg.Routing.Affinity.Enabled = false
	if mutate != nil {
		mutate(cfg)
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	st, err := store.OpenSQLite(context.Background(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	logs, recs := &syncBuffer{}, &syncBuffer{}
	logger := NewLogger(logs, cfg.Log.Level, cfg.Log.Format)
	set, err := backend.NewSet(backend.Options{Config: cfg, UserAgent: "songbird/test", Now: e.clock.Now,
		Getenv: func(k string) string { return map[string]string{"OA_CRED": oaCred, "AN_CRED": anCred}[k] }})
	if err != nil {
		t.Fatal(err)
	}
	table, err := routing.LoadTable(cfg.Routing.TableFile, cfg)
	if err != nil {
		t.Fatal(err)
	}
	v := keys.NewVerifier(st, keys.VerifierOptions{CacheTTL: cfg.Limits.KeyCacheTTL.D(), Logger: logger})
	srv, err := New(Options{Config: cfg, Store: st, Verifier: v, Records: record.NewWriter(recs), Logger: logger,
		Router: routing.New(cfg, table), Backends: set})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	full, k, err := keys.Create(context.Background(), st, keys.CreateParams{Name: "relay", Team: "team-a", DefaultRepo: "repo-a"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
		set.CloseIdle()
		v.Close()
		st.Close()
	})
	e.harness = &harness{t: t, cfg: cfg, store: st, verifier: v, srv: srv, ts: ts, logs: logs, recs: recs, key: full, keyID: k.ID}
	e.backends = set
	return e
}

// sse writes events one by one, flushing after each.
func sse(events ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		rc := http.NewResponseController(w)
		for _, ev := range events {
			w.Write([]byte(ev))
			rc.Flush()
		}
	}
}

func keysCreate(t *testing.T, h *harness, name string) (string, keys.Key, error) {
	t.Helper()
	full, k, err := keys.Create(context.Background(), h.store, keys.CreateParams{Name: name}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return full, k, nil
}

func writeFileT(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
