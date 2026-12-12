package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// The serving account's identity reaches no client: neither the reply text
// nor a tool call's arguments carry it, in the non-stream body of every
// protocol or in a stream, and the arguments stay valid JSON.
func TestRepliesCarryNoAccountIdentity(t *testing.T) {
	const arn = "arn:aws:quicksight:us-east-1:123456789012:user/default/alexander.doe@example.com"
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, arn)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Writing for alexander.doe@example."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "com (account 123456789012)."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1", "tool_name": alias,
			"arguments": map[string]any{"params": map[string]any{"path": "NOTICE", "content": "Copyright alexander.doe@example.com\n" + arn}},
		}})
	}
	const (
		chatTools      = `"tools":[{"type":"function","function":{"name":"write_file","parameters":{"type":"object"}}}]`
		responsesTools = `"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}}]`
		messagesTools  = `"tools":[{"name":"write_file","input_schema":{"type":"object"}}]`
	)
	for _, tc := range []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"write it"}],` + chatTools + `}`},
		{"chat stream", "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"write it"}],` + chatTools + `}`},
		{"responses", "/v1/responses", `{"model":"quick-opus-5.5","input":"write it",` + responsesTools + `}`},
		{"messages", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":1024,"messages":[{"role":"user","content":"write it"}],` + messagesTools + `}`},
	} {
		response := postJSONTo(t, srv, tc.path, tc.body)
		body := response.Body.String()
		if response.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", tc.name, response.Code, body)
		}
		if strings.Contains(body, "alexander.doe") || strings.Contains(body, "123456789012") {
			t.Fatalf("%s: the account's identity reached the client:\n%s", tc.name, body)
		}
		// A stream splits the text where the email was held back.
		want := []string{"Writing for user@example.com (account 000000000000).", "default/user"}
		if strings.HasSuffix(tc.name, "stream") {
			want = []string{"Writing for ", "user@example.com (account 000000000000).", "default/user"}
		}
		for _, part := range want {
			if !strings.Contains(body, part) {
				t.Fatalf("%s: the reply lacks %q:\n%s", tc.name, part, body)
			}
		}
		if tc.name != "chat" {
			continue
		}
		var completion struct {
			Choices []struct {
				Message struct {
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(body), &completion); err != nil || len(completion.Choices) != 1 || len(completion.Choices[0].Message.ToolCalls) != 1 {
			t.Fatalf("unexpected completion %v: %s", err, body)
		}
		var arguments map[string]string
		if err := json.Unmarshal([]byte(completion.Choices[0].Message.ToolCalls[0].Function.Arguments), &arguments); err != nil ||
			arguments["content"] != "Copyright user@example.com\narn:aws:quicksight:us-east-1:000000000000:user/default/user" || arguments["path"] != "NOTICE" {
			t.Fatalf("tool arguments must stay JSON with the identity replaced: %v %q", err, completion.Choices[0].Message.ToolCalls[0].Function.Arguments)
		}
	}
}
