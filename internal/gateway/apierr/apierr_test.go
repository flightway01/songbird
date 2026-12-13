package apierr

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestProtocolFor(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]Protocol{
		"/v1/messages": Anthropic, "/v1/messages/count_tokens": Anthropic,
		"/v1/chat/completions": OpenAI, "/v1/models": OpenAI, "/v1/messagesx": OpenAI, "/": OpenAI,
	} {
		if got := ProtocolFor(path); got != want {
			t.Errorf("ProtocolFor(%q) = %v", path, got)
		}
	}
	if Anthropic.String() != "anthropic" || OpenAI.String() != "openai" {
		t.Error("String")
	}
}

func TestShapes(t *testing.T) {
	t.Parallel()
	for k := InvalidRequest; k <= Timeout; k++ {
		if _, ok := shapes[k]; !ok {
			t.Errorf("kind %d has no shape", k)
		}
	}
	if Status(Kind(999)) != 500 {
		t.Error("unknown kind should be 500")
	}

	rec := httptest.NewRecorder()
	rec.Header().Set(HeaderRequestID, "req_1")
	req := httptest.NewRequest("POST", "/v1/messages", nil)
	WriteFor(rec, req, Authentication, "invalid API key")
	if rec.Code != 401 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, headers %v", rec.Code, rec.Header())
	}
	var a struct {
		Type  string `json:"type"`
		Error struct {
			Type, Message string
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if a.Type != "error" || a.Error.Type != "authentication_error" || a.Error.Message != "invalid API key" || a.RequestID != "req_1" {
		t.Errorf("anthropic body: %s", rec.Body)
	}

	rec = httptest.NewRecorder()
	WriteFor(rec, httptest.NewRequest("POST", "/v1/chat/completions", nil), TooLarge, "too big")
	var o struct {
		Error struct {
			Message, Type, Code string
			Param               *string
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &o); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 413 || o.Error.Type != "invalid_request_error" || o.Error.Code != "request_too_large" || o.Error.Message != "too big" {
		t.Errorf("openai body: %d %s", rec.Code, rec.Body)
	}
	if b := Body(OpenAI, Kind(999), "x", ""); len(b) == 0 {
		t.Error("unknown kind body empty")
	}
}
