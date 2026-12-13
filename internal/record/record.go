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
	"errors"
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
	// ErrRecordUnavailable: refused because the route record cannot be
	// written (log.on_record_failure: refuse).
	ErrRecordUnavailable = "record_unavailable"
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
	Path       string `json:"path,omitempty"`
	Streaming  bool   `json:"streaming"`
	ModelAsked string `json:"model_asked,omitempty"`
	Repo       string `json:"repo,omitempty"`
	// RepoSource says where Repo came from: key_lock, header, detected,
	// key_default, ambiguous (several configured repos matched; the key's
	// default, if any, was used) or none.
	RepoSource string `json:"repo_source,omitempty"`
	Task       string `json:"task,omitempty"`
	// TaskSource is header, rule or none; ClassifyRule names the classify
	// rule that gave the task.
	TaskSource   string `json:"task_source,omitempty"`
	ClassifyRule string `json:"classify_rule,omitempty"`
	// Affinity is new, kept or moved (see docs/routing.md); Conversation is
	// a random id made when the conversation was first seen, never derived
	// from anything the client sent.
	Affinity     string `json:"affinity,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Rule         string `json:"rule,omitempty"`
	Backend      string `json:"backend,omitempty"`
	BackendKind  string `json:"backend_kind,omitempty"`
	Where        string `json:"where,omitempty"`
	Model        string `json:"model,omitempty"`
	Reason       string `json:"reason,omitempty"`
	// TableRow names the kind of routing-table row that chose the target:
	// exact, repo_any_task, any_repo_task or any_any.
	TableRow     string   `json:"table_row,omitempty"`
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

// DefaultWriteTimeout bounds one write.
const DefaultWriteTimeout = 2 * time.Second

// ErrStalled means a write did not finish within the write timeout; it may
// still be pending underneath.
var ErrStalled = errors.New("write did not finish in time")

// Bounded is an io.Writer that never blocks its caller for longer than
// Timeout: the bytes go to the destination from a separate goroutine, one
// write at a time, and a caller that cannot get its turn, or whose write
// does not finish, in time gets ErrStalled. While a write is stuck, further
// writes fail at once instead of piling up. Healthy reports the outcome of
// the latest write, so a destination that recovers (space freed, a reader
// draining the pipe) is healthy again after its next successful write. A
// write that failed part way is followed by a newline, so the next line
// starts clean. It is safe for concurrent use.
type Bounded struct {
	// Timeout bounds one write; DefaultWriteTimeout when 0.
	Timeout time.Duration

	w    io.Writer
	turn chan struct{} // holds a token while a write is in flight

	mu      sync.Mutex
	err     error // outcome of the latest write; nil when healthy
	stuck   bool  // a write has outlived its timeout and is still pending
	pending bool  // a write is in flight
	partial bool  // the latest failed write may have left half a line
}

// NewBounded wraps w.
func NewBounded(w io.Writer) *Bounded {
	return &Bounded{w: w, turn: make(chan struct{}, 1)}
}

// Healthy reports whether the latest write succeeded and none is stuck,
// with the error that made it unhealthy otherwise.
func (w *Bounded) Healthy() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stuck {
		return false, ErrStalled
	}
	return w.err == nil, w.err
}

// Write writes p, waiting at most Timeout. It reports len(p) on success.
func (w *Bounded) Write(p []byte) (int, error) {
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = DefaultWriteTimeout
	}
	w.mu.Lock()
	if w.stuck {
		w.mu.Unlock()
		return 0, ErrStalled
	}
	w.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case w.turn <- struct{}{}:
	case <-timer.C:
		return 0, ErrStalled
	}
	// The bytes are copied: on a timeout the write goes on after this call
	// returns, and the caller may reuse p (the log handler does).
	w.mu.Lock()
	b := make([]byte, 0, len(p)+1)
	if w.partial {
		b = append(b, '\n') // end the line a failed write left open
	}
	b = append(b, p...)
	w.pending = true
	w.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		n, err := w.w.Write(b)
		w.mu.Lock()
		w.err, w.stuck, w.pending = err, false, false
		if err == nil {
			w.partial = false
		} else if n > 0 {
			w.partial = true // when nothing was written the line is as it was
		}
		w.mu.Unlock()
		<-w.turn
		done <- err
	}()
	finished := func(err error) (int, error) {
		if err != nil {
			return 0, err
		}
		return len(p), nil
	}
	select {
	case err := <-done:
		return finished(err)
	case <-timer.C:
		w.mu.Lock()
		// Unless it finished just now, the write is stuck: say so, so
		// others fail fast until it returns.
		gone := !w.pending
		if !gone {
			w.stuck = true
		}
		w.mu.Unlock()
		if gone {
			return finished(<-done)
		}
		return 0, ErrStalled
	}
}

// Backlog limits: records kept in memory while the destination does not
// take bytes. Whichever limit is reached first applies.
const (
	MaxBacklogRecords = 10000
	MaxBacklogBytes   = 16 << 20
)

// Retry intervals while the destination is failing: one second, backing off
// to five.
var retryBackoff = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second}

// DefaultFlushTimeout bounds the last attempt to write the backlog on Close.
const DefaultFlushTimeout = 5 * time.Second

// ErrBacklogged means the record was not written within the write timeout
// and is kept in the backlog, to be written in order when the destination
// takes bytes again.
var ErrBacklogged = errors.New("route record kept in the backlog")

// ErrDropped means the record did not fit in a full backlog and is lost.
var ErrDropped = errors.New("route record backlog full; record dropped")

// EventKind names a change in the writer's health.
type EventKind int

// Events, in the order they can happen.
const (
	// EventFailing: a write failed or did not finish in time; records now
	// go to the backlog.
	EventFailing EventKind = iota + 1
	// EventStillFailing: at most once a minute while failing.
	EventStillFailing
	// EventRecovered: the backlog is written out and empty again.
	EventRecovered
	// EventClosed: Close gave up on a backlog that was not empty.
	EventClosed
)

// Event reports a change in the writer's health. Late counts records
// written from the backlog; Lost counts records dropped (and, for
// EventClosed, those still in the backlog). Both are since the failure
// began.
type Event struct {
	Kind    EventKind
	Err     error
	Backlog int
	Late    int64
	Lost    int64
}

type pending struct {
	b       []byte
	done    chan error // buffered; gets the outcome of the first write attempt
	written bool       // set under the writer's lock when written
}

// Writer writes records as JSON lines. It is safe for concurrent use.
//
// One goroutine writes records to the destination, in order. Write waits
// at most Timeout for its record to be written. A record that fails or does
// not finish in time stays in an in-memory backlog (MaxBacklogRecords or
// MaxBacklogBytes) and the writer is unhealthy until that backlog has been
// written; meanwhile new records join the backlog's tail without waiting,
// and the head is retried every second, backing off to five. Records that
// do not fit are dropped and counted. A crash while the backlog is not
// empty loses it.
type Writer struct {
	// Timeout bounds how long Write waits; DefaultWriteTimeout when 0.
	Timeout time.Duration

	w     io.Writer
	c     io.Closer
	flush chan struct{} // Close: retry without waiting out the backoff

	backoff []time.Duration // retryBackoff when nil; tests shorten it
	closed  chan struct{}
	partial bool // the loop's last failed write may have left half a line

	mu       sync.Mutex
	queue    []*pending
	bytes    int
	failing  bool
	err      error
	late     int64
	lost     int64
	lastNote time.Time
	notify   func(Event)
	stopped  bool
	running  bool // the loop goroutine is alive
}

// NewWriter writes records to w.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w, flush: make(chan struct{}, 1), closed: make(chan struct{})}
}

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
	w := NewWriter(f)
	w.c = f
	return w, nil
}

// Notify sets the function told about changes in health. It is called with
// the writer's lock held, in order; it must not call back into the writer.
func (w *Writer) Notify(f func(Event)) {
	w.mu.Lock()
	w.notify = f
	w.mu.Unlock()
}

// Healthy reports whether records are being written as they come, that is,
// the backlog is empty, with the error that made it unhealthy otherwise.
func (w *Writer) Healthy() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.failing, w.err
}

// Backlog reports the records waiting to be written and the records lost
// since the current failure began.
func (w *Writer) Backlog() (waiting int, lost int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.queue), w.lost
}

func (w *Writer) timeout() time.Duration {
	if w.Timeout > 0 {
		return w.Timeout
	}
	return DefaultWriteTimeout
}

// Write writes one record as one line. It returns nil once the record is
// written, ErrBacklogged if it is kept for later, ErrDropped if it is lost.
func (w *Writer) Write(r *Record) error {
	clipAll(r)
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p := &pending{b: b, done: make(chan error, 1)}
	w.mu.Lock()
	if w.stopped || len(w.queue) >= MaxBacklogRecords || w.bytes+len(b) > MaxBacklogBytes {
		w.lost++
		w.failLocked(ErrDropped)
		w.mu.Unlock()
		return ErrDropped
	}
	w.queue = append(w.queue, p)
	w.bytes += len(b)
	failing := w.failing
	if failing {
		w.noteLocked()
	}
	if !w.running {
		w.running = true
		go w.loop()
	}
	w.mu.Unlock()
	if failing {
		return ErrBacklogged
	}
	timer := time.NewTimer(w.timeout())
	defer timer.Stop()
	select {
	case err := <-p.done:
		if err != nil {
			return ErrBacklogged
		}
		return nil
	case <-timer.C:
		w.mu.Lock()
		defer w.mu.Unlock()
		if p.written {
			return nil // written just as the timer fired
		}
		w.failLocked(ErrStalled)
		return ErrBacklogged
	}
}

// failLocked marks the writer failing, telling Notify once per failure.
func (w *Writer) failLocked(err error) {
	if w.failing {
		if w.err == nil || errors.Is(w.err, ErrStalled) || errors.Is(w.err, ErrDropped) {
			w.err = err
		}
		return
	}
	w.failing, w.err, w.late = true, err, 0
	w.lastNote = time.Now()
	if w.notify != nil {
		w.notify(Event{Kind: EventFailing, Err: err, Backlog: len(w.queue), Lost: w.lost})
	}
}

// noteLocked tells Notify, at most once a minute, that writes still fail.
func (w *Writer) noteLocked() {
	if now := time.Now(); now.Sub(w.lastNote) >= time.Minute {
		w.lastNote = now
		if w.notify != nil {
			w.notify(Event{Kind: EventStillFailing, Err: w.err, Backlog: len(w.queue), Late: w.late, Lost: w.lost})
		}
	}
}

// loop is the one goroutine that writes to the destination. It runs while
// records are waiting and exits when there are none, so an idle writer holds
// no goroutine.
func (w *Writer) loop() {
	attempt := 0
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		head := w.queue[0]
		w.mu.Unlock()

		b := head.b
		if w.partial {
			b = append([]byte{'\n'}, b...) // end the line a failed write left open
		}
		n, err := w.w.Write(b)
		switch {
		case err == nil:
			w.partial = false
		case n > 0:
			w.partial = true // else nothing was written and the line is as it was
		}

		w.mu.Lock()
		if err == nil {
			attempt = 0
			head.written = true
			w.queue[0] = nil
			w.queue = w.queue[1:]
			w.bytes -= len(head.b)
			if w.failing {
				w.late++
				if len(w.queue) == 0 {
					w.failing, w.err = false, nil
					if w.notify != nil {
						w.notify(Event{Kind: EventRecovered, Late: w.late, Lost: w.lost})
					}
					w.late, w.lost = 0, 0
				}
			}
			w.mu.Unlock()
			select {
			case head.done <- nil:
			default: // its first attempt already reported
			}
			continue
		}
		w.failLocked(err)
		w.err = err
		w.noteLocked()
		w.mu.Unlock()
		select {
		case head.done <- err:
		default:
		}
		backoff := w.backoff
		if backoff == nil {
			backoff = retryBackoff
		}
		wait := backoff[min(attempt, len(backoff)-1)]
		attempt++
		select {
		case <-time.After(wait):
		case <-w.flush:
		case <-w.closed:
			w.mu.Lock()
			w.running = false
			w.mu.Unlock()
			return
		}
	}
}

// Close makes one last attempt, of at most DefaultFlushTimeout, to write
// the backlog, tells Notify what was lost if it is not empty, and closes
// the file if Open opened one.
func (w *Writer) Close() error {
	return w.CloseWithin(DefaultFlushTimeout)
}

// CloseWithin is Close with its own flush bound.
func (w *Writer) CloseWithin(flush time.Duration) error {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return nil
	}
	w.stopped = true
	w.mu.Unlock()
	deadline := time.Now().Add(flush)
	for {
		w.mu.Lock()
		empty := len(w.queue) == 0
		w.mu.Unlock()
		if empty || time.Now().After(deadline) {
			break
		}
		select {
		case w.flush <- struct{}{}: // retry now rather than after the backoff
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(w.closed)
	w.mu.Lock()
	if n := len(w.queue); n > 0 || w.failing {
		if w.notify != nil {
			w.notify(Event{Kind: EventClosed, Err: w.err, Backlog: n, Late: w.late, Lost: w.lost + int64(n)})
		}
	}
	w.mu.Unlock()
	if w.c == nil {
		return nil
	}
	// Wait briefly for a write in progress before closing the file under it.
	for end := time.Now().Add(w.timeout()); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		w.mu.Lock()
		running := w.running
		w.mu.Unlock()
		if !running {
			break
		}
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
