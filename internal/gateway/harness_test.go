package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/store"
)

// syncBuffer is a goroutine-safe buffer for logs and records.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
	// fault, when set, runs before each write: it may block (a stalled
	// disk) or return an error (a full one).
	fault atomic.Pointer[func() error]
}

func (s *syncBuffer) setFault(f func() error) {
	if f == nil {
		s.fault.Store(nil)
		return
	}
	s.fault.Store(&f)
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	if f := s.fault.Load(); f != nil {
		if err := (*f)(); err != nil {
			return 0, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

const testConfig = `
data_dir: "./data"
log: {level: debug}
backends:
  - id: local
    kind: openai
    base_url: "http://127.0.0.1:11434/v1"
    where: own
    models: ["m1"]
  - id: frontier
    kind: anthropic
    base_url: "https://example.com/v1"
    where: frontier
    models: ["big"]
    credential_env: TEST_KEY
routing:
  rules:
    - name: default
      match: {model: songbird}
      targets: [{backend: local, model: m1}]
`

type harness struct {
	t        *testing.T
	cfg      *config.Config
	store    *store.SQLite
	verifier *keys.Verifier
	srv      *Server
	ts       *httptest.Server
	logs     *syncBuffer
	recs     *syncBuffer
	key      string // a valid key, generated at run time
	keyID    string
}

func testCfg(t *testing.T, mutate func(*config.Config)) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = t.TempDir()
	if mutate != nil {
		mutate(cfg)
	}
	if errs := cfg.Validate(); len(errs) > 0 {
		t.Fatal(errs)
	}
	return cfg
}

func newHarness(t *testing.T, mutate func(*config.Config), h Handlers) *harness {
	t.Helper()
	cfg := testCfg(t, mutate)
	st, err := store.OpenSQLite(context.Background(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	logs, recs := &syncBuffer{}, &syncBuffer{}
	logger := NewLogger(logs, cfg.Log.Level, cfg.Log.Format)
	v := keys.NewVerifier(st, keys.VerifierOptions{CacheTTL: cfg.Limits.KeyCacheTTL.D(), Logger: logger})
	srv, err := New(Options{Config: cfg, Store: st, Verifier: v, Records: record.NewWriter(recs), Logger: logger, Handlers: h})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	full, k, err := keys.Create(context.Background(), st, keys.CreateParams{Name: "test", Team: "team-a", DefaultRepo: "repo-a"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ts.Close()
		v.Close()
		st.Close()
	})
	return &harness{t: t, cfg: cfg, store: st, verifier: v, srv: srv, ts: ts, logs: logs, recs: recs, key: full, keyID: k.ID}
}

type resp struct {
	status int
	header http.Header
	body   []byte
	// readErr is the error that ended reading the body: nil for a clean
	// end, io.ErrUnexpectedEOF or similar when the gateway dropped it.
	readErr error
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("body is not JSON: %q", r.body)
	}
	return m
}

// do sends a request. headers is name, value, name, value...
func (h *harness) do(method, path, body string, headers ...string) resp {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, rerr := io.ReadAll(res.Body)
	return resp{status: res.StatusCode, header: res.Header, body: b, readErr: rerr}
}

func (h *harness) bearer() []string { return []string{"Authorization", "Bearer " + h.key} }

// records waits until at least n record lines exist and returns them parsed.
func (h *harness) records(n int) []map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		lines := nonEmptyLines(h.recs.String())
		if len(lines) >= n || time.Now().After(deadline) {
			out := make([]map[string]any, 0, len(lines))
			for _, l := range lines {
				var m map[string]any
				if err := json.Unmarshal([]byte(l), &m); err != nil {
					h.t.Fatalf("record line is not JSON: %q", l)
				}
				out = append(out, m)
			}
			if len(out) < n {
				h.t.Fatalf("got %d records, want %d", len(out), n)
			}
			return out
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
