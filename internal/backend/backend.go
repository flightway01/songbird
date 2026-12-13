// Package backend holds one outbound HTTP client per configured backend.
//
// Each client has its own transport (connect and first-byte timeouts, idle
// limits, TLS 1.2 minimum, proxy from the environment), never follows a
// redirect, and sends only the backend's own credential. Requests carry a
// short allow-list of the client's headers and nothing else; the client's
// key never reaches a backend.
package backend

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/config"
)

// Endpoint is an upstream API path.
type Endpoint int

// Endpoints.
const (
	ChatCompletions Endpoint = iota // openai: base_url + /chat/completions
	Messages                        // anthropic: base_url + /v1/messages
	CountTokens                     // anthropic: base_url + /v1/messages/count_tokens
)

func (e Endpoint) path() string {
	switch e {
	case Messages:
		return "/v1/messages"
	case CountTokens:
		return "/v1/messages/count_tokens"
	}
	return "/chat/completions"
}

// forwardHeaders are the only client headers a backend sees.
var forwardHeaders = []string{"Content-Type", "Accept", "Idempotency-Key"}

// anthropicHeaders are forwarded to anthropic backends only.
var anthropicHeaders = []string{"Anthropic-Version", "Anthropic-Beta"}

// UpstreamRequestIDHeader carries the backend's own request id to the client.
const UpstreamRequestIDHeader = "x-songbird-upstream-request-id"

// ErrRedirect is returned when a backend answers with a redirect. Redirects
// are never followed, so a credential cannot travel to another host.
var ErrRedirect = errors.New("backend answered with a redirect, which is never followed")

// Client talks to one backend.
type Client struct {
	cfg       config.Backend
	base      string
	cred      string
	userAgent string
	http      *http.Client
	transport *http.Transport
}

// Backend returns the configuration the client was built from.
func (c *Client) Backend() config.Backend { return c.cfg }

// Options configures a Set.
type Options struct {
	Config    *config.Config
	Getenv    func(string) string // os.Getenv when nil
	UserAgent string              // "songbird/<version>"
	Now       func() time.Time    // time.Now when nil
	// PoolTransport carries requests for `pool` backends (the coordinator).
	PoolTransport http.RoundTripper
}

// Set is every configured backend plus their health.
type Set struct {
	clients map[string]*Client
	health  *health
}

// NewSet builds a client per backend and reads each credential once. A
// configured credential that is missing or empty is an error naming the
// backend, never the value.
func NewSet(o Options) (*Set, error) {
	getenv := o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	cfg := o.Config
	s := &Set{
		clients: map[string]*Client{},
		health:  newHealth(cfg.Limits.BackendFailures, cfg.Limits.BackendCooldown.D(), now),
	}
	for _, b := range cfg.Backends {
		if b.Kind == config.KindPool {
			c, err := newPoolClient(b, o.UserAgent, o.PoolTransport)
			if err != nil {
				return nil, err
			}
			s.clients[b.ID] = c
			continue
		}
		cred, err := readCredential(b, getenv)
		if err != nil {
			return nil, err
		}
		s.clients[b.ID] = newClient(b, cred, o.UserAgent, cfg.Timeouts)
	}
	return s, nil
}

func readCredential(b config.Backend, getenv func(string) string) (string, error) {
	switch {
	case b.CredentialEnv != "":
		v := strings.TrimSpace(getenv(b.CredentialEnv))
		if v == "" {
			return "", fmt.Errorf("backend %q: environment variable %s is not set or empty", b.ID, b.CredentialEnv)
		}
		return v, nil
	case b.CredentialFile != "":
		data, err := os.ReadFile(b.CredentialFile)
		if err != nil {
			return "", fmt.Errorf("backend %q: cannot read credential file %s", b.ID, b.CredentialFile)
		}
		v := strings.TrimSpace(string(data))
		if v == "" {
			return "", fmt.Errorf("backend %q: credential file %s is empty", b.ID, b.CredentialFile)
		}
		return v, nil
	}
	return "", nil
}

func newClient(b config.Backend, cred, ua string, t config.Timeouts) *Client {
	dialer := &net.Dialer{Timeout: t.Connect.D(), KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   t.Connect.D(),
		ResponseHeaderTimeout: t.FirstByte.D(),
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		// Bytes pass through as the backend sent them; no transparent gzip.
		DisableCompression: true,
	}
	return &Client{
		cfg:       b,
		base:      strings.TrimRight(b.BaseURL, "/"),
		cred:      cred,
		userAgent: ua,
		transport: tr,
		http: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Client returns the client for a backend id.
func (s *Set) Client(id string) (*Client, bool) {
	c, ok := s.clients[id]
	return c, ok
}

// Resting reports whether a backend is cooling off after repeated failures.
func (s *Set) Resting(id string) bool { return s.health.resting(id) }

// Report records the outcome of one attempt: ok false for an availability
// failure, true for any answer that shows the backend is up.
func (s *Set) Report(id string, ok bool) { s.health.report(id, ok) }

// CloseIdle closes idle connections of every client.
func (s *Set) CloseIdle() {
	for _, c := range s.clients {
		if c.transport != nil {
			c.transport.CloseIdleConnections()
		}
	}
}

// Do sends body to the backend endpoint. in is the client's request header;
// only the allow-listed entries are copied. A redirect is returned as
// ErrRedirect with the response body closed.
func (c *Client) Do(ctx context.Context, ep Endpoint, body []byte, in http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+ep.path(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	h := req.Header
	for _, k := range forwardHeaders {
		if v := in.Values(k); len(v) > 0 {
			h[k] = append([]string(nil), v...)
		}
	}
	if h.Get("Content-Type") == "" {
		h.Set("Content-Type", "application/json")
	}
	h.Set("User-Agent", c.userAgent)
	switch c.cfg.Kind {
	case config.KindAnthropic:
		for _, k := range anthropicHeaders {
			if v := in.Values(k); len(v) > 0 {
				h[k] = append([]string(nil), v...)
			}
		}
		if h.Get("Anthropic-Version") == "" {
			h.Set("Anthropic-Version", c.cfg.AnthropicVersion)
		}
		if c.cred != "" {
			h.Set("X-Api-Key", c.cred)
		}
	default:
		if c.cred != "" {
			h.Set("Authorization", "Bearer "+c.cred)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, ErrRedirect
	}
	return resp, nil
}

// CopyResponseHeaders copies the headers a client may see: content type,
// retry-after, and the backend's request id under a gateway name.
func CopyResponseHeaders(dst, src http.Header) {
	for _, k := range []string{"Content-Type", "Retry-After"} {
		if v := src.Get(k); v != "" {
			dst.Set(k, v)
		}
	}
	for _, k := range []string{"Request-Id", "X-Request-Id"} {
		if v := upstreamID(src.Get(k)); v != "" {
			dst.Set(UpstreamRequestIDHeader, v)
			break
		}
	}
}

// maxUpstreamID caps a backend's request id passed to the client.
const maxUpstreamID = 128

// upstreamID keeps a backend request id only if it is plain: letters,
// digits and - _ . : at most 128 of them. Anything else is dropped whole.
func upstreamID(v string) string {
	if len(v) > maxUpstreamID {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == ':') {
			return ""
		}
	}
	return v
}

// health tracks consecutive availability failures per backend.
type health struct {
	mu        sync.Mutex
	threshold int
	cooldown  time.Duration
	now       func() time.Time
	state     map[string]*backendHealth
}

type backendHealth struct {
	failures  int
	restUntil time.Time
}

func newHealth(threshold int, cooldown time.Duration, now func() time.Time) *health {
	return &health{threshold: threshold, cooldown: cooldown, now: now, state: map[string]*backendHealth{}}
}

func (h *health) resting(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.state[id]
	return ok && h.now().Before(st.restUntil)
}

func (h *health) report(id string, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ok {
		delete(h.state, id)
		return
	}
	st := h.state[id]
	if st == nil {
		st = &backendHealth{}
		h.state[id] = st
	}
	st.failures++
	if st.failures >= h.threshold {
		st.restUntil = h.now().Add(h.cooldown)
		st.failures = 0
	}
}
