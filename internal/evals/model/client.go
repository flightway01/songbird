// Package model calls an OpenAI-style chat endpoint (in production the
// Songbird gateway, addressed as <backend>/<model>) and pulls answers out of
// the replies.
package model

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to one endpoint.
type Client struct {
	BaseURL string
	Key     string // may be empty
	HTTP    *http.Client
}

// Request is one chat call.
type Request struct {
	Model       string
	System      string
	User        string
	MaxTokens   int
	Temperature float64
	Seed        int64
	Extra       map[string]any
	Timeout     time.Duration
	Headers     map[string]string // extra request headers (the gateway's hints)
}

// Reply is what came back, with timings.
type Reply struct {
	Text             string
	TTFB             time.Duration // until the first byte of the response body
	Total            time.Duration
	PromptTokens     int
	CompletionTokens int
	FinishReason     string
	// Backend and Model are where the Songbird gateway sent the request
	// (its x-songbird-backend and x-songbird-model headers); empty when
	// the endpoint is not the gateway.
	Backend, Model string
}

// maxReply caps how much reply text is kept.
const maxReply = 1 << 20

// Chat sends one streaming chat request and collects the reply.
func (c *Client) Chat(ctx context.Context, r Request) (Reply, error) {
	body := map[string]any{
		"model":          r.Model,
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"temperature":    r.Temperature,
		"seed":           r.Seed,
		"messages": []map[string]string{
			{"role": "system", "content": r.System},
			{"role": "user", "content": r.User},
		},
	}
	if r.MaxTokens > 0 {
		body["max_tokens"] = r.MaxTokens
	}
	for k, v := range r.Extra {
		body[k] = v
	}
	b, err := json.Marshal(body)
	if err != nil {
		return Reply{}, err
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return Reply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	start := time.Now()
	resp, err := hc.Do(req)
	if err != nil {
		return Reply{Total: time.Since(start)}, timeoutOr(ctx, err)
	}
	defer resp.Body.Close()
	routed := Reply{Backend: resp.Header.Get("x-songbird-backend"), Model: resp.Header.Get("x-songbird-model")}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		routed.Total = time.Since(start)
		return routed, fmt.Errorf("endpoint answered %d: %s", resp.StatusCode, oneLine(string(msg)))
	}
	out := routed
	var text strings.Builder
	br := bufio.NewReaderSize(resp.Body, 64<<10)
	first := true
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "event-stream") {
		// A server that ignored stream: true.
		raw, err := io.ReadAll(io.LimitReader(br, maxReply))
		out.TTFB, out.Total = time.Since(start), time.Since(start)
		if err != nil {
			return out, timeoutOr(ctx, err)
		}
		return parseWhole(raw, out)
	}
	for {
		line, err := br.ReadString('\n')
		if first && len(line) > 0 {
			out.TTFB = time.Since(start)
			first = false
		}
		line = strings.TrimSpace(line)
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				break
			}
			var ev chunk
			if json.Unmarshal([]byte(data), &ev) == nil {
				for _, ch := range ev.Choices {
					if text.Len() < maxReply {
						text.WriteString(ch.Delta.Content)
					}
					if ch.FinishReason != "" {
						out.FinishReason = ch.FinishReason
					}
				}
				if ev.Usage != nil {
					out.PromptTokens, out.CompletionTokens = ev.Usage.PromptTokens, ev.Usage.CompletionTokens
				}
				if ev.Error != nil {
					out.Total = time.Since(start)
					return out, fmt.Errorf("endpoint error in stream: %s", oneLine(ev.Error.Message))
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			out.Text, out.Total = text.String(), time.Since(start)
			return out, timeoutOr(ctx, err)
		}
	}
	out.Text, out.Total = text.String(), time.Since(start)
	return out, nil
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func parseWhole(raw []byte, out Reply) (Reply, error) {
	var ev chunk
	if err := json.Unmarshal(raw, &ev); err != nil {
		return out, fmt.Errorf("endpoint reply is not JSON: %w", err)
	}
	for _, ch := range ev.Choices {
		out.Text += ch.Message.Content
		out.FinishReason = ch.FinishReason
	}
	if ev.Usage != nil {
		out.PromptTokens, out.CompletionTokens = ev.Usage.PromptTokens, ev.Usage.CompletionTokens
	}
	return out, nil
}

// ErrTimeout marks a call that ran out of time.
var ErrTimeout = errors.New("model call timed out")

func timeoutOr(ctx context.Context, err error) error {
	if ctx.Err() == context.DeadlineExceeded {
		return ErrTimeout
	}
	return err
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
