package gateway

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/record"
)

// streamOut writes a stream to the client with a rolling write deadline,
// so a client that stops reading is cut off after the stream-idle time and
// its slot released, and it tells a stalled client apart from a backend
// that went quiet.
type streamOut struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	idle    time.Duration
	rec     *record.Record
	cancel  context.CancelFunc
	writing atomic.Bool // a write to the client is in progress
	gone    bool        // the client cannot be written to any more
}

func newStreamOut(w http.ResponseWriter, idle time.Duration, rec *record.Record, cancel context.CancelFunc) *streamOut {
	return &streamOut{w: w, rc: http.NewResponseController(w), idle: idle, rec: rec, cancel: cancel}
}

// write sends b and flushes it. It reports false once the client is gone.
func (o *streamOut) write(b []byte) bool {
	if o.gone || len(b) == 0 {
		return !o.gone
	}
	start := time.Now()
	o.rc.SetWriteDeadline(start.Add(o.idle)) // not every writer supports deadlines; then the idle timer still applies
	o.writing.Store(true)
	_, err := o.w.Write(b)
	if err == nil {
		err = o.rc.Flush()
	}
	o.writing.Store(false)
	if err != nil {
		o.gone = true
		o.cancel()
		if errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) >= o.idle {
			o.rec.SetError(record.ErrClientStalled)
		} else {
			o.rec.SetError(record.ErrClientClosed)
		}
	}
	return !o.gone
}

// idleTimer cancels the backend request when it sends nothing for the idle
// time. A timer that fires while a write to the client is blocked is the
// client's doing, not the backend's: the write deadline handles that.
func (o *streamOut) idleTimer(fired *atomic.Bool) *time.Timer {
	return time.AfterFunc(o.idle, func() {
		if o.writing.Load() {
			return
		}
		fired.Store(true)
		o.cancel()
	})
}

// end clears the write deadline so a kept-alive connection is not cut off
// later.
func (o *streamOut) end() { o.rc.SetWriteDeadline(time.Time{}) }

// abort ends a stream that broke on the backend's side: an error event in
// the client's protocol when frame is set, then the connection is dropped
// so the client's HTTP layer sees an incomplete response rather than a
// clean end. The route record is still written by the record middleware.
func (o *streamOut) abort(frame []byte) {
	if !o.gone {
		o.write(frame)
	}
	o.end()
	panic(http.ErrAbortHandler)
}

// errorFrame is a server-sent error event in protocol p.
func errorFrame(p apierr.Protocol, kind apierr.Kind, msg, requestID string) []byte {
	body := apierr.Body(p, kind, msg, requestID)
	if p == apierr.Anthropic {
		return append(append([]byte("event: error\ndata: "), body...), "\n\n"...)
	}
	return append(append([]byte("data: "), body...), "\n\n"...)
}
