// Package standin is a stand-in model engine for tests and demonstrations.
// It answers the same OpenAI-style API as the real engine's server
// (health, models, chat completions, completions), streaming canned tokens
// at a set rate, so the pool can be exercised without loading a model.
package standin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Options shape the stand-in's answers.
type Options struct {
	Alias    string        // model name it reports
	Tokens   int           // tokens per answer; default 8
	Interval time.Duration // between streamed tokens; default 10ms
	// FirstDelay is waited before the response header.
	FirstDelay time.Duration
	// Tag is added to every token so tests can tell engines apart.
	Tag string
	// Context, when positive, is the tokens of context per request: a
	// longer prompt (counted as words plus 5) is refused with a 400 shaped
	// like the real engine's.
	Context int
}

// PromptTokens is the stand-in's token count for a prompt: its words plus 5.
func PromptTokens(text string) int { return len(strings.Fields(text)) + 5 }

// Engine is a running stand-in handler.
type Engine struct {
	o        Options
	served   atomic.Int64
	inFlight atomic.Int64
	// Hang, when set, makes requests wait without answering until the
	// client leaves.
	Hang atomic.Bool
}

// New returns a stand-in engine.
func New(o Options) *Engine {
	if o.Tokens <= 0 {
		o.Tokens = 8
	}
	if o.Interval <= 0 {
		o.Interval = 10 * time.Millisecond
	}
	if o.Alias == "" {
		o.Alias = "standin"
	}
	return &Engine{o: o}
}

// Served is how many answers were completed.
func (e *Engine) Served() int64 { return e.served.Load() }

// InFlight is how many requests are being answered.
func (e *Engine) InFlight() int64 { return e.inFlight.Load() }

// ServeHTTP implements http.Handler.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/health":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	case "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{map[string]any{"id": e.o.Alias, "object": "model"}}})
	case "/v1/chat/completions", "/v1/completions":
		e.complete(w, r, r.URL.Path == "/v1/chat/completions")
	default:
		http.NotFound(w, r)
	}
}

func (e *Engine) complete(w http.ResponseWriter, r *http.Request, chat bool) {
	e.inFlight.Add(1)
	defer e.inFlight.Add(-1)
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Prompt   string `json:"prompt"`
		Messages []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
		return
	}
	if e.o.Context > 0 {
		text := req.Prompt
		for _, m := range req.Messages {
			if s, ok := m.Content.(string); ok {
				text += " " + s
			}
		}
		if n := PromptTokens(text); n > e.o.Context {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 400,
				"message": fmt.Sprintf("request (%d tokens) exceeds the available context size (%d tokens), try increasing it", n, e.o.Context),
				"type":    "exceed_context_size_error", "n_prompt_tokens": n, "n_ctx": e.o.Context}})
			return
		}
	}
	if e.Hang.Load() {
		<-r.Context().Done()
		return
	}
	if e.o.FirstDelay > 0 {
		select {
		case <-time.After(e.o.FirstDelay):
		case <-r.Context().Done():
			return
		}
	}
	model := e.o.Alias
	tok := func(i int) string { return fmt.Sprintf("tok%d%s ", i, e.o.Tag) }
	usage := map[string]int{"prompt_tokens": 5, "completion_tokens": e.o.Tokens, "total_tokens": 5 + e.o.Tokens}
	if !req.Stream {
		for i := 0; i < e.o.Tokens; i++ {
			select {
			case <-time.After(e.o.Interval):
			case <-r.Context().Done():
				return
			}
		}
		var b strings.Builder
		for i := 0; i < e.o.Tokens; i++ {
			b.WriteString(tok(i))
		}
		w.Header().Set("Content-Type", "application/json")
		choice := map[string]any{"index": 0, "finish_reason": "stop"}
		if chat {
			choice["message"] = map[string]any{"role": "assistant", "content": b.String()}
		} else {
			choice["text"] = b.String()
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "standin-1", "object": "chat.completion", "model": model,
			"choices": []any{choice}, "usage": usage})
		e.served.Add(1)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl := http.NewResponseController(w)
	fl.Flush()
	for i := 0; i < e.o.Tokens; i++ {
		select {
		case <-time.After(e.o.Interval):
		case <-r.Context().Done():
			return
		}
		chunk := map[string]any{"id": "standin-1", "object": "chat.completion.chunk", "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": tok(i)}, "finish_reason": nil}}}
		data, _ := json.Marshal(chunk)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return
		}
		if fl.Flush() != nil {
			return
		}
	}
	final := map[string]any{"id": "standin-1", "object": "chat.completion.chunk", "model": model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}, "usage": usage}
	data, _ := json.Marshal(final)
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", data)
	fl.Flush()
	e.served.Add(1)
}
