// Package gateway is the HTTP server: listener rules, TLS, middleware, the
// two inbound APIs and graceful shutdown.
//
// Middleware, outermost first: request id, panic recovery, route record,
// body size limit, then for /v1/* authentication, per-key rate limit and
// per-key concurrency limit. The model endpoints are plain http.Handlers set
// in Handlers; until the relay exists they answer 501 in the client's
// protocol.
package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/hints"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/store"
	"github.com/flightway01/songbird/internal/version"
)

// Server-level timeouts. There is no write timeout because responses stream;
// each request's total time is bounded through its context instead.
const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 64 << 10
)

// VirtualModel is the model name that lets the router decide.
const VirtualModel = "songbird"

// Handlers are the model endpoints. A nil field answers 501.
type Handlers struct {
	ChatCompletions http.Handler // POST /v1/chat/completions (OpenAI style)
	Messages        http.Handler // POST /v1/messages (Anthropic style)
	CountTokens     http.Handler // POST /v1/messages/count_tokens (Anthropic style)
}

// Options builds a Server.
type Options struct {
	Config   *config.Config
	Store    store.Store
	Verifier *keys.Verifier
	Records  *record.Writer
	Logger   *slog.Logger
	Handlers Handlers
	// Router and Backends turn on the relay for every model endpoint whose
	// Handlers field is nil. Without them those endpoints answer 501.
	Router   *routing.Router
	Backends *backend.Set
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// Server is the gateway.
type Server struct {
	cfg      *config.Config
	store    store.Store
	verifier *keys.Verifier
	records  *record.Writer
	logger   *slog.Logger
	handlers Handlers
	router   *routing.Router
	backends *backend.Set
	now      func() time.Time

	rate     *rateLimiter
	conc     *concurrencyLimiter
	authFail *authThrottle
	draining atomic.Bool
	models   []byte
	repos    *hints.RepoMatcher
	convs    *routing.Conversations
}

// refuseUnrecorded reports whether new requests must be refused because
// the route record cannot be written and the policy is refuse.
func (s *Server) refuseUnrecorded() bool {
	if s.cfg.Log.OnRecordFailure == config.RecordContinue {
		return false
	}
	ok, _ := s.records.Healthy()
	return !ok
}

// recordEvent logs changes in the route record's health: once when writes
// start failing, at most once a minute while they keep failing, once on
// recovery with how many records were written late and how many were lost,
// and on shutdown if a backlog could not be written.
func (s *Server) recordEvent(e record.Event) {
	switch e.Kind {
	case record.EventFailing:
		effect := "new requests get 503 until the backlog is written"
		if s.cfg.Log.OnRecordFailure == config.RecordContinue {
			effect = "requests are served; their records wait in the backlog"
		}
		s.logger.Error("cannot write the route record; keeping records in memory", "error", e.Err,
			"on_record_failure", s.cfg.Log.OnRecordFailure, "effect", effect)
	case record.EventStillFailing:
		s.logger.Warn("route record still cannot be written", "error", e.Err, "backlog", e.Backlog, "lost", e.Lost)
	case record.EventRecovered:
		s.logger.Info("route record is writable again", "written_late", e.Late, "lost", e.Lost)
	case record.EventClosed:
		s.logger.Error("shutting down with route records unwritten", "error", e.Err, "written_late", e.Late, "lost", e.Lost)
	}
}

// New checks the options and builds a Server.
func New(o Options) (*Server, error) {
	if o.Config == nil || o.Store == nil || o.Verifier == nil || o.Records == nil {
		return nil, errors.New("gateway: config, store, verifier and records are required")
	}
	s := &Server{
		cfg:      o.Config,
		store:    o.Store,
		verifier: o.Verifier,
		records:  o.Records,
		logger:   o.Logger,
		handlers: o.Handlers,
		router:   o.Router,
		backends: o.Backends,
		now:      o.Now,
	}
	if (s.router == nil) != (s.backends == nil) {
		return nil, errors.New("gateway: router and backends go together")
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.rate = newRateLimiter(s.cfg.Limits.RequestsPerMinutePerKey, s.now)
	s.conc = newConcurrencyLimiter(s.cfg.Limits.MaxConcurrentPerKey)
	s.authFail = newAuthThrottle(s.cfg.Limits.AuthFailuresPerMinute, s.now)
	s.models = modelList(s.cfg)
	s.repos = hints.NewRepoMatcher(s.cfg.Repos)
	if a := s.cfg.Routing.Affinity; a.Enabled {
		s.convs = routing.NewConversations(a.TTL.D(), a.MaxConversations, s.now)
	}
	s.records.Notify(s.recordEvent)
	return s, nil
}

// Handler returns the full middleware chain and routes.
func (s *Server) Handler() http.Handler {
	api := func(h http.Handler) http.Handler { return s.authenticate(s.rateLimit(s.concurrency(h))) }
	orRelay := func(h http.Handler, p apierr.Protocol, ep backend.Endpoint) http.Handler {
		switch {
		case h != nil:
			return h
		case s.router != nil:
			return s.relayHandler(p, ep)
		}
		return http.HandlerFunc(notImplemented)
	}
	mux := http.NewServeMux()
	mux.Handle("/healthz", method(http.MethodGet, http.HandlerFunc(s.healthz)))
	mux.Handle("/readyz", method(http.MethodGet, http.HandlerFunc(s.readyz)))
	// Some coding tools probe this path, without a key, before their first
	// request; an empty 200 lets them go on.
	mux.Handle("/api/hello", method(http.MethodGet, http.HandlerFunc(hello)))
	mux.Handle("/v1/models", api(method(http.MethodGet, http.HandlerFunc(s.listModels))))
	mux.Handle("/v1/chat/completions", api(method(http.MethodPost, orRelay(s.handlers.ChatCompletions, apierr.OpenAI, backend.ChatCompletions))))
	mux.Handle("/v1/messages", api(method(http.MethodPost, orRelay(s.handlers.Messages, apierr.Anthropic, backend.Messages))))
	mux.Handle("/v1/messages/count_tokens", api(method(http.MethodPost, orRelay(s.handlers.CountTokens, apierr.Anthropic, backend.CountTokens))))
	mux.Handle("/", http.HandlerFunc(notFound))
	return s.requestID(s.recover(s.record(s.limitBody(mux))))
}

// knownEndpoints are recorded by path; anything else is recorded as
// "other", with its path clipped and made printable in the record's path
// field. A path is not content, and it shows which endpoints clients expect.
var knownEndpoints = map[string]bool{
	"/v1/models": true, "/v1/chat/completions": true, "/v1/messages": true, "/v1/messages/count_tokens": true,
}

// unrecorded paths are the health probes, which would otherwise flood the
// record every few seconds.
var unrecorded = map[string]bool{"/healthz": true, "/readyz": true, "/api/hello": true}

func hello(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func method(m string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != m && !(m == http.MethodGet && r.Method == http.MethodHead) {
			w.Header().Set("Allow", m)
			record.From(r.Context()).SetError(record.ErrMethod)
			apierr.WriteFor(w, r, apierr.MethodNotAllowed, fmt.Sprintf("method %s is not allowed here; use %s", r.Method, m))
			return
		}
		h.ServeHTTP(w, r)
	})
}

func notFound(w http.ResponseWriter, r *http.Request) {
	record.From(r.Context()).SetError(record.ErrNotFound)
	apierr.WriteFor(w, r, apierr.NotFound, "no such endpoint")
}

// notImplemented stands in for a model endpoint until the relay exists. It
// reads the body first so the body limit applies as it will later.
func notImplemented(w http.ResponseWriter, r *http.Request) {
	if _, ok := ReadBody(w, r); !ok {
		return
	}
	record.From(r.Context()).SetError(record.ErrNotImplemented)
	apierr.WriteFor(w, r, apierr.NotImplemented, "this endpoint is not implemented yet")
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write(body)
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, []byte(`{"status":"ok"}`+"\n"))
}

// readyz says only whether the gateway can serve: storage reachable, config
// loaded (it is, or the process would not be running) and not shutting down.
func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.draining.Load() || s.refuseUnrecorded() || s.store.Ping(ctx) != nil {
		writeJSON(w, http.StatusServiceUnavailable, []byte(`{"status":"not ready"}`+"\n"))
		return
	}
	writeJSON(w, http.StatusOK, []byte(`{"status":"ready"}`+"\n"))
}

// modelEntry carries the fields both client styles expect from /v1/models.
type modelEntry struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	Type        string `json:"type"`
	Created     int64  `json:"created"`
	CreatedAt   string `json:"created_at"`
	OwnedBy     string `json:"owned_by"`
	DisplayName string `json:"display_name"`
}

type modelsBody struct {
	Object  string       `json:"object"`
	Data    []modelEntry `json:"data"`
	HasMore bool         `json:"has_more"`
	FirstID string       `json:"first_id"`
	LastID  string       `json:"last_id"`
}

// modelList is computed once: the virtual model, plus "<backend>/<model>"
// for every configured model when direct addressing is allowed.
func modelList(cfg *config.Config) []byte {
	entry := func(id, owner string) modelEntry {
		return modelEntry{ID: id, Object: "model", Type: "model", CreatedAt: "1970-01-01T00:00:00Z", OwnedBy: owner, DisplayName: id}
	}
	body := modelsBody{Object: "list", Data: []modelEntry{entry(VirtualModel, "songbird")}}
	if cfg.Routing.AllowDirect {
		for _, b := range cfg.Backends {
			for _, m := range b.Models {
				body.Data = append(body.Data, entry(b.ID+"/"+m, b.ID))
			}
		}
	}
	body.FirstID, body.LastID = body.Data[0].ID, body.Data[len(body.Data)-1].ID
	out, _ := json.Marshal(body)
	return append(out, '\n')
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.models)
}

// Serve runs the server on ln until ctx is cancelled, then stops accepting,
// lets in-flight requests finish for up to server.shutdown_grace and closes
// whatever is left. It wraps ln in TLS when TLS is configured.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelWarn),
	}
	tlsOn := s.cfg.Server.TLS.Enabled()
	if tlsOn {
		cert, err := tls.LoadX509KeyPair(s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
		if err != nil {
			return fmt.Errorf("load TLS certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}
	}

	errc := make(chan error, 1)
	go func() {
		var err error
		if tlsOn {
			err = srv.ServeTLS(ln, "", "")
		} else {
			err = srv.Serve(ln)
		}
		errc <- err
	}()
	s.logger.Info("songbird gateway listening",
		"addr", ln.Addr().String(),
		"tls", tlsOn,
		"behind_tls_proxy", s.cfg.Server.BehindTLSProxy,
		"backends", len(s.cfg.Backends),
		"rules", len(s.cfg.Routing.Rules),
		"routing_table", s.cfg.Routing.TableFile != "",
		"key_cache_ttl", s.cfg.Limits.KeyCacheTTL.String(),
	)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	s.draining.Store(true)
	grace := s.cfg.Server.ShutdownGrace.D()
	s.logger.Info("shutting down: draining in-flight requests", "grace", grace.String())
	sctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		s.logger.Warn("shutdown grace expired; closing remaining connections")
		srv.Close()
	} else {
		s.logger.Info("shutdown complete: all requests drained")
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Run is `songbird serve`: it opens storage and the record, builds the
// server, listens on server.listen and serves until ctx is cancelled.
func Run(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	// Checked before opening, so what is reported is what was already there.
	for _, w := range store.LoosePermissions(cfg.DataDir) {
		logger.Warn("data directory permissions are too open", "detail", w)
	}
	st, err := store.OpenSQLite(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	al, err := startAudit(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if _, err := al.Append(audit.System(), audit.ServerStopped, audit.Target{}); err != nil {
			logger.Error("could not write the audit log at shutdown", "error", err)
		}
	}()
	recs, err := record.Open(cfg.Log.RouteRecord)
	if err != nil {
		return fmt.Errorf("open route record: %w", err)
	}
	defer recs.Close()
	table, err := routing.LoadTable(cfg.Routing.TableFile, cfg)
	if err != nil {
		return err
	}
	if cfg.Routing.TableFile != "" {
		sum, err := audit.FileSHA256(cfg.Routing.TableFile)
		if err == nil {
			_, err = al.Append(audit.System(), audit.RoutingTableLoad, audit.Target{Kind: "routing_table", Name: filepath.Base(cfg.Routing.TableFile), SHA256: sum})
		}
		if err != nil {
			return fmt.Errorf("audit the routing table: %w", err)
		}
	}
	poolRT, stopPool, err := startPool(ctx, cfg, st, logger, al)
	if err != nil {
		return err
	}
	defer stopPool()
	backends, err := backend.NewSet(backend.Options{Config: cfg, UserAgent: "songbird/" + version.Get().Version, PoolTransport: poolRT})
	if err != nil {
		return err
	}
	defer backends.CloseIdle()
	v := keys.NewVerifier(st, keys.VerifierOptions{CacheTTL: cfg.Limits.KeyCacheTTL.D(), Logger: logger})
	defer v.Close()
	srv, err := New(Options{Config: cfg, Store: st, Verifier: v, Records: recs, Logger: logger,
		Router: routing.New(cfg, table), Backends: backends})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return err
	}
	return srv.Serve(ctx, ln)
}

// NewLogger builds the process logger from log.level and log.format.
func NewLogger(w io.Writer, level, format string) *slog.Logger {
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(level)); err != nil {
		lv = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lv}
	// A log destination that stops taking bytes (a full disk, a pipe nobody
	// reads) must not hold requests: each line waits at most a bounded time
	// and is dropped after that.
	w = record.NewBounded(w)
	if format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
