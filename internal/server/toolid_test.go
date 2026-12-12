package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// Quick's ids for the two calls toolIDStub makes, and one it never made.
const (
	quickCallA    = "0ef1b55e-4fa3-43d1-8659-4efcd42f5bb6"
	quickCallB    = "65cf2aaf-ffc6-4147-8b0b-76d21d53ee8f"
	foreignCallID = "f137eec4-bacc-4b7f-8187-390a93f13929"
)

// toolIDFiles are the paths toolIDStub's calls read, in order.
var toolIDFiles = []string{"a.go", "b.go"}

// toolIDStub scripts a turn that reads a.go and then b.go: the user message
// gets text and the first call, its result the second call, and that result
// the final text. A continuation after an imported history gets "Imported.".
// It returns the tool_call_id of every result Quick received, guarded by
// stub.mu.
func toolIDStub(stub *gatewayStub) *[]string {
	var results []string
	call := func(ws *websocket.Conn, id, path string) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		gatewayFrame(ws, "tool_call", map[string]any{
			"tool_call_id": id,
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": path}},
		})
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "read both" {
			gatewayFrame(ws, "message_complete", map[string]any{"text": "Imported."})
			return
		}
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Reading."})
		call(ws, quickCallA, toolIDFiles[0])
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		id, _ := payload["tool_call_id"].(string)
		stub.mu.Lock()
		results = append(results, id)
		stub.mu.Unlock()
		if id == quickCallA {
			call(ws, quickCallB, toolIDFiles[1])
			return
		}
		gatewayFrame(ws, "message_complete", map[string]any{"text": "Done."})
	}
	return &results
}

// toolIDRoute is one API's requests for toolIDStub's conversation and how to
// read its replies.
type toolIDRoute struct {
	name, path string
	// request is the conversation after the client got and answered the
	// calls named ids, with the ids as it sends them back.
	request func(ids []string) string
	// reply is a response's text and tool call ids.
	reply func(t *testing.T, body []byte) (string, []string)
}

func toolIDRoutes() []toolIDRoute {
	return []toolIDRoute{
		{
			name: "chat", path: "/v1/chat/completions",
			request: func(ids []string) string {
				messages := []string{`{"role":"user","content":"read both"}`}
				for i, id := range ids {
					content := `null`
					if i == 0 {
						content = `"Reading."`
					}
					messages = append(messages,
						fmt.Sprintf(`{"role":"assistant","content":%s,"tool_calls":[{"id":%q,"type":"function","function":{"name":"read_file","arguments":%q}}]}`,
							content, id, `{"path":"`+toolIDFiles[i]+`"}`),
						fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":"package %d"}`, id, i))
				}
				return `{"model":"quick-opus-5.5","messages":[` + strings.Join(messages, ",") + `],
					"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`
			},
			reply: func(t *testing.T, body []byte) (string, []string) {
				var parsed struct {
					Choices []struct {
						Message struct {
							Content   string `json:"content"`
							ToolCalls []struct {
								ID string `json:"id"`
							} `json:"tool_calls"`
						} `json:"message"`
					} `json:"choices"`
				}
				if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Choices) != 1 {
					t.Fatalf("invalid chat body: %v\n%s", err, body)
				}
				var ids []string
				for _, call := range parsed.Choices[0].Message.ToolCalls {
					ids = append(ids, call.ID)
				}
				return parsed.Choices[0].Message.Content, ids
			},
		},
		{
			name: "messages", path: "/v1/messages",
			request: func(ids []string) string {
				messages := []string{`{"role":"user","content":"read both"}`}
				for i, id := range ids {
					text := ``
					if i == 0 {
						text = `{"type":"text","text":"Reading."},`
					}
					messages = append(messages,
						fmt.Sprintf(`{"role":"assistant","content":[%s{"type":"tool_use","id":%q,"name":"read_file","input":{"path":%q}}]}`, text, id, toolIDFiles[i]),
						fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"package %d"}]}`, id, i))
				}
				return `{"model":"quick-opus-5.5","max_tokens":1024,"messages":[` + strings.Join(messages, ",") + `],
					"tools":[{"name":"read_file","description":"Read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`
			},
			reply: func(t *testing.T, body []byte) (string, []string) {
				var parsed struct {
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
						ID   string `json:"id"`
					} `json:"content"`
				}
				if err := json.Unmarshal(body, &parsed); err != nil {
					t.Fatalf("invalid messages body: %v\n%s", err, body)
				}
				text, ids := "", []string(nil)
				for _, block := range parsed.Content {
					switch block.Type {
					case "text":
						text += block.Text
					case "tool_use":
						ids = append(ids, block.ID)
					}
				}
				return text, ids
			},
		},
	}
}

// Something in front of the gateway sends every tool call id back as
// "toolu_" and Quick's id (2,468 such ids in production on 2026-12-10..12).
// The conversation stays on its cloud session through every turn, with no
// import, and Quick gets each result under its own id.
func TestPrefixedToolIDsKeepTheSession(t *testing.T) {
	for _, route := range toolIDRoutes() {
		t.Run(route.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			results := toolIDStub(stub)
			srv := newGatewayServer(t, stub.srv.URL)
			var sent []string
			for turn, want := range [][]string{{quickCallA}, {quickCallB}, nil} {
				response := postJSONTo(t, srv, route.path, route.request(sent))
				if response.Code != http.StatusOK {
					t.Fatalf("turn %d: %d %s", turn+1, response.Code, response.Body.String())
				}
				text, calls := route.reply(t, response.Body.Bytes())
				if !slices.Equal(calls, want) || (want == nil && text != "Done.") {
					t.Fatalf("turn %d: text %q, calls %v, want calls %v", turn+1, text, calls, want)
				}
				for _, id := range calls {
					sent = append(sent, "toolu_"+id)
				}
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if stub.dials != 1 || !slices.Equal(*results, []string{quickCallA, quickCallB}) {
				t.Fatalf("dials = %d, results Quick got = %v; want one session and Quick's own ids", stub.dials, *results)
			}
		})
	}
}

// A history whose tool calls only look like Quick's has no session to go on,
// with the prefix or without: it is imported into a new one.
func TestForeignToolIDsStillImport(t *testing.T) {
	for _, route := range toolIDRoutes() {
		t.Run(route.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			toolIDStub(stub)
			srv := newGatewayServer(t, stub.srv.URL)
			if response := postJSONTo(t, srv, route.path, route.request(nil)); response.Code != http.StatusOK {
				t.Fatalf("first turn: %d %s", response.Code, response.Body.String())
			}
			response := postJSONTo(t, srv, route.path, route.request([]string{"toolu_" + foreignCallID}))
			if response.Code != http.StatusOK {
				t.Fatalf("foreign turn: %d %s", response.Code, response.Body.String())
			}
			if text, _ := route.reply(t, response.Body.Bytes()); text != "Imported." {
				t.Fatalf("a foreign history must be imported, got %q", text)
			}
			stub.mu.Lock()
			defer stub.mu.Unlock()
			if stub.dials != 2 {
				t.Fatalf("dials = %d, want a second session for the imported history", stub.dials)
			}
		})
	}
}
