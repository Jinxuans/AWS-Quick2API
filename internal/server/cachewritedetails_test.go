package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/quick"
)

// OpenAI-format billing (new-api and similar) reads the cache split from
// prompt_tokens_details / input_tokens_details, and counts the write as part of
// the prompt total. A write reported only at the top level of usage is billed
// as plain input, so both OpenAI endpoints carry it in the details too, with
// the totals unchanged.
func TestOpenAIEndpointsReportCacheWriteInDetails(t *testing.T) {
	const (
		input, read, write, output = 4, 100, 40, 3
		prompt                     = input + read + write
	)
	cases := []struct {
		name    string
		path    string
		body    string
		stream  bool
		details func(usage map[string]any) map[string]any
		total   string // the key holding the prompt total
	}{
		{
			name: "chat/json", path: "/v1/chat/completions", total: "prompt_tokens",
			body:    `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`,
			details: func(u map[string]any) map[string]any { d, _ := u["prompt_tokens_details"].(map[string]any); return d },
		},
		{
			name: "chat/stream", path: "/v1/chat/completions", total: "prompt_tokens", stream: true,
			body:    `{"model":"quick-opus-5.5","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`,
			details: func(u map[string]any) map[string]any { d, _ := u["prompt_tokens_details"].(map[string]any); return d },
		},
		{
			name: "responses/json", path: "/v1/responses", total: "input_tokens",
			body:    `{"model":"quick-opus-5.5","input":"hi"}`,
			details: func(u map[string]any) map[string]any { d, _ := u["input_tokens_details"].(map[string]any); return d },
		},
		{
			name: "responses/stream", path: "/v1/responses", total: "input_tokens", stream: true,
			body:    `{"model":"quick-opus-5.5","stream":true,"input":"hi"}`,
			details: func(u map[string]any) map[string]any { d, _ := u["input_tokens_details"].(map[string]any); return d },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newGatewayServer(t, stub.srv.URL)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				gatewayFrame(ws, "text_delta", map[string]any{"delta": "Hello."})
				gatewayFrame(ws, "turn_usage", map[string]any{
					"input_tokens": input, "cache_read_tokens": read, "cache_write_tokens": write, "output_tokens": output,
				})
				gatewayFrame(ws, "message_complete", map[string]any{"text": "Hello."})
			}
			response := postJSONTo(t, srv, tc.path, tc.body)
			if response.Code != http.StatusOK {
				t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
			}

			var usage map[string]any
			if tc.stream {
				for _, frame := range namedFrames(response.Body.String()) {
					if u, ok := frame.data["usage"].(map[string]any); ok {
						usage = u
					}
					if resp, ok := frame.data["response"].(map[string]any); ok {
						if u, ok := resp["usage"].(map[string]any); ok {
							usage = u
						}
					}
				}
			} else {
				var parsed struct {
					Usage map[string]any `json:"usage"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &parsed); err != nil {
					t.Fatalf("invalid body: %v\n%s", err, response.Body.String())
				}
				usage = parsed.Usage
			}
			if usage == nil {
				t.Fatalf("no usage in the response:\n%s", response.Body.String())
			}
			if numberOf(usage[tc.total]) != prompt {
				t.Fatalf("%s = %v, want %d (read and write stay inside the prompt total)\n%v", tc.total, usage[tc.total], prompt, usage)
			}
			details := tc.details(usage)
			if numberOf(details["cached_tokens"]) != read || numberOf(details["cache_creation_input_tokens"]) != write || numberOf(details["cache_write_tokens"]) != write {
				t.Fatalf("details must carry the read %d and the write %d under both names, got %v", read, write, details)
			}
		})
	}
}

// A Responses reply that wrote nothing to the cache adds no write field.
func TestResponsesUsageOmitsCacheWriteWhenNone(t *testing.T) {
	details, _ := responsesUsage(&quick.TurnUsage{InputTokens: 4, CacheReadTokens: 100, OutputTokens: 3})["input_tokens_details"].(map[string]any)
	if _, has := details["cache_creation_input_tokens"]; has || details["cached_tokens"] != 100 {
		t.Fatalf("details = %v", details)
	}
	if _, has := details["cache_write_tokens"]; has {
		t.Fatalf("details = %v", details)
	}
}
