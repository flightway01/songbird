// Package apierr writes errors in the shape of the protocol the client spoke,
// so a client's own error handling works against the gateway.
//
// OpenAI style:    {"error":{"message","type","param","code"}}
// Anthropic style: {"type":"error","error":{"type","message"},"request_id"}
//
// Every gateway error goes through Write, from the middleware, the endpoints
// and (in later slices) the relay.
package apierr

import (
	"encoding/json"
	"net/http"
	"strings"
)

// HeaderRequestID carries the gateway's request id on every response.
const HeaderRequestID = "x-songbird-request-id"

// Protocol is the inbound API style.
type Protocol int

const (
	// OpenAI is the chat-completions style; also used for paths outside both APIs.
	OpenAI Protocol = iota
	// Anthropic is the messages style.
	Anthropic
)

// String is the name used in the route record.
func (p Protocol) String() string {
	if p == Anthropic {
		return "anthropic"
	}
	return "openai"
}

// ProtocolFor picks the error style for a request path: Anthropic under
// /v1/messages, OpenAI everywhere else.
func ProtocolFor(path string) Protocol {
	if path == "/v1/messages" || strings.HasPrefix(path, "/v1/messages/") {
		return Anthropic
	}
	return OpenAI
}

// Kind is what went wrong, independent of protocol.
type Kind int

// Kinds of error.
const (
	InvalidRequest Kind = iota
	Authentication
	Permission
	NotFound
	MethodNotAllowed
	TooLarge
	RateLimited
	Internal
	NotImplemented
	BadGateway
	Unavailable
	Timeout
)

type shape struct {
	status        int
	openaiType    string
	openaiCode    string
	anthropicType string
}

var shapes = map[Kind]shape{
	InvalidRequest:   {http.StatusBadRequest, "invalid_request_error", "invalid_request", "invalid_request_error"},
	Authentication:   {http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "authentication_error"},
	Permission:       {http.StatusForbidden, "invalid_request_error", "permission_denied", "permission_error"},
	NotFound:         {http.StatusNotFound, "invalid_request_error", "not_found", "not_found_error"},
	MethodNotAllowed: {http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "invalid_request_error"},
	TooLarge:         {http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request_too_large"},
	RateLimited:      {http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "rate_limit_error"},
	Internal:         {http.StatusInternalServerError, "server_error", "internal_error", "api_error"},
	NotImplemented:   {http.StatusNotImplemented, "server_error", "not_implemented", "api_error"},
	BadGateway:       {http.StatusBadGateway, "server_error", "bad_gateway", "api_error"},
	Unavailable:      {http.StatusServiceUnavailable, "server_error", "service_unavailable", "api_error"},
	Timeout:          {http.StatusGatewayTimeout, "server_error", "timeout", "timeout_error"},
}

// Status is the HTTP status for a kind.
func Status(k Kind) int {
	if s, ok := shapes[k]; ok {
		return s.status
	}
	return http.StatusInternalServerError
}

type openaiBody struct {
	Error openaiError `json:"error"`
}

type openaiError struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

type anthropicBody struct {
	Type      string         `json:"type"`
	Error     anthropicError `json:"error"`
	RequestID string         `json:"request_id,omitempty"`
}

type anthropicError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// Body returns the JSON error body for a protocol, kind and message.
func Body(p Protocol, k Kind, message, requestID string) []byte {
	s, ok := shapes[k]
	if !ok {
		s = shapes[Internal]
	}
	var v any
	if p == Anthropic {
		v = anthropicBody{Type: "error", Error: anthropicError{Type: s.anthropicType, Message: message}, RequestID: requestID}
	} else {
		v = openaiBody{Error: openaiError{Message: message, Type: s.openaiType, Code: s.openaiCode}}
	}
	b, _ := json.Marshal(v) // plain structs of strings cannot fail
	return b
}

// Write sends an error response in protocol p. The request id is read from
// the response's HeaderRequestID, which the gateway sets first thing.
func Write(w http.ResponseWriter, p Protocol, k Kind, message string) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Del("Content-Length")
	w.WriteHeader(Status(k))
	w.Write(Body(p, k, message, h.Get(HeaderRequestID)))
}

// WriteFor sends an error in the protocol of r's path.
func WriteFor(w http.ResponseWriter, r *http.Request, k Kind, message string) {
	Write(w, ProtocolFor(r.URL.Path), k, message)
}
