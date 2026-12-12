package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// requestIDStub answers every turn with one short text so all three protocols
// reach their normal response paths.
func requestIDStub(t *testing.T) *Server {
	t.Helper()
	stub := newGatewayStub(t)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "pong"}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 3, "output_tokens": 1}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "pong"}})
	}
	return newGatewayServer(t, stub.srv.URL)
}

// Every /v1 answer carries the same id in both header conventions, including
// refusals that never reach a completion handler.
func TestRequestIDOnEveryV1Response(t *testing.T) {
	srv := requestIDStub(t)
	chat := `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`
	chatStream := `{"model":"quick-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	messages := `{"model":"quick-fast","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	messagesStream := `{"model":"quick-fast","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	responses := `{"model":"quick-fast","input":"hi"}`
	badModel := `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name       string
		method     string
		path       string
		key        string
		body       string
		status     int
		wantPrefix string
	}{
		{"chat", http.MethodPost, "/v1/chat/completions", "sk-test", chat, http.StatusOK, "chatcmpl-"},
		{"chat stream", http.MethodPost, "/v1/chat/completions", "sk-test", chatStream, http.StatusOK, "chatcmpl-"},
		{"messages", http.MethodPost, "/v1/messages", "sk-test", messages, http.StatusOK, "msg_"},
		{"messages stream", http.MethodPost, "/v1/messages", "sk-test", messagesStream, http.StatusOK, "msg_"},
		{"responses", http.MethodPost, "/v1/responses", "sk-test", responses, http.StatusOK, "resp_"},
		{"models", http.MethodGet, "/v1/models", "sk-test", "", http.StatusOK, "req_"},
		{"key", http.MethodGet, "/v1/key", "sk-test", "", http.StatusOK, "req_"},
		{"chat model error", http.MethodPost, "/v1/chat/completions", "sk-test", badModel, http.StatusBadRequest, "chatcmpl-"},
		{"messages model error", http.MethodPost, "/v1/messages", "sk-test", badModel, http.StatusBadRequest, "msg_"},
		{"responses model error", http.MethodPost, "/v1/responses", "sk-test", badModel, http.StatusBadRequest, "resp_"},
		{"bad key", http.MethodPost, "/v1/chat/completions", "sk-wrong", chat, http.StatusUnauthorized, "chatcmpl-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := serve(t, srv, tc.method, tc.path, tc.key, tc.body, nil)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			openaiID := w.Header().Get("X-Request-Id")
			anthropicID := w.Header().Get("Request-Id")
			if openaiID == "" || anthropicID == "" {
				t.Fatalf("headers = %q / %q, want both ids", openaiID, anthropicID)
			}
			if openaiID != anthropicID {
				t.Fatalf("ids differ: %q vs %q", openaiID, anthropicID)
			}
			if !strings.HasPrefix(openaiID, tc.wantPrefix) {
				t.Fatalf("id %q does not start with %q", openaiID, tc.wantPrefix)
			}
		})
	}
}

// CORS exposes both headers to browser clients.
func TestRequestIDExposedToCORS(t *testing.T) {
	srv := newTestServer(t)
	w := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", map[string]string{"Origin": "https://example.com"})
	if got := w.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, "X-Request-Id") || !strings.Contains(got, "Request-Id") {
		t.Fatalf("Access-Control-Expose-Headers = %q", got)
	}
}
