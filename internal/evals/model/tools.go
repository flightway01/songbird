package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Message is one OpenAI-style chat message, as the loop keeps them.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is one call the model asked for. Arguments is the raw JSON
// string the model wrote; it may not parse.
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// Tool describes a tool offered to the model.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any // a JSON schema object
}

// ToolRequest is one step of a tool loop.
type ToolRequest struct {
	Model       string
	Messages    []Message
	Tools       []Tool
	MaxTokens   int
	Temperature float64
	Seed        int64
	Extra       map[string]any
	Timeout     time.Duration
	Headers     map[string]string
}

// ToolReply is the model's answer to one step.
type ToolReply struct {
	Message          Message
	Total            time.Duration
	PromptTokens     int
	CompletionTokens int
	FinishReason     string
	Backend, Model   string // where the Songbird gateway sent it, if it was the gateway
}

// ChatTools sends one non-streaming request offering tools and returns the
// assistant's message: text, tool calls, or both.
func (c *Client) ChatTools(ctx context.Context, r ToolRequest) (ToolReply, error) {
	tools := make([]map[string]any, 0, len(r.Tools))
	for _, t := range r.Tools {
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Name, "description": t.Description, "parameters": t.Parameters}})
	}
	body := map[string]any{
		"model": r.Model, "stream": false, "temperature": r.Temperature, "seed": r.Seed,
		"messages": r.Messages, "tools": tools,
	}
	if r.MaxTokens > 0 {
		body["max_tokens"] = r.MaxTokens
	}
	for k, v := range r.Extra {
		body[k] = v
	}
	b, err := json.Marshal(body)
	if err != nil {
		return ToolReply{}, err
	}
	if r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return ToolReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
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
		return ToolReply{Total: time.Since(start)}, timeoutOr(ctx, err)
	}
	defer resp.Body.Close()
	out := ToolReply{Backend: resp.Header.Get("x-songbird-backend"), Model: resp.Header.Get("x-songbird-model")}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	out.Total = time.Since(start)
	if err != nil {
		return out, timeoutOr(ctx, err)
	}
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("endpoint answered %d: %s", resp.StatusCode, oneLine(string(raw[:min(len(raw), 512)])))
	}
	var whole struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &whole); err != nil {
		return out, fmt.Errorf("unreadable reply: %w", err)
	}
	if len(whole.Choices) == 0 {
		return out, fmt.Errorf("reply has no choices")
	}
	out.Message = whole.Choices[0].Message
	out.Message.Role = "assistant"
	out.FinishReason = whole.Choices[0].FinishReason
	if whole.Usage != nil {
		out.PromptTokens, out.CompletionTokens = whole.Usage.PromptTokens, whole.Usage.CompletionTokens
	}
	return out, nil
}
