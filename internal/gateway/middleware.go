package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/record"
)

type ctxKey int

const (
	ctxRequestID ctxKey = iota
	ctxKeyInfo
)

// RequestIDFrom returns the request id the gateway assigned.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxRequestID).(string)
	return id
}

// KeyFrom returns the authenticated key of the request.
func KeyFrom(ctx context.Context) (keys.Key, bool) {
	k, ok := ctx.Value(ctxKeyInfo).(keys.Key)
	return k, ok
}

const idAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

// newRequestID returns "req_" and 26 random base32 characters (130 bits).
func newRequestID() string {
	b := make([]byte, 26)
	rand.Read(b)
	for i := range b {
		b[i] = idAlphabet[b[i]&31]
	}
	return "req_" + string(b)
}

// requestID always generates the id here (a client-sent one is ignored) and
// sets it on the response before anything else can write.
func (s *Server) requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		w.Header().Set(apierr.HeaderRequestID, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxRequestID, id)))
	})
}

// recover turns a panic into a protocol-shaped 500 if nothing has been sent
// yet, and logs it. http.ErrAbortHandler is passed on so the server drops
// the connection quietly.
func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := wrap(w, s.now)
		defer func() {
			p := recover()
			if p == nil {
				return
			}
			if p == http.ErrAbortHandler {
				panic(p)
			}
			s.logger.Error("panic serving request",
				"request_id", RequestIDFrom(r.Context()),
				"panic", fmt.Sprint(p),
				"stack", string(debug.Stack()))
			if !rw.wrote {
				apierr.WriteFor(rw, r, apierr.Internal, "internal error")
			}
		}()
		next.ServeHTTP(rw, r)
	})
}

// record creates the route record, puts it in the context with the total
// time limit, and writes it exactly once when the request ends, including
// when the handler panics or the client goes away.
func (s *Server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unrecorded[r.URL.Path] {
			next.ServeHTTP(w, r)
			return
		}
		start := s.now()
		rw := wrap(w, s.now)
		endpoint, path := r.URL.Path, ""
		if !knownEndpoints[endpoint] {
			endpoint, path = "other", record.ClipPath(r.URL.Path)
		}
		rec := &record.Record{
			Time:      start.UTC(),
			RequestID: RequestIDFrom(r.Context()),
			Protocol:  apierr.ProtocolFor(r.URL.Path).String(),
			Method:    record.Clip(r.Method),
			Endpoint:  endpoint,
			Path:      path,
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = countingReader{ReadCloser: r.Body, n: &rec.BytesIn}
		}
		clientCtx := r.Context()
		ctx, cancel := context.WithTimeout(record.NewContext(clientCtx, rec), s.cfg.Timeouts.Total.D())
		defer cancel()

		var once sync.Once
		finish := func(panicked bool) {
			once.Do(func() {
				switch {
				case rw.wrote:
					rec.Status = rw.status
				case panicked:
					rec.Status = http.StatusInternalServerError
				default:
					rec.Status = http.StatusOK // what net/http sends for an empty handler
				}
				if clientCtx.Err() != nil {
					rec.SetError(record.ErrClientClosed)
				} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					rec.SetError(record.ErrTimeout)
				}
				end := s.now()
				rec.TotalMS = end.Sub(start).Milliseconds()
				if !rw.firstByte.IsZero() {
					ms := rw.firstByte.Sub(start).Milliseconds()
					rec.FirstByteMS = &ms
				}
				rec.BytesOut = rw.bytes
				// An error here means the record waits in the backlog or,
				// if that is full, is lost; the writer counts and logs both.
				_ = s.records.Write(rec)
			})
		}
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					rec.SetError(record.ErrClientClosed)
				} else {
					rec.SetError(record.ErrPanic)
				}
				finish(true)
				panic(p)
			}
			finish(false)
		}()
		if s.refuseUnrecorded() {
			// Its record joins the backlog like any other; the writer's
			// own retries bring the gateway back once the backlog is written.
			rec.SetError(record.ErrRecordUnavailable)
			rw.Header().Set("Retry-After", "5")
			apierr.WriteFor(rw, r, apierr.Unavailable, "the gateway cannot write its route record right now, so it is not accepting requests; retry shortly")
			return
		}
		next.ServeHTTP(rw, r.WithContext(ctx))
	})
}

// limitBody refuses a declared length over the limit at once and caps the
// body for everything else; ReadBody turns the cap into a 413.
func (s *Server) limitBody(next http.Handler) http.Handler {
	limit := s.cfg.Limits.MaxBodyBytes
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > limit {
			tooLarge(w, r, limit)
			return
		}
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func tooLarge(w http.ResponseWriter, r *http.Request, limit int64) {
	record.From(r.Context()).SetError(record.ErrBodyTooLarge)
	w.Header().Set("Connection", "close")
	apierr.WriteFor(w, r, apierr.TooLarge, fmt.Sprintf("request body is larger than %d bytes", limit))
}

// ReadBody reads the whole request body. On failure it has already written
// the error response (413 over the limit, 400 otherwise) and returns false.
func ReadBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	b, err := io.ReadAll(r.Body)
	if err == nil {
		return b, true
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		tooLarge(w, r, mbe.Limit)
		return nil, false
	}
	rec := record.From(r.Context())
	if r.Context().Err() != nil {
		rec.SetError(record.ErrClientClosed)
	} else {
		rec.SetError(record.ErrBadRequest)
	}
	apierr.WriteFor(w, r, apierr.InvalidRequest, "could not read the request body")
	return nil, false
}

// presentedKey finds the key in Authorization: Bearer or x-api-key. ok is
// false when neither header is present; a present but unusable header gives
// ok true and an empty key.
func presentedKey(r *http.Request) (key string, ok bool) {
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, token, found := strings.Cut(auth, " ")
		if found && strings.EqualFold(scheme, "Bearer") {
			return strings.TrimSpace(token), true
		}
		if k := r.Header.Get("x-api-key"); k != "" {
			return k, true
		}
		return "", true
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		return k, true
	}
	return "", false
}

// authFailures maps verifier errors to record error classes. Every one of
// them gets the same 401 body.
var authFailures = []struct {
	err   error
	class string
}{
	{keys.ErrMalformed, record.ErrAuthMalformed},
	{keys.ErrUnknown, record.ErrAuthUnknownKey},
	{keys.ErrWrongSecret, record.ErrAuthWrongSecret},
	{keys.ErrRevoked, record.ErrAuthRevoked},
	{keys.ErrExpired, record.ErrAuthExpired},
}

// authenticate checks the key. The Authorization and x-api-key headers are
// never logged or recorded; only the key's public id is.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := record.From(r.Context())
		addr := remoteKey(r.RemoteAddr)
		if blocked, wait := s.authFail.blocked(addr); blocked {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
			rec.SetError(record.ErrAuthThrottled)
			apierr.WriteFor(w, r, apierr.RateLimited, "too many failed authentication attempts from this address; retry later")
			return
		}
		deny := func(class string) {
			s.authFail.fail(addr)
			rec.SetError(class)
			w.Header().Set("WWW-Authenticate", `Bearer realm="songbird"`)
			apierr.WriteFor(w, r, apierr.Authentication, "invalid API key")
		}
		presented, ok := presentedKey(r)
		if !ok {
			deny(record.ErrAuthMissing)
			return
		}
		k, err := s.verifier.Verify(r.Context(), presented)
		rec.KeyID = k.ID
		if err != nil {
			for _, f := range authFailures {
				if errors.Is(err, f.err) {
					deny(f.class)
					return
				}
			}
			s.logger.Error("key lookup failed", "request_id", rec.RequestID, "key_id", k.ID, "error", err)
			rec.SetError(record.ErrAuthStore)
			apierr.WriteFor(w, r, apierr.Unavailable, "authentication is temporarily unavailable")
			return
		}
		rec.Team = record.Clip(k.Team)
		rec.Repo = record.Clip(k.DefaultRepo)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyInfo, k)))
	})
}

func (s *Server) rateLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k, _ := KeyFrom(r.Context())
		if ok, wait := s.rate.allow(k.ID); !ok {
			secs := int(math.Ceil(wait.Seconds()))
			w.Header().Set("Retry-After", strconv.Itoa(max(1, secs)))
			record.From(r.Context()).SetError(record.ErrRateLimited)
			apierr.WriteFor(w, r, apierr.RateLimited,
				fmt.Sprintf("rate limit of %d requests per minute for this key exceeded", s.cfg.Limits.RequestsPerMinutePerKey))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) concurrency(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k, _ := KeyFrom(r.Context())
		if !s.conc.acquire(k.ID) {
			w.Header().Set("Retry-After", "1")
			record.From(r.Context()).SetError(record.ErrConcurrency)
			apierr.WriteFor(w, r, apierr.RateLimited,
				fmt.Sprintf("more than %d requests at once for this key", s.cfg.Limits.MaxConcurrentPerKey))
			return
		}
		defer s.conc.release(k.ID)
		next.ServeHTTP(w, r)
	})
}
