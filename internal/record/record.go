// Package record is the route record: one JSON line per request saying who
// asked, where it went, why, how long it took and how big it was.
//
// The Record type deliberately has no field that could hold a prompt, a
// completion, tool arguments, a key secret or a backend credential. Every
// free-text field is either written by the gateway itself (rule, reason) or a
// short identifier taken from the request (model asked for, repo hint), which
// is clipped to MaxField bytes.
//
// A Record travels in the request context. Later stages fill in what they
// know (rule, backend, model, reason, tokens); the outermost record
// middleware completes it (status, times, bytes) and writes it exactly once.
// Only the request's own goroutine may write to it.
package record

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxField is the longest value kept for a field copied from a request.
const MaxField = 200

// MaxPath caps the recorded path of a request to an unknown endpoint.
const MaxPath = 128

// Error classes used in the record. Later stages may add their own.
const (
	ErrAuthMissing     = "auth_missing"
	ErrAuthMalformed   = "auth_malformed"
	ErrAuthUnknownKey  = "auth_unknown_key"
	ErrAuthWrongSecret = "auth_wrong_secret"
	ErrAuthRevoked     = "auth_revoked"
	ErrAuthExpired     = "auth_expired"
	ErrAuthStore       = "auth_store_unavailable"
	ErrAuthThrottled   = "auth_throttled"
	ErrBodyTooLarge    = "body_too_large"
	ErrRateLimited     = "rate_limited"
	ErrConcurrency     = "concurrency_limited"
	ErrNotFound        = "not_found"
	ErrMethod          = "method_not_allowed"
	ErrNotImplemented  = "not_implemented"
	ErrBadRequest      = "bad_request"
	ErrPanic           = "panic"
	ErrClientClosed    = "client_closed"
	// ErrClientStalled: the client stopped reading a stream for the idle time.
	ErrClientStalled = "client_stalled"
	ErrTimeout       = "timeout"
	ErrInternal      = "internal"
)

// Relay modes.
const (
	ModePassthrough = "passthrough"
	ModeTranslated  = "translated"
	ModeEstimate    = "estimate"
)

// Record is one request. Field order is the order written.
type Record struct {
	Time      time.Time `json:"time"`
	RequestID string    `json:"request_id"`
	KeyID     string    `json:"key_id,omitempty"`
	Team      string    `json:"team,omitempty"`
	Protocol  string    `json:"protocol,omitempty"`
	Method    string    `json:"method"`
	Endpoint  string    `json:"endpoint"`
	// Path is the request path when Endpoint is "other", without the query
	// and clipped to MaxPath bytes, so compatibility problems can be seen.
	Path         string   `json:"path,omitempty"`
	Streaming    bool     `json:"streaming"`
	ModelAsked   string   `json:"model_asked,omitempty"`
	Repo         string   `json:"repo,omitempty"`
	Task         string   `json:"task,omitempty"`
	Rule         string   `json:"rule,omitempty"`
	Backend      string   `json:"backend,omitempty"`
	BackendKind  string   `json:"backend_kind,omitempty"`
	Where        string   `json:"where,omitempty"`
	Model        string   `json:"model,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	FellBackFrom []string `json:"fell_back_from,omitempty"`
	// Machine is the pool machine that answered, by the id the coordinator
	// issued it (never a name the machine chose).
	Machine string `json:"machine,omitempty"`
	// RelayMode is how the answer was produced: passthrough, translated
	// (the backend speaks the other protocol) or estimate (computed
	// locally, no backend contacted).
	RelayMode string `json:"relay_mode,omitempty"`
	// Adjusted names the fields dropped in translation. Names only.
	Adjusted []string `json:"adjusted,omitempty"`

	Status        int    `json:"status"`
	BackendStatus int    `json:"backend_status,omitempty"`
	FirstByteMS   *int64 `json:"first_byte_ms,omitempty"`
	TotalMS       int64  `json:"total_ms"`
	// TokensIn is all input tokens, cached ones included, for every backend
	// style; CacheRead and CacheWrite are the parts of it served from and
	// written to the backend's cache.
	TokensIn   *int64 `json:"tokens_in,omitempty"`
	TokensOut  *int64 `json:"tokens_out,omitempty"`
	CacheRead  *int64 `json:"tokens_cache_read,omitempty"`
	CacheWrite *int64 `json:"tokens_cache_write,omitempty"`
	BytesIn    int64  `json:"bytes_in"`
	BytesOut   int64  `json:"bytes_out"`
	ErrorClass string `json:"error_class,omitempty"`
}

// ClipPath clips an unknown request path to MaxPath bytes, replacing bytes
// outside printable ASCII with '?'.
func ClipPath(p string) string {
	b := []byte(p[:min(len(p), MaxPath)])
	for i, c := range b {
		if c < 0x20 || c >= 0x7f {
			b[i] = '?'
		}
	}
	return string(b)
}

// Clip shortens a value copied from a request to MaxField bytes, on a rune
// boundary.
func Clip(s string) string { return clipTo(s, MaxField) }

// MaxReason caps the reason, which is longer than other fields because it
// lists every target tried.
const MaxReason = 2048

func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// SetError sets the error class unless one is already set, so the first
// (innermost, most specific) cause wins.
func (r *Record) SetError(class string) {
	if r.ErrorClass == "" {
		r.ErrorClass = class
	}
}

type ctxKey struct{}

// NewContext returns ctx carrying r.
func NewContext(ctx context.Context, r *Record) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// From returns the record in ctx. When there is none it returns a throwaway
// record, so callers never need a nil check.
func From(ctx context.Context) *Record {
	if r, ok := ctx.Value(ctxKey{}).(*Record); ok {
		return r
	}
	return &Record{}
}

// Writer writes records as JSON lines. It is safe for concurrent use.
type Writer struct {
	mu sync.Mutex
	w  io.Writer
	c  io.Closer
}

// NewWriter writes records to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Open returns a writer for "stdout" or a file path. A file is opened
// append-only and created with mode 0600.
func Open(dest string) (*Writer, error) {
	if dest == "stdout" {
		return NewWriter(os.Stdout), nil
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	return &Writer{w: f, c: f}, nil
}

// Write writes one record as one line.
func (w *Writer) Write(r *Record) error {
	clipAll(r)
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err = w.w.Write(b)
	return err
}

// Close closes the underlying file, if Open opened one.
func (w *Writer) Close() error {
	if w.c == nil {
		return nil
	}
	return w.c.Close()
}

// clipAll is the one clipping point every record passes on its way out:
// every string field, and every string in a list, is clipped, whatever the
// code that filled it did.
func clipAll(r *Record) {
	v := reflect.ValueOf(r).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		n := MaxField
		if v.Type().Field(i).Name == "Reason" {
			n = MaxReason
		}
		switch f.Kind() {
		case reflect.String:
			f.SetString(clipTo(f.String(), n))
		case reflect.Slice:
			if f.Type().Elem().Kind() == reflect.String {
				for j := range f.Len() {
					f.Index(j).SetString(clipTo(f.Index(j).String(), n))
				}
			}
		}
	}
}
