package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
)

// queuedStub scripts a parallel tool-call turn the way Quick runs it: the
// first response gets Quick's usage and then a tool call, and the next
// response (after the client returns that call's result) is the following
// call taken from Quick's queue, with no usage frame because no model ran.
func queuedStub(stub *gatewayStub) {
	call := func(ws *websocket.Conn, id string) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		gatewayFrame(ws, "tool_call", map[string]any{
			"tool_call_id": id,
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": id + ".go"}},
		})
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 100, "output_tokens": 40})
		call(ws, "tc1")
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		call(ws, "tc2")
	}
}

// usagePair is the prompt and completion tokens a client sees in a response.
type usagePair struct{ prompt, completion float64 }

type queuedRoute struct {
	name   string
	path   string
	first  string
	second string
	// usage reads the usage out of a response body, streamed or not.
	usage func(t *testing.T, body string, stream bool) (usagePair, bool)
}

func numberOf(v any) float64 {
	n, _ := v.(float64)
	return n
}

func queuedRoutes(stream bool) []queuedRoute {
	streamField := ""
	if stream {
		streamField = `"stream":true,`
	}
	return []queuedRoute{
		{
			name: "chat",
			path: "/v1/chat/completions",
			first: `{"model":"quick-opus-5.5",` + streamField + `"stream_options":{"include_usage":true},
				"messages":[{"role":"user","content":"read tc1 and tc2"}],
				"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`,
			second: `{"model":"quick-opus-5.5",` + streamField + `"stream_options":{"include_usage":true},
				"messages":[
					{"role":"user","content":"read tc1 and tc2"},
					{"role":"assistant","content":null,"tool_calls":[{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"tc1.go\"}"}}]},
					{"role":"tool","tool_call_id":"tc1","content":"one"}
				],
				"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`,
			usage: func(t *testing.T, body string, stream bool) (usagePair, bool) {
				var found map[string]any
				if stream {
					for _, frame := range namedFrames(body) {
						if u, ok := frame.data["usage"].(map[string]any); ok {
							found = u
						}
					}
				} else {
					var parsed struct {
						Usage map[string]any `json:"usage"`
					}
					if err := json.Unmarshal([]byte(body), &parsed); err != nil {
						t.Fatalf("invalid chat body: %v\n%s", err, body)
					}
					found = parsed.Usage
				}
				if found == nil {
					return usagePair{}, false
				}
				return usagePair{numberOf(found["prompt_tokens"]), numberOf(found["completion_tokens"])}, true
			},
		},
		{
			name: "messages",
			path: "/v1/messages",
			first: `{"model":"quick-opus-5.5","max_tokens":1024,` + streamField + `
				"messages":[{"role":"user","content":"read tc1 and tc2"}],"tools":` + thinkingTools + `}`,
			second: `{"model":"quick-opus-5.5","max_tokens":1024,` + streamField + `
				"messages":[
					{"role":"user","content":"read tc1 and tc2"},
					{"role":"assistant","content":[{"type":"tool_use","id":"tc1","name":"read_file","input":{"path":"tc1.go"}}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"one"}]}
				],"tools":` + thinkingTools + `}`,
			usage: func(t *testing.T, body string, stream bool) (usagePair, bool) {
				var found map[string]any
				if stream {
					for _, frame := range namedFrames(body) {
						if frame.data["type"] == "message_delta" {
							found, _ = frame.data["usage"].(map[string]any)
						}
					}
				} else {
					var parsed struct {
						Usage map[string]any `json:"usage"`
					}
					if err := json.Unmarshal([]byte(body), &parsed); err != nil {
						t.Fatalf("invalid messages body: %v\n%s", err, body)
					}
					found = parsed.Usage
				}
				if found == nil {
					return usagePair{}, false
				}
				return usagePair{numberOf(found["input_tokens"]), numberOf(found["output_tokens"])}, true
			},
		},
		{
			name:  "responses",
			path:  "/v1/responses",
			first: `{"model":"quick-opus-5.5",` + streamField + `"input":"read tc1 and tc2","tools":` + responsesThinkingTools + `}`,
			second: `{"model":"quick-opus-5.5",` + streamField + `"input":[
					{"type":"message","role":"user","content":[{"type":"input_text","text":"read tc1 and tc2"}]},
					{"type":"function_call","call_id":"tc1","name":"read_file","arguments":"{\"path\":\"tc1.go\"}"},
					{"type":"function_call_output","call_id":"tc1","output":"one"}
				],"tools":` + responsesThinkingTools + `}`,
			usage: func(t *testing.T, body string, stream bool) (usagePair, bool) {
				var found map[string]any
				if stream {
					for _, frame := range namedFrames(body) {
						if response, ok := frame.data["response"].(map[string]any); ok {
							if u, ok := response["usage"].(map[string]any); ok {
								found = u
							}
						}
					}
				} else {
					var parsed struct {
						Usage map[string]any `json:"usage"`
					}
					if err := json.Unmarshal([]byte(body), &parsed); err != nil {
						t.Fatalf("invalid responses body: %v\n%s", err, body)
					}
					found = parsed.Usage
				}
				if found == nil {
					return usagePair{}, false
				}
				return usagePair{numberOf(found["input_tokens"]), numberOf(found["output_tokens"])}, true
			},
		},
	}
}

// A tool call Quick takes from its queue reports an explicit small usage on
// every protocol, streamed and not: a gateway in front of this one counts a
// response with no usage with its own tokenizer, over the whole history. The
// response that delivered the first call keeps Quick's real usage.
func TestQueuedToolCallReportsSmallUsage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, route := range queuedRoutes(stream) {
			name := route.name + "/json"
			if stream {
				name = route.name + "/stream"
			}
			t.Run(name, func(t *testing.T) {
				stub := newGatewayStub(t)
				srv := newGatewayServer(t, stub.srv.URL)
				queuedStub(stub)

				first := postJSONTo(t, srv, route.path, route.first)
				if first.Code != http.StatusOK {
					t.Fatalf("first response failed: %d %s", first.Code, first.Body.String())
				}
				head, ok := route.usage(t, first.Body.String(), stream)
				if !ok || head.prompt != 100 || head.completion != 40 {
					t.Fatalf("the response with the first call must carry Quick's usage 100/40, got %+v (reported %v)\n%s", head, ok, first.Body.String())
				}

				second := postJSONTo(t, srv, route.path, route.second)
				if second.Code != http.StatusOK {
					t.Fatalf("queued response failed: %d %s", second.Code, second.Body.String())
				}
				queued, ok := route.usage(t, second.Body.String(), stream)
				if !ok || queued.prompt != 1 || queued.completion != 1 {
					t.Fatalf("a queued tool call must report usage 1/1, got %+v (reported %v)\n%s", queued, ok, second.Body.String())
				}
			})
		}
	}
}

// The small usage is for the client only: the request log keeps Quick's
// "no usage" and names the cause, so a request with no usage can be told from
// a lost one, and the key is not charged for tokens nobody spent.
func TestQueuedToolCallKeepsNoUsageInLog(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)
	queuedStub(stub)

	route := queuedRoutes(false)[0]
	for _, body := range []string{route.first, route.second} {
		response := postJSONTo(t, srv, route.path, body)
		if response.Code != http.StatusOK {
			t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
		}
	}
	requestLog.Flush()

	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	if len(sessions) != 1 {
		t.Fatalf("both requests must land in one session file, got %v", sessions)
	}
	lines := readLogLines(t, sessions[0])
	var marked []map[string]any
	for _, line := range linesOfType(lines, "diag") {
		if line["event"] == "queued_tool_call" {
			marked = append(marked, line)
		}
	}
	if len(marked) != 1 || marked[0]["n"] != float64(1) {
		t.Fatalf("only the queued response is marked, got %v", marked)
	}
	ends := linesOfType(lines, "turn_end")
	if len(ends) != 2 {
		t.Fatalf("expected two turn_end lines, got %v", ends)
	}
	if ends[0]["usage"] == nil {
		t.Fatalf("the first response must log Quick's usage: %v", ends[0])
	}
	if ends[1]["usage"] != nil {
		t.Fatalf("a queued tool call logs no usage, got %v", ends[1]["usage"])
	}
}

// A reply with text, or one a stop sequence ended, is not a queued tool call:
// it keeps whatever usage it has instead of the placeholder.
func TestToolCallWithTextKeepsNoPlaceholderUsage(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Reading."})
		gatewayFrame(ws, "tool_call", map[string]any{
			"tool_call_id": "tc1",
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
		})
	}
	route := queuedRoutes(false)[0]
	response := postJSONTo(t, srv, route.path, route.first)
	if response.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
	}
	if usage, ok := route.usage(t, response.Body.String(), false); ok {
		t.Fatalf("a reply with text and no usage frame must report none, got %+v\n%s", usage, response.Body.String())
	}
}
