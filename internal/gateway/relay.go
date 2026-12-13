package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/flightway01/songbird/internal/backend"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/gateway/apierr"
	"github.com/flightway01/songbird/internal/hints"
	"github.com/flightway01/songbird/internal/keys"
	"github.com/flightway01/songbird/internal/record"
	"github.com/flightway01/songbird/internal/routing"
	"github.com/flightway01/songbird/internal/translate"
)

// Route headers, set on every routed response before the first body byte.
const (
	HeaderBackend = "x-songbird-backend"
	HeaderModel   = "x-songbird-model"
	HeaderRule    = "x-songbird-rule"
	HeaderReason  = "x-songbird-reason"
	// HeaderAdjusted lists, comma-separated, the fields dropped to translate
	// the request (and, for a response that is not streamed, the answer).
	HeaderAdjusted = "x-songbird-adjusted"
	// HeaderEstimate is "true" on a token count computed by the gateway.
	HeaderEstimate = "x-songbird-estimate"
	// HeaderAffinity is new, kept or moved: whether this request went to
	// the target its conversation is on.
	HeaderAffinity = "x-songbird-affinity"
)

// Where the repo and the task came from, as the route record says.
const (
	RepoKeyLock    = "key_lock"
	RepoHeader     = "header"
	RepoDetected   = "detected"
	RepoKeyDefault = "key_default"
	RepoAmbiguous  = "ambiguous"
	SourceNone     = "none"
	TaskHeader     = "header"
	TaskRule       = "rule"
)

// Hint headers a client may send.
const (
	HeaderRepo = "x-songbird-repo"
	HeaderTask = "x-songbird-task"
)

// Error classes added by the relay.
const (
	errNoRoute        = "no_route"
	errBackendDown    = "backend_unavailable"
	errBackendTimeout = "backend_first_byte_timeout"
	errRedirect       = "backend_redirect"
	errBackendRead    = "backend_read_error"
	errTooLarge       = "backend_response_too_large"
	errStreamIdle     = "stream_idle_timeout"
	errStreamBroken   = "backend_stream_error"
	errRepoLocked     = "repo_locked"
	// errBackendAuth: the backend refused the gateway's own credential.
	errBackendAuth = "backend_auth_refused"
	// errBackendStatus: the backend answered with an error status.
	errBackendStatus  = "backend_error"
	errRefused        = "translation_refused"
	errUntranslatable = "backend_response_untranslatable"
)

// streamBufSize is how much is read from a backend stream at a time; every
// read is written and flushed at once.
const streamBufSize = 32 << 10

// relay serves one model endpoint: parse just enough, decide, try targets,
// and pass the answer through.
type relay struct {
	s        *Server
	protocol apierr.Protocol
	endpoint backend.Endpoint
}

func (s *Server) relayHandler(p apierr.Protocol, ep backend.Endpoint) http.Handler {
	return &relay{s: s, protocol: p, endpoint: ep}
}

func (h *relay) fail(w http.ResponseWriter, r *http.Request, class string, kind apierr.Kind, msg string) {
	record.From(r.Context()).SetError(class)
	apierr.Write(w, h.protocol, kind, msg)
}

func (h *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := record.From(r.Context())
	raw, ok := ReadBody(w, r)
	if !ok {
		return
	}
	body, err := backend.ParseBody(raw)
	if err != nil {
		h.fail(w, r, record.ErrBadRequest, apierr.InvalidRequest, err.Error())
		return
	}
	rec.ModelAsked = record.Clip(body.Model)
	rec.Streaming = body.Stream && h.endpoint != backend.CountTokens
	task, err := routing.ParseTask(r.Header.Get(HeaderTask))
	if err != nil {
		h.fail(w, r, record.ErrBadRequest, apierr.InvalidRequest, "x-songbird-task must be build, verify or research")
		return
	}
	key, _ := KeyFrom(r.Context())
	hdrRepo := r.Header.Get(HeaderRepo)
	if key.RepoLocked && hdrRepo != "" && hdrRepo != key.DefaultRepo {
		rec.Repo, rec.RepoSource = record.Clip(key.DefaultRepo), RepoKeyLock
		h.fail(w, r, errRepoLocked, apierr.Permission, "this key is locked to its own repo; x-songbird-repo names another")
		return
	}
	// The facts are read from the body at most once, and only when
	// something needs them.
	var facts *hints.Facts
	getFacts := func() *hints.Facts {
		if facts == nil {
			f := hints.Extract(body)
			facts = &f
		}
		return facts
	}
	repo, repoSource := h.repoFor(key, hdrRepo, getFacts)
	rec.Repo, rec.RepoSource = record.Clip(repo), repoSource
	taskSource := SourceNone
	if task != "" {
		taskSource = TaskHeader
	} else if rules := h.s.cfg.Classify.Rules; len(rules) > 0 {
		if t, name := hints.Classify(rules, getFacts(), body.Model, r.UserAgent()); t != "" {
			task, taskSource, rec.ClassifyRule = t, TaskRule, name
		}
	}
	rec.Task, rec.TaskSource = task, taskSource

	dec, err := h.s.router.Decide(routing.Request{
		Protocol: h.protocol.String(), Model: body.Model, KeyID: key.ID, Team: key.Team,
		Repo: rec.Repo, Task: task, Streaming: rec.Streaming,
	})
	if err != nil {
		h.fail(w, r, errNoRoute, apierr.NotFound, fmt.Sprintf("no route for model %q", record.Clip(body.Model)))
		return
	}
	var conv *conversationState
	if h.s.convs != nil && dec.Rule != routing.RuleDirect && h.endpoint != backend.CountTokens {
		conv = h.follow(&dec, key.ID, r.Header, getFacts())
		rec.Affinity, rec.Conversation = conv.outcome, conv.id
	}
	rec.Rule, rec.Reason, rec.TableRow = dec.Rule, dec.Reason, dec.TableRow
	h.attempt(w, r, dec, body, conv)
}

// repoFor works out the repo: a repo-locked key's own repo always; then
// the header; then detection over the request text; then the key's
// default. The second result says which, in the record's words.
func (h *relay) repoFor(key keys.Key, hdr string, facts func() *hints.Facts) (string, string) {
	switch {
	case key.RepoLocked:
		return key.DefaultRepo, RepoKeyLock
	case hdr != "":
		return hdr, RepoHeader
	}
	ambiguous := false
	if !h.s.repos.Empty() {
		f := facts()
		var name string
		if name, ambiguous = h.s.repos.Detect(f.System, f.FirstUser); name != "" {
			return name, RepoDetected
		}
	}
	switch {
	case ambiguous:
		return key.DefaultRepo, RepoAmbiguous
	case key.DefaultRepo != "":
		return key.DefaultRepo, RepoKeyDefault
	}
	return "", SourceNone
}

// conversationState is what the relay knows about the request's
// conversation while it tries targets.
type conversationState struct {
	key     [32]byte
	id      string
	kept    string // the target the conversation was on and stays on, if any
	outcome string // routing.AffinityNew, Kept or Moved
}

// follow keeps a conversation on the target it started on, when the
// matched rule still lists that target and its backend is not resting;
// otherwise the decision stands and the conversation moves to whatever
// answers.
func (h *relay) follow(dec *routing.Decision, keyID string, hdr http.Header, f *hints.Facts) *conversationState {
	hint := hints.SessionHint(hdr, h.s.cfg.Routing.Affinity.SessionHeaders, f)
	c := &conversationState{key: hints.ConversationKey(keyID, hint, f)}
	id, target, found := h.s.convs.Get(c.key)
	c.id = id
	if !found {
		c.outcome = routing.AffinityNew
		return c
	}
	c.outcome = routing.AffinityMoved
	for _, t := range dec.Targets {
		if t.Name() == target && !h.s.backends.Resting(t.Backend.ID) {
			if dec.Targets[0].Name() != target {
				dec.Reason += "; kept on " + target + ", where this conversation started"
			}
			routing.Keep(dec, target)
			c.outcome, c.kept = routing.AffinityKept, target
			return c
		}
	}
	dec.Reason += "; this conversation was on " + target + ", which is no longer allowed or is resting"
	return c
}

// answered stores the target that is answering, so the rest of the
// conversation follows it; a fall back from the kept target is a move.
func (c *conversationState) answered(s *Server, rec *record.Record, t routing.Target) {
	if c == nil {
		return
	}
	if c.outcome == routing.AffinityKept && t.Name() != c.kept {
		c.outcome = routing.AffinityMoved
		rec.Affinity = c.outcome
	}
	s.convs.Put(c.key, c.id, t.Name())
}

// order lists the targets to try. Without fallback only the first is
// tried, resting or not. With fallback, resting backends go to the end, so
// they are skipped while another target is allowed but still tried last.
func (h *relay) order(dec routing.Decision) []routing.Target {
	if !dec.Fallback {
		return dec.Targets[:1]
	}
	var up, resting []routing.Target
	for _, t := range dec.Targets {
		if h.s.backends.Resting(t.Backend.ID) {
			resting = append(resting, t)
		} else {
			up = append(up, t)
		}
	}
	return append(up, resting...)
}

// restedBefore names the resting backends that the policy would have tried
// before t, so the reason says why they were passed over.
func (h *relay) restedBefore(dec routing.Decision, t routing.Target) []string {
	if !dec.Fallback {
		return nil
	}
	var out []string
	for _, d := range dec.Targets {
		if d.Name() == t.Name() {
			break
		}
		if h.s.backends.Resting(d.Backend.ID) {
			out = append(out, fmt.Sprintf("%s is resting after repeated failures, so %s answered", d.Backend.ID, t.Name()))
		}
	}
	return out
}

// failure kinds for attempts that got no usable answer.
type failure int

const (
	failConnect failure = iota
	failTimeout
	failStatus
)

// stopped handles an attempt cut short by the request's own context: the
// client left (nothing to write) or the total time ran out (504).
func (h *relay) stopped(w http.ResponseWriter, r *http.Request) {
	if errors.Is(r.Context().Err(), context.DeadlineExceeded) {
		h.fail(w, r, record.ErrTimeout, apierr.Timeout, fmt.Sprintf("request took longer than %s", h.s.cfg.Timeouts.Total))
		return
	}
	record.From(r.Context()).SetError(record.ErrClientClosed)
}

func classify(err error) failure {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return failConnect
		}
		return failTimeout
	}
	return failConnect
}

// prepared is what is sent to one target.
type prepared struct {
	ep      backend.Endpoint
	payload []byte
	tr      *translate.Request // nil on the passthrough path
}

// prepare builds the request for target t. A target of the client's own
// protocol gets the client's bytes with only the model changed; any other
// is translated, which may refuse.
func (h *relay) prepare(t routing.Target, body *backend.Body, hdr http.Header) (prepared, error) {
	if t.Backend.ImageURLs != config.ImageURLsAllow {
		if f := translate.ImageURLField(h.protocol.String(), body.Raw()); f != "" {
			return prepared{}, &translate.Refusal{Field: f, Reason: "images given by URL are not sent to this backend (image_urls: refuse); send the image data inline"}
		}
	}
	if t.Backend.Protocol() == h.protocol.String() {
		return prepared{ep: h.endpoint, payload: body.WithModel(t.Model)}, nil
	}
	o := translateOptions(t.Backend)
	if h.protocol == apierr.OpenAI {
		tr, err := translate.OpenAIToAnthropic(body.Raw(), t.Model, o)
		if err != nil {
			return prepared{}, err
		}
		return prepared{ep: backend.Messages, payload: tr.Body, tr: tr}, nil
	}
	tr, err := translate.AnthropicToOpenAI(body.Raw(), t.Model, o)
	if err != nil {
		return prepared{}, err
	}
	// Beta flags select vendor-side features; an OpenAI-style backend never
	// sees them. Dropped and listed.
	if hdr.Get("Anthropic-Beta") != "" {
		tr.Adjusted = translate.MergeAdjusted(tr.Adjusted, []string{"anthropic_beta"})
	}
	return prepared{ep: backend.ChatCompletions, payload: tr.Body, tr: tr}, nil
}

func translateOptions(b config.Backend) translate.Options {
	o := translate.Options{
		DefaultMaxTokens: b.DefaultMaxTokens,
		KeepSampling:     b.Sampling == config.SamplingKeep,
		MaxTokensField:   b.MaxTokensField,
		StreamUsage:      b.WantsStreamUsage(),
		DropEffort:       b.ReasoningEffort == config.EffortDrop,
	}
	if o.DefaultMaxTokens <= 0 {
		o.DefaultMaxTokens = config.DefaultMaxTokens
	}
	return o
}

func (h *relay) attempt(w http.ResponseWriter, r *http.Request, dec routing.Decision, body *backend.Body, conv *conversationState) {
	rec := record.From(r.Context())
	targets := h.order(dec)
	var failed, fellFrom []string
	var refusal string
	refused := 0
	last := failConnect
	for i, t := range targets {
		reasonFor := func() string {
			reason := dec.Reason
			if len(failed) > 0 {
				reason = routing.FellBack(dec.Reason, failed, t)
				rec.FellBackFrom = fellFrom
			}
			if rested := h.restedBefore(dec, t); len(rested) > 0 {
				reason += "; " + strings.Join(rested, "; ")
			}
			return reason
		}
		if h.endpoint == backend.CountTokens && t.Backend.Protocol() != h.protocol.String() {
			h.setRoute(w, rec, dec, t, reasonFor()+"; token count estimated locally, "+t.Backend.ID+" cannot count")
			h.estimate(w, r, body)
			return
		}
		p, err := h.prepare(t, body, r.Header)
		if err != nil {
			ref, ok := translate.IsRefusal(err)
			if !ok {
				ref = &translate.Refusal{Field: "body", Reason: err.Error()}
			}
			// The client may see its own field named, made safe; the record
			// gets fixed words only.
			msg := fmt.Sprintf("%s (the route leads to %s, an %s-style backend, which cannot take this request as it is)", clientText(ref.Error()), t.Name(), t.Backend.Protocol())
			if refusal == "" {
				refusal = msg
			}
			refused++
			failed = append(failed, fmt.Sprintf("%s cannot take this request (a part of it cannot be translated)", t.Name()))
			fellFrom = append(fellFrom, t.Backend.ID)
			continue
		}
		client, _ := h.s.backends.Client(t.Backend.ID)
		ctx, cancel := context.WithCancel(r.Context())
		resp, err := client.Do(ctx, p.ep, p.payload, r.Header)
		if err != nil {
			cancel()
			if r.Context().Err() != nil {
				h.stopped(w, r)
				return
			}
			if errors.Is(err, backend.ErrRedirect) {
				h.setRoute(w, rec, dec, t, dec.Reason)
				h.fail(w, r, errRedirect, apierr.BadGateway, fmt.Sprintf("backend %s answered with a redirect, which is not followed", t.Backend.ID))
				return
			}
			h.s.backends.Report(t.Backend.ID, false)
			last = classify(err)
			what := "could not be reached"
			if last == failTimeout {
				what = fmt.Sprintf("gave no first byte within %s", h.s.cfg.Timeouts.FirstByte)
			}
			failed = append(failed, fmt.Sprintf("%s %s", t.Name(), what))
			fellFrom = append(fellFrom, t.Backend.ID)
			continue
		}
		unavailable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		// A stream is judged when it ends (see pass and streamTranslated), so
		// a backend that breaks mid-stream is rested like one that is down.
		if streams := resp.StatusCode < 300 && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"); !streams {
			h.s.backends.Report(t.Backend.ID, !unavailable)
		}
		if unavailable && i < len(targets)-1 {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			cancel()
			last = failStatus
			failed = append(failed, fmt.Sprintf("%s answered %d", t.Name(), resp.StatusCode))
			fellFrom = append(fellFrom, t.Backend.ID)
			continue
		}
		conv.answered(h.s, rec, t)
		h.setRoute(w, rec, dec, t, reasonFor())
		if p.tr != nil {
			h.passTranslated(w, r, resp, t, cancel, p.tr)
			return
		}
		rec.RelayMode = record.ModePassthrough
		h.pass(w, r, resp, t, cancel)
		return
	}

	// Every allowed target failed without an answer to pass on.
	t := targets[len(targets)-1]
	reason := fmt.Sprintf("%s; %s; no target left", dec.Reason, strings.Join(failed, "; "))
	if len(fellFrom) > 1 {
		rec.FellBackFrom = fellFrom[:len(fellFrom)-1]
	}
	h.setRoute(w, rec, dec, t, reason)
	switch {
	case refused == len(targets):
		h.fail(w, r, errRefused, apierr.InvalidRequest, refusal)
	case last == failTimeout:
		h.fail(w, r, errBackendTimeout, apierr.Timeout, reason)
	default:
		h.fail(w, r, errBackendDown, apierr.BadGateway, reason)
	}
}

// setRoute fills the route headers and the record's target fields.
func (h *relay) setRoute(w http.ResponseWriter, rec *record.Record, dec routing.Decision, t routing.Target, reason string) {
	hd := w.Header()
	hd.Set(HeaderBackend, t.Backend.ID)
	hd.Set(HeaderModel, routing.HeaderSafe(t.Model))
	hd.Set(HeaderRule, dec.Rule)
	hd.Set(HeaderReason, routing.HeaderSafe(reason))
	if rec.Affinity != "" {
		hd.Set(HeaderAffinity, rec.Affinity)
	}
	rec.Backend, rec.BackendKind, rec.Where = t.Backend.ID, t.Backend.Kind, t.Backend.Where
	rec.Model, rec.Reason = t.Model, reason
}

// pass relays a backend answer: buffered for an ordinary response, copied
// read by read for an event stream.
func (h *relay) pass(w http.ResponseWriter, r *http.Request, resp *http.Response, t routing.Target, cancel context.CancelFunc) {
	defer cancel()
	defer resp.Body.Close()
	rec := record.From(r.Context())
	rec.BackendStatus = resp.StatusCode
	backend.CopyResponseHeaders(w.Header(), resp.Header)

	if resp.StatusCode >= 400 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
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
		if resp.StatusCode >= 400 {
			h.backendError(w, r, resp.StatusCode, t, data, false)
			return
		}
		u := backend.UsageFromBody(data)
		setTokens(rec, u.In, u.Out, u.CacheRead, u.CacheWrite)
		w.WriteHeader(resp.StatusCode)
		w.Write(data)
		return
	}

	rec.Streaming = true
	out := newStreamOut(w, h.s.cfg.Timeouts.StreamIdle.D(), rec, cancel)
	w.WriteHeader(resp.StatusCode)
	out.rc.Flush()
	var idleFired atomic.Bool
	timer := out.idleTimer(&idleFired)
	defer timer.Stop()
	var sniff backend.StreamSniffer
	defer func() { setTokens(rec, sniff.In, sniff.Out, sniff.CacheRead, sniff.CacheWrite) }()
	isSSE := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	buf := make([]byte, streamBufSize)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			timer.Reset(out.idle)
			if !out.write(buf[:n]) {
				out.end()
				return
			}
			sniff.Write(buf[:n])
		}
		if err == io.EOF {
			// A stream counts as a success for the backend only once it is whole.
			h.s.backends.Report(t.Backend.ID, true)
			out.end()
			return
		}
		if err != nil {
			if !h.streamFailed(r, t, out, &idleFired) {
				out.end()
				return
			}
			var frame []byte
			if isSSE {
				frame = errorFrame(h.protocol, apierr.BadGateway, fmt.Sprintf("the stream from backend %s broke off; the answer is incomplete", t.Backend.ID), rec.RequestID)
			}
			out.abort(frame)
		}
	}
}

// streamFailed classifies a read error on a backend stream and records it.
// It reports true when the backend is at fault, after marking it failed;
// false when the client went away, stalled, or the request ran out of time.
func (h *relay) streamFailed(r *http.Request, t routing.Target, out *streamOut, idleFired *atomic.Bool) bool {
	rec := out.rec
	switch {
	case out.gone:
		return false
	case errors.Is(r.Context().Err(), context.Canceled) && !idleFired.Load():
		rec.SetError(record.ErrClientClosed)
		return false
	case r.Context().Err() != nil && !idleFired.Load():
		rec.SetError(record.ErrTimeout)
		return false
	case idleFired.Load():
		rec.SetError(errStreamIdle)
	default:
		rec.SetError(errStreamBroken)
	}
	h.s.backends.Report(t.Backend.ID, false)
	return true
}

// maxClientText caps client-derived text echoed in an error message.
const maxClientText = 300

// clientText makes text that may hold a client's own field names fit to
// send back in an error: control and formatting characters become '?', and
// it is clipped.
func clientText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= maxClientText {
			b.WriteString("...")
			break
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// backendError answers for a backend's error. A 401 or 403 is about the
// gateway's own credential, not the client: the client gets a 502 made
// here, and the server log gets the status (never the body, which may echo
// the credential). Any other error goes to the client only if its body has
// the backend kind's documented error shape (translated when the protocols
// differ); otherwise the client gets an error made here with the same
// status. Either way the response is JSON with nosniff, never the backend's
// own content type.
func (h *relay) backendError(w http.ResponseWriter, r *http.Request, status int, t routing.Target, data []byte, translated bool) {
	rec := record.From(r.Context())
	hd := w.Header()
	hd.Set("Content-Type", "application/json")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Del("Content-Length")
	hd.Del("Content-Encoding")
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		h.s.logger.Error("backend refused the gateway's credential", "request_id", rec.RequestID,
			"backend", t.Backend.ID, "status", status)
		h.fail(w, r, errBackendAuth, apierr.BadGateway,
			fmt.Sprintf("backend %s refused the gateway's credential; the gateway's operator must fix its configuration", t.Backend.ID))
		return
	}
	rec.SetError(errBackendStatus)
	if !translate.IsErrorBody(t.Backend.Protocol(), data) {
		data = []byte(fmt.Sprintf(`{"error":{"message":"backend %s answered %d without a recognisable error body"}}`, t.Backend.ID, status))
		translated = true // reshape the body made here into the client's protocol
	}
	if translated {
		if h.protocol == apierr.OpenAI {
			data = translate.ErrorToOpenAI(status, data)
		} else {
			data = translate.ErrorToAnthropic(status, data, RequestIDFrom(r.Context()))
		}
	}
	w.WriteHeader(status)
	w.Write(data)
}
