package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

// A reply that only says the client tools are unavailable is retried once
// on a fresh session, on another account where there is one, and the
// client sees only the retry; the retry's own reply passes on as it is.
func TestSoftRefusalRetriedOnFreshSession(t *testing.T) {
	const refusal = "I can't see the client tools in this session, so I can't read a.go for you."
	const body = `{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"read a.go"}],` +
		`"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`
	for _, tc := range []struct {
		name     string
		accounts []string
		refusals int32
	}{
		{"another account", []string{"a1", "a2"}, 1},
		{"one account", []string{"a1"}, 1},
		{"the retry refuses too", []string{"a1", "a2"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, tc.accounts...)
			var users atomic.Int32
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				if users.Add(1) <= tc.refusals {
					_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": refusal}})
					complete(ws, refusal)
					return
				}
				stub.mu.Lock()
				alias := stub.toolAlias
				stub.mu.Unlock()
				_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
					"tool_call_id": "tc1", "tool_name": alias, "arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
				}})
			}
			response := postAPI(srv, "/v1/chat/completions", body)
			text := response.Body.String()
			if response.Code != http.StatusOK {
				t.Fatalf("%d %s", response.Code, text)
			}
			stub.mu.Lock()
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			if len(tokens) != 2 || users.Load() != 2 {
				t.Fatalf("one retry on a fresh session: dials=%v user messages=%d", tokens, users.Load())
			}
			if len(tc.accounts) > 1 && tokens[0] == tokens[1] {
				t.Fatalf("the retry must prefer another account, both went to %s", tokens[0])
			}
			if tc.refusals > 1 {
				if strings.Count(text, "can't see the client tools") != 1 || strings.Contains(text, "tool_calls") {
					t.Fatalf("the last attempt's reply passes on once, as it is:\n%s", text)
				}
				return
			}
			if strings.Contains(text, "client tools") || !strings.Contains(text, `"name":"read_file"`) {
				t.Fatalf("the client must see only the retry's tool call:\n%s", text)
			}
		})
	}
}
