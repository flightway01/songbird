package coord

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flightway01/songbird/internal/pool/wire"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/store"
)

// ErrUnavailable means no ready machine could take the request. The
// gateway treats it like any backend it cannot reach: its own fallback rule
// decides what happens next.
var ErrUnavailable = errors.New("pool: no ready machine")

// tunnel is one hijacked connection on which the machine serves HTTP.
type tunnel struct {
	conn net.Conn
	br   *bufio.Reader
	m    *machine
}

// forwardHeaders are the only request headers sent down a tunnel.
var forwardHeaders = []string{"Content-Type", "Accept", "User-Agent", "Idempotency-Key"}

// allowedPaths are the request paths the pool relays. The agent enforces
// its own list as well.
var allowedPaths = map[string]bool{"/v1/chat/completions": true, "/v1/completions": true, "/v1/embeddings": true}

// RoundTrip implements http.RoundTripper for the `pool` backend kind. The
// gateway's backend client builds the request exactly as for any other
// OpenAI-style backend; only the transport differs.
//
// The model is read from the body. A machine is chosen, the request goes
// down one of its idle tunnels, and when that machine fails before
// answering the request is tried once more on another machine. The machine
// that answered is written to the route record by its coordinator-issued id.
func (c *Coordinator) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if !allowedPaths[req.URL.Path] {
		return nil, fmt.Errorf("pool: path %s is not relayed", req.URL.Path)
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	var head struct {
		Model string `json:"model"`
	}
	json.Unmarshal(body, &head)
	if !wire.ValidModelName(head.Model) {
		return nil, fmt.Errorf("%w: not a pool model name", ErrUnavailable)
	}
	c.mu.Lock()
	_, known := c.models[head.Model]
	c.mu.Unlock()
	if !known {
		return nil, fmt.Errorf("%w: model is not registered in the pool", ErrUnavailable)
	}
	ctx := req.Context()
	tried := map[string]bool{}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		t, err := c.pick(ctx, head.Model, tried)
		if err != nil {
			if lastErr != nil {
				return nil, fmt.Errorf("%w (and %v)", lastErr, err)
			}
			return nil, err
		}
		resp, err := c.send(ctx, t, req, body, head.Model)
		if err == nil {
			record.From(ctx).Machine = t.m.id
			return resp, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		tried[t.m.id] = true
		lastErr = err
		if attempt == 0 {
			c.retries.Add(1)
		}
	}
	return nil, lastErr
}

// Retries is how many requests were tried again on another machine after
// the first failed before answering.
func (c *Coordinator) Retries() int64 { return c.retries.Load() }

// pick takes an idle tunnel on the ready machine with the fewest requests
// in flight. With every ready machine at its slot limit it waits, up to
// queue_wait; with no ready machine at all it fails at once.
func (c *Coordinator) pick(ctx context.Context, model string, exclude map[string]bool) (*tunnel, error) {
	deadline := time.NewTimer(c.cfg.QueueWait.D())
	defer deadline.Stop()
	var token *int
	start := c.now()
	defer func() {
		if token == nil {
			return
		}
		c.mu.Lock()
		delete(c.waiting[model], token)
		if waited := c.now().Sub(start); waited > c.cfg.ScaleUpWait.D() {
			c.longWait[model] = c.now()
		}
		c.mu.Unlock()
	}()
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, fmt.Errorf("%w: coordinator is shutting down", ErrUnavailable)
		}
		now := c.now()
		var best *machine
		ready := 0
		for _, m := range c.machines {
			if exclude[m.id] || !c.servesLocked(m, model, now) {
				continue
			}
			ready++
			if m.inFlight >= max(m.status.Slots, 1) || len(m.idle) == 0 {
				continue
			}
			if best == nil || m.inFlight < best.inFlight || (m.inFlight == best.inFlight && m.lastPick.Before(best.lastPick)) {
				best = m
			}
		}
		if best != nil {
			t := best.idle[len(best.idle)-1]
			best.idle = best.idle[:len(best.idle)-1]
			best.inFlight++
			best.lastPick = now
			c.mu.Unlock()
			return t, nil
		}
		if ready == 0 {
			c.mu.Unlock()
			return nil, fmt.Errorf("%w for model %s", ErrUnavailable, model)
		}
		if token == nil {
			token = new(int)
			if c.waiting[model] == nil {
				c.waiting[model] = map[*int]time.Time{}
			}
			c.waiting[model][token] = start
		}
		ch := c.wake
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, fmt.Errorf("%w: every machine with model %s stayed busy for %s", ErrUnavailable, model, c.cfg.QueueWait)
		case <-ch:
		}
	}
}

// servesLocked reports whether m may take a request for model now.
func (c *Coordinator) servesLocked(m *machine, model string, now time.Time) bool {
	if !m.online || m.rec.Status != store.MachineApproved || !m.status.Available || m.status.Draining ||
		now.Before(m.restUntil) || !m.desired[model] {
		return false
	}
	for _, ms := range m.status.Models {
		if ms.Name == model && ms.State == wire.StateReady {
			return true
		}
	}
	return false
}

// release returns a tunnel after a request. A tunnel that cannot carry
// another request is closed; the agent opens a new one.
func (c *Coordinator) release(t *tunnel, reusable bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := t.m
	m.inFlight--
	if reusable && m.tunnels[t] && !c.closed {
		m.idle = append(m.idle, t)
	} else {
		t.conn.Close()
		delete(m.tunnels, t)
	}
	c.broadcastLocked()
}

// rest takes a failing machine out of rotation for the cooling-off period
// and drops its idle tunnels, which are likely dead too.
func (c *Coordinator) rest(m *machine, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Before(m.restUntil) {
		return
	}
	m.restUntil = c.now().Add(c.cfg.Cooldown.D())
	for _, t := range m.idle {
		t.conn.Close()
		delete(m.tunnels, t)
	}
	m.idle = nil
	c.log.Warn("pool: resting machine", "machine", m.id, "why", why, "for", c.cfg.Cooldown.String())
	c.broadcastLocked()
}

// errRefused means the agent declined the request (draining or model not
// loaded); the machine is fine, only not for this request.
var errRefused = errors.New("pool: machine declined the request")

// send writes the request down the tunnel and reads the answer's header.
// Until the header arrives nothing has reached the client, so any failure
// here may be retried elsewhere.
func (c *Coordinator) send(ctx context.Context, t *tunnel, in *http.Request, body []byte, model string) (*http.Response, error) {
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://machine"+in.URL.Path, bytes.NewReader(body))
	if err != nil {
		c.release(t, false)
		return nil, err
	}
	for _, k := range forwardHeaders {
		if v := in.Header.Get(k); v != "" {
			out.Header.Set(k, v)
		}
	}
	out.Header.Set(wire.HeaderModel, model)

	stop := context.AfterFunc(ctx, func() { t.conn.Close() })
	t.conn.SetDeadline(c.now().Add(c.cfg.AnswerTimeout.D()))
	err = out.Write(t.conn)
	var resp *http.Response
	if err == nil {
		resp, err = http.ReadResponse(t.br, out)
	}
	if err != nil {
		stop()
		c.release(t, false)
		if ctx.Err() == nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				c.rest(t.m, fmt.Sprintf("no answer within %s", c.cfg.AnswerTimeout))
			} else {
				c.rest(t.m, "connection failed")
			}
		}
		return nil, fmt.Errorf("pool: machine %s failed before answering", t.m.id)
	}
	t.conn.SetDeadline(time.Time{})
	if resp.Header.Get(wire.HeaderRefused) != "" {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		c.release(t, stop() && !resp.Close)
		return nil, fmt.Errorf("%w: machine %s", errRefused, t.m.id)
	}
	resp.Header = cleanHeader(resp.Header)
	resp.Body = &tunnelBody{rc: resp.Body, t: t, c: c, ctx: ctx, stop: stop, keep: !resp.Close}
	if resp.StatusCode >= 400 {
		c.rebuildError(resp, model)
	}
	return resp, nil
}

// rebuildError replaces an engine's error answer with one made here. The
// engine's text is machine input, so only numbers and a cleaned message are
// taken from it. An error answer is about the request, not the machine: it
// never rests the machine.
func (c *Coordinator) rebuildError(resp *http.Response, model string) {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	var in struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			NPrompt int64  `json:"n_prompt_tokens"`
		} `json:"error"`
	}
	json.Unmarshal(data, &in)
	c.mu.Lock()
	served := c.contextFor(c.models[model])
	c.mu.Unlock()
	typ := "invalid_request_error"
	if resp.StatusCode >= 500 {
		typ = "server_error"
	}
	var out map[string]any
	if in.Error.Type == "exceed_context_size_error" || strings.Contains(in.Error.Message, "exceeds the available context size") {
		msg := fmt.Sprintf("the prompt is too long for model %s as served: it is served with %d tokens of context per request", model, served)
		if n := in.Error.NPrompt; n > 0 && n < 1<<30 {
			msg = fmt.Sprintf("the prompt is too long for model %s as served: it needs %d tokens and the model is served with %d tokens of context per request; shorten it or ask for a model served with more context", model, n, served)
		}
		resp.StatusCode = http.StatusBadRequest
		out = map[string]any{"message": msg, "type": "invalid_request_error", "code": "context_length_exceeded"}
	} else {
		msg := fmt.Sprintf("the model server for %s answered %d", model, resp.StatusCode)
		if m := wire.Clean(in.Error.Message, 300); m != "" {
			msg += ": " + m
		}
		out = map[string]any{"message": msg, "type": typ}
	}
	resp.Status = fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	body, _ := json.Marshal(map[string]any{"error": out})
	resp.Header = http.Header{"Content-Type": {"application/json"}}
	resp.ContentLength = int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
}

// cleanHeader keeps only a content type from a fixed list. Nothing else a
// machine sends in a header reaches the gateway.
func cleanHeader(h http.Header) http.Header {
	out := http.Header{}
	ct := h.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "text/event-stream"):
		out.Set("Content-Type", "text/event-stream")
	case strings.HasPrefix(ct, "application/json"):
		out.Set("Content-Type", "application/json")
	case ct != "":
		out.Set("Content-Type", "application/octet-stream")
	}
	return out
}

// tunnelBody hands the tunnel back when the answer has been read to the
// end, and closes it when the reader stops early or the stream breaks.
type tunnelBody struct {
	rc   io.ReadCloser
	t    *tunnel
	c    *Coordinator
	ctx  context.Context
	stop func() bool
	keep bool

	once sync.Once
	mu   sync.Mutex
	eof  bool
}

func (b *tunnelBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	switch {
	case err == io.EOF:
		b.mu.Lock()
		b.eof = true
		b.mu.Unlock()
		b.finish(b.keep)
	case err != nil:
		if b.ctx.Err() == nil {
			b.c.rest(b.t.m, "stream broke off: "+err.Error())
		}
		b.finish(false)
	}
	return n, err
}

func (b *tunnelBody) Close() error {
	b.mu.Lock()
	eof := b.eof
	b.mu.Unlock()
	if !eof {
		// Closing an unfinished body would read it to the end; close the
		// connection first so that returns at once.
		b.t.conn.Close()
	}
	err := b.rc.Close()
	b.finish(eof && b.keep)
	return err
}

func (b *tunnelBody) finish(reusable bool) {
	b.once.Do(func() {
		// stop reports false when the context already closed the tunnel.
		b.c.release(b.t, b.stop() && reusable)
	})
}
