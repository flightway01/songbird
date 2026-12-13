package gateway

import (
	"io"
	"net/http"
	"time"
)

// responseWriter tracks status, bytes and the time of the first body byte.
// It keeps streaming working: Flush goes through http.ResponseController,
// and Unwrap lets the controller reach the connection for everything else.
// Only the request goroutine may use it.
type responseWriter struct {
	http.ResponseWriter
	now       func() time.Time
	status    int
	wrote     bool
	bytes     int64
	firstByte time.Time
}

// wrap returns w as a *responseWriter, reusing it if it already is one.
func wrap(w http.ResponseWriter, now func() time.Time) *responseWriter {
	if rw, ok := w.(*responseWriter); ok {
		return rw
	}
	return &responseWriter{ResponseWriter: w, now: now}
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	// Informational responses do not commit the final status.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.status, w.wrote = code, true
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if len(b) > 0 && w.firstByte.IsZero() {
		w.firstByte = w.now()
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Flush implements http.Flusher, so code that type-asserts still streams.
func (w *responseWriter) Flush() { _ = w.FlushError() }

// FlushError is what http.ResponseController calls.
func (w *responseWriter) FlushError() error {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// countingReader counts bytes read from a request body.
type countingReader struct {
	io.ReadCloser
	n *int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	*c.n += int64(n)
	return n, err
}
