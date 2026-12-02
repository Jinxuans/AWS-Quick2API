package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// Quick sometimes starts a session without the client tools: the reply comes
// before the skill preload is confirmed. The gateway retries the request on a
// fresh session, up to the retry cap, and then reports the failure instead of
// answering in text that the tools are unavailable.
func TestSkillPreloadMissIsRetriedThenReported(t *testing.T) {
	stub := newGatewayStub(t)
	stub.noPreloadConfirm = true
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "I cannot use the tools."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "I cannot use the tools."}})
	}
	body := `{"model":"quick-opus-5.5","max_tokens":256,"messages":[{"role":"user","content":"read a.go"}],
		"tools":[{"name":"read_file","description":"Read","input_schema":{"type":"object"}}]}`

	response := postJSONTo(t, srv, "/v1/messages", body)
	if response.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 once the retries are used up: %s", response.Code, response.Body.String())
	}
	if text := response.Body.String(); !strings.Contains(text, "gave up") && !strings.Contains(text, "client tools") {
		t.Fatalf("the error should say the client tools were not loaded: %s", text)
	}
	if strings.Contains(response.Body.String(), "I cannot use the tools") {
		t.Fatalf("a reply without the client tools must not reach the client: %s", response.Body.String())
	}
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials < 2 {
		t.Fatalf("the request was not retried on a fresh session: %d dials", dials)
	}
}

// With the preload confirmed the same request is answered normally.
func TestSkillPreloadConfirmedRequestSucceeds(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Hello."}})
	}
	body := `{"model":"quick-opus-5.5","max_tokens":256,"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"read_file","description":"Read","input_schema":{"type":"object"}}]}`
	if response := postJSONTo(t, srv, "/v1/messages", body); response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
}
