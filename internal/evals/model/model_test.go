package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExtractCode(t *testing.T) {
	cases := []struct {
		name, reply, ident, want string
		ok                       bool
	}{
		{"fenced", "Sure!\n```go\nfunc F() {}\n```\nDone.", "F", "func F() {}", true},
		{"think first", "<think>maybe ```go\nfunc Wrong() {}\n```</think>\n```go\nfunc F() int { return 1 }\n```", "F", "func F() int { return 1 }", true},
		{"unclosed think", "```js\nfunction f() {}\n```\n<think>and then", "f", "function f() {}", true},
		{"prefers block naming ident", "```go\nfunc helperWithLongName() { a(); b(); c() }\n```\n```go\nfunc F() {}\n```", "F", "func F() {}", true},
		{"no fence", "Here you go:\nfunc F() {\n\treturn\n}", "F", "func F() {\n\treturn\n}", true},
		{"unterminated fence", "```go\nfunc F() {}\n", "F", "func F() {}", true},
		{"prose", "I cannot help with that.", "F", "", false},
		{"empty", "  ", "F", "", false},
	}
	for _, c := range cases {
		got, ok := ExtractCode(c.reply, c.ident)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got %q %v, want %q %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestExtractChoice(t *testing.T) {
	cases := map[string]string{
		"ANSWER: C":                          "C",
		"The answer is **B**.":               "B",
		"<think>A? no.</think>\nANSWER: D":   "D",
		"B":                                  "B",
		"C) `foo` in a.go":                   "C",
		"Option A looks right but ANSWER: B": "B",
		"ANSWER: H":                          "",
		"no idea":                            "",
	}
	for in, want := range cases {
		if got := ExtractChoice(in, 4); got != want {
			t.Errorf("ExtractChoice(%q) = %q, want %q", in, got, want)
		}
	}
}

func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		w.(http.Flusher).Flush()
	}
}

func TestChatStreaming(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "bad", 400)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		sse(w,
			`{"choices":[{"delta":{"content":"hel"}}]}`,
			`{"choices":[{"delta":{"reasoning":"hmm"}}]}`,
			`{"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2}}`,
			`[DONE]`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1/", Key: "k"}
	rep, err := c.Chat(context.Background(), Request{Model: "m", System: "s", User: "u", MaxTokens: 5,
		Extra: map[string]any{"reasoning_effort": "none"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Text != "hello" || rep.PromptTokens != 11 || rep.CompletionTokens != 2 || rep.FinishReason != "stop" {
		t.Fatalf("reply: %+v", rep)
	}
	if rep.TTFB <= 0 || rep.Total < rep.TTFB {
		t.Fatalf("timings: %+v", rep)
	}
	if got["model"] != "m" || got["stream"] != true || got["reasoning_effort"] != "none" || got["max_tokens"] != float64(5) {
		t.Fatalf("request: %v", got)
	}
}

func TestChatNonStreamingAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("x") {
		case "":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"whole"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`)
		}
	}))
	defer srv.Close()
	rep, err := (&Client{BaseURL: srv.URL}).Chat(context.Background(), Request{Model: "m"})
	if err != nil || rep.Text != "whole" || rep.CompletionTokens != 4 || rep.FinishReason != "length" {
		t.Fatalf("%+v %v", rep, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	defer bad.Close()
	if _, err := (&Client{BaseURL: bad.URL}).Chat(context.Background(), Request{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("status error: %v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"choices":[{"delta":{"content":"a"}}]}`)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	_, err = (&Client{BaseURL: slow.URL}).Chat(context.Background(), Request{Timeout: 200 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout: %v", err)
	}

	inStream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, `{"error":{"message":"overloaded"}}`)
	}))
	defer inStream.Close()
	if _, err := (&Client{BaseURL: inStream.URL}).Chat(context.Background(), Request{}); err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("stream error: %v", err)
	}
}

func TestChatTools(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		if r.Header.Get("x-songbird-task") != "research" {
			http.Error(w, "no hint", 400)
			return
		}
		w.Header().Set("x-songbird-backend", "local")
		w.Header().Set("x-songbird-model", "small")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"c1","type":"function",
			"function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":12,"completion_tokens":3}}`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL}
	rep, err := c.ChatTools(context.Background(), ToolRequest{Model: "m", Messages: []Message{{Role: "user", Content: "q"}},
		Tools:   []Tool{{Name: "read_file", Parameters: map[string]any{"type": "object"}}},
		Headers: map[string]string{"x-songbird-task": "research"}})
	if err != nil || len(rep.Message.ToolCalls) != 1 || rep.Message.ToolCalls[0].Function.Arguments != `{"path":"a.go"}` ||
		rep.PromptTokens != 12 || rep.FinishReason != "tool_calls" || rep.Backend != "local" || rep.Model != "small" {
		t.Fatalf("%+v %v", rep, err)
	}
	if got["stream"] != false || len(got["tools"].([]any)) != 1 {
		t.Errorf("request: %v", got)
	}
	if _, err := c.ChatTools(context.Background(), ToolRequest{Model: "m"}); err == nil {
		t.Error("a 400 is an error")
	}
}
