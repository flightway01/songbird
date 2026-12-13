package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/translate"
)

// setAdjusted lists dropped fields in the response header and the record.
func setAdjusted(w http.ResponseWriter, rec *record.Record, names []string) {
	rec.Adjusted = names
	if len(names) > 0 {
		w.Header().Set(HeaderAdjusted, routing.HeaderSafe(strings.Join(names, ", ")))
	} else {
		w.Header().Del(HeaderAdjusted)
	}
}

// estimate answers count_tokens for a backend that cannot count: a local
// estimate from the request size, flagged as one. No backend is contacted.
func (h *relay) estimate(w http.ResponseWriter, r *http.Request, body *backend.Body) {
	rec := record.From(r.Context())
	rec.RelayMode = record.ModeEstimate
	n := translate.EstimateTokens(body.Raw())
	rec.TokensIn = &n
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(HeaderEstimate, "true")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, `{"input_tokens":%d}`, n)
}

func usageToRecord(rec *record.Record, u translate.Usage) {
	setTokens(rec, u.In, u.Out, u.CacheRead, u.CacheWrite)
}

// setTokens fills the record's token counts so that tokens_in means one
// thing for every backend: all input tokens, cached ones included. An
// OpenAI-style backend's prompt tokens already include cached tokens; an
// Anthropic-style backend reports uncached input apart from cache reads and
// writes, so those are added. rec.BackendKind must be set first.
func setTokens(rec *record.Record, in, out, cacheRead, cacheWrite *int64) {
	if in != nil && rec.BackendKind == config.KindAnthropic {
		total := *in
		for _, c := range []*int64{cacheRead, cacheWrite} {
			if c != nil {
				total += *c
			}
		}
		in = &total
	}
	rec.TokensIn, rec.TokensOut, rec.CacheRead, rec.CacheWrite = in, out, cacheRead, cacheWrite
}

// passTranslated relays an answer from a backend of the other protocol,
// translating errors, whole responses and event streams.
func (h *relay) passTranslated(w http.ResponseWriter, r *http.Request, resp *http.Response, t routing.Target, cancel context.CancelFunc, tr *translate.Request) {
	defer cancel()
	defer resp.Body.Close()
	rec := record.From(r.Context())
	rec.RelayMode = record.ModeTranslated
	rec.BackendStatus = resp.StatusCode
	hd := w.Header()
	backend.CopyResponseHeaders(hd, resp.Header)
	hd.Del("Content-Type")
	setAdjusted(w, rec, tr.Adjusted)

	isStream := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	if resp.StatusCode < 300 && isStream {
		h.streamTranslated(w, r, resp, t, cancel, tr)
		return
	}

	limit := h.s.cfg.Limits.MaxResponseBytes
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if r.Context().Err() != nil {
			h.stopped(w, r)
			return
		}
		h.s.backends.Report(t.Backend.ID, false)
		h.fail(w, r, errBackendRead, apierr.BadGateway, fmt.Sprintf("backend %s broke off its response", t.Backend.ID))
		return
	}
	if int64(len(data)) > limit {
		h.fail(w, r, errTooLarge, apierr.BadGateway, fmt.Sprintf("backend response is larger than %d bytes", limit))
		return
	}
	hd.Set("Content-Type", "application/json")

	if resp.StatusCode >= 300 {
		// A backend error keeps its status and message, in the client's shape.
		h.backendError(w, r, resp.StatusCode, t, data, true)
		return
	}

	var out []byte
	var u translate.Usage
	var adj []string
	if h.protocol == apierr.OpenAI {
		out, u, adj, err = translate.AnthropicResponseToOpenAI(data, time.Now())
	} else {
		out, u, adj, err = translate.OpenAIResponseToAnthropic(data)
	}
	if err != nil {
		h.fail(w, r, errUntranslatable, apierr.BadGateway, fmt.Sprintf("backend %s returned a response that could not be translated", t.Backend.ID))
		return
	}
	usageToRecord(rec, u)
	setAdjusted(w, rec, translate.MergeAdjusted(tr.Adjusted, adj))
	w.WriteHeader(resp.StatusCode)
	w.Write(out)
}

// streamTranslated reads backend events, translates each, and writes and
// flushes what each read produced. Response-side drops found once the
// stream has started can no longer go in a header; they go in the record.
func (h *relay) streamTranslated(w http.ResponseWriter, r *http.Request, resp *http.Response, t routing.Target, cancel context.CancelFunc, tr *translate.Request) {
	rec := record.From(r.Context())
	rec.Streaming = true
	var st translate.StreamTranslator
	if h.protocol == apierr.OpenAI {
		st = translate.NewToOpenAIStream(tr.IncludeUsage, time.Now())
	} else {
		st = translate.NewToAnthropicStream()
	}
	defer func() {
		usageToRecord(rec, st.Usage())
		rec.Adjusted = translate.MergeAdjusted(tr.Adjusted, st.Adjusted())
		if st.Failed() {
			rec.SetError(errStreamBroken)
		}
	}()

	hd := w.Header()
	hd.Set("Content-Type", "text/event-stream")
	hd.Set("Cache-Control", "no-cache")
	o := newStreamOut(w, h.s.cfg.Timeouts.StreamIdle.D(), rec, cancel)
	w.WriteHeader(resp.StatusCode)
	o.rc.Flush()

	var idleFired atomic.Bool
	timer := o.idleTimer(&idleFired)
	defer timer.Stop()
	// finish ends the stream: whole, it counts as a success for the backend;
	// broken on the backend's side (an error event, an event that is not
	// JSON, a stream cut short), the client gets an error event in its
	// protocol and then a dropped connection, and the backend is marked
	// failed.
	finish := func(tail []byte) {
		if !o.write(tail) || !st.Failed() {
			if !o.gone {
				h.s.backends.Report(t.Backend.ID, true)
			}
			o.end()
			return
		}
		rec.SetError(errStreamBroken)
		h.s.backends.Report(t.Backend.ID, false)
		o.abort(nil)
	}
	parser := translate.Parser{Max: int(min(h.s.cfg.Limits.MaxResponseBytes, translate.DefaultMaxEvent))}
	buf := make([]byte, streamBufSize)
	var out []byte
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			timer.Reset(o.idle)
			out = out[:0]
			for _, ev := range parser.Feed(buf[:n]) {
				out = append(out, st.Event(ev)...)
			}
			if parser.Err != nil {
				// An event too large to hold: the stream cannot be followed.
				rec.SetError(errStreamBroken)
				h.s.backends.Report(t.Backend.ID, false)
				o.write(append(out, st.Finish()...))
				o.abort(nil)
			}
			if !o.write(out) {
				o.end()
				return
			}
			if st.Failed() {
				finish(nil)
				return
			}
		}
		if err == io.EOF {
			out = out[:0]
			for _, ev := range parser.Close() {
				out = append(out, st.Event(ev)...)
			}
			finish(append(out, st.Finish()...))
			return
		}
		if err != nil {
			if !h.streamFailed(r, t, o, &idleFired) {
				o.end()
				return
			}
			// Tell the client in its own protocol that the stream broke.
			o.write(st.Finish())
			o.abort(nil)
		}
	}
}
