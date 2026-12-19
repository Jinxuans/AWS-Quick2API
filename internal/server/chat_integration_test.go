package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// gatewayStub speaks Quick's AIDP framing and records what the API produced.
type gatewayStub struct {
	srv *httptest.Server

	mu    sync.Mutex
	dials int
	// tokens is the access token of every dial, naming its account; stops
	// counts stop_generation frames.
	tokens      []string
	stops       int
	toolAlias   string
	onUser      func(ws *websocket.Conn, payload map[string]any)
	onToolReply func(ws *websocket.Conn, payload map[string]any)
	// noPreloadConfirm stops the stub from confirming skill preloads.
	noPreloadConfirm bool
	// userInfoFailures makes that many upcoming user-info calls fail with
	// userInfoStatus.
	userInfoFailures int
	userInfoStatus   int
	// userInfoCalls counts user-info requests that reached the stub;
	// userInfoDelay holds each one open unless its client leaves first.
	// onUserInfo, when set, runs with the call number after the stub has
	// recorded the call and outside its lock.
	userInfoCalls int
	userInfoDelay time.Duration
	onUserInfo    func(call int)
	// refusePuts answers that many upcoming putOutpost calls with a 400;
	// putTokens is the access token, naming the account, of every call.
	refusePuts int
	putTokens  []string
	// rejectDials answers that many upcoming dials with Quick's connection
	// limit, as when other clients of the account use its connections.
	rejectDials int
	// connectErrorCode makes new sessions fail setup with this upstream error
	// code (for example usage_limit), as a Quick error before any reply.
	connectErrorCode string
}

func newGatewayStub(t *testing.T) *gatewayStub {
	t.Helper()
	stub := &gatewayStub{}
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/streaming/quickwork-chat-bidirectional-stream", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		stub.mu.Lock()
		stub.dials++
		stub.tokens = append(stub.tokens, r.URL.Query().Get("token"))
		stub.mu.Unlock()
		for {
			frame, err := readGatewayFrame(ws)
			if err != nil {
				return
			}
			kind, _ := frame["type"].(string)
			payload, _ := frame["payload"].(map[string]any)
			switch kind {
			case "session_connect":
				if payload["session_id"] == nil {
					stub.mu.Lock()
					reject := stub.rejectDials > 0
					if reject {
						stub.rejectDials--
					}
					connectErr := stub.connectErrorCode
					stub.mu.Unlock()
					if connectErr != "" {
						_ = emitGatewayFrame(ws, map[string]any{"type": "error", "payload": map[string]any{
							"code": connectErr, "message": "usage limit",
						}})
						continue
					}
					if reject {
						_ = emitGatewayFrame(ws, map[string]any{"type": "error", "payload": map[string]any{
							"code": "LimitExceededException", "message": "Too many active connections. Maximum allowed: 5",
						}})
						continue
					}
					_ = emitGatewayFrame(ws, map[string]any{"type": "connected", "payload": map[string]any{}})
				}
			case "user_message":
				stub.mu.Lock()
				hook := stub.onUser
				confirm := payload["preload_skills"] != nil && !stub.noPreloadConfirm
				stub.mu.Unlock()
				if confirm {
					// Quick confirms a requested skill preload before the model starts.
					_ = emitGatewayFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "client_tools", "success": true}})
				}
				if hook != nil {
					hook(ws, payload)
				}
			case "tool_result":
				stub.mu.Lock()
				hook := stub.onToolReply
				stub.mu.Unlock()
				if hook != nil {
					hook(ws, payload)
				}
			case "stop_generation":
				stub.mu.Lock()
				stub.stops++
				stub.mu.Unlock()
			}
		}
	})
	mux.HandleFunc("/integration/quick-work/user-info", func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		stub.userInfoCalls++
		calls := stub.userInfoCalls
		delay := stub.userInfoDelay
		stub.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		stub.mu.Lock()
		hook := stub.onUserInfo
		stub.mu.Unlock()
		if hook != nil {
			hook(calls)
		}
		stub.mu.Lock()
		failing := stub.userInfoFailures > 0
		if failing {
			stub.userInfoFailures--
		}
		status := stub.userInfoStatus
		stub.mu.Unlock()
		if failing {
			http.Error(w, "unavailable", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"userArn": "arn:aws:sso:::instance/test"})
	})
	mux.HandleFunc("/integration/quick-work/qbs-event", func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			EventType string         `json:"eventType"`
			EventBody map[string]any `json:"eventBody"`
		}
		_ = json.NewDecoder(r.Body).Decode(&envelope)
		if envelope.EventType == "putOutpost" {
			stub.mu.Lock()
			stub.putTokens = append(stub.putTokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			refuse := stub.refusePuts > 0
			if refuse {
				stub.refusePuts--
			}
			stub.mu.Unlock()
			if refuse {
				http.Error(w, `{"message":"Tool input schema is invalid"}`, http.StatusBadRequest)
				return
			}
			outpost, _ := envelope.EventBody["putOutpost"].(map[string]any)
			capabilities, _ := outpost["capabilities"].([]any)
			if len(capabilities) > 0 {
				capability, _ := capabilities[0].(map[string]any)
				tools, _ := capability["tools"].([]any)
				if len(tools) > 0 {
					tool, _ := tools[0].(map[string]any)
					stub.mu.Lock()
					stub.toolAlias, _ = tool["name"].(string)
					stub.mu.Unlock()
				}
			}
		}
		if envelope.EventType == "invokeAgent" {
			invoke, _ := envelope.EventBody["invokeAgent"].(map[string]any)
			if path, _ := invoke["path"].(string); strings.HasPrefix(path, "files/upload/") {
				// An attachment delivered into the session's workspace.
				body, _ := json.Marshal(map[string]any{"path": "/data/s3files/" + path + "/attached.bin"})
				inner, _ := json.Marshal(map[string]any{"type": "api_response", "status": 200, "body": string(body)})
				_ = json.NewEncoder(w).Encode(map[string]any{"eventResponse": map[string]any{"invokeAgentResponse": string(inner)}})
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"eventResponse": map[string]any{
				envelope.EventType + "Response": map[string]any{"status": 200, "body": "{}"},
			},
		})
	})
	mux.HandleFunc("/integration/quick-work/upload-attachment", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"attachmentId": "att-1"})
	})
	mux.HandleFunc("/integration/quick-work/attachment-dlp-status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"dlpJobStatus": "COMPLETED", "policyAction": "ALLOW"})
	})
	stub.srv = httptest.NewServer(mux)
	t.Cleanup(stub.srv.Close)
	return stub
}

func readGatewayFrame(ws *websocket.Conn) (map[string]any, error) {
	_, data, err := ws.ReadMessage()
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Payload struct {
			Payload string `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(envelope.Payload.Payload)
	if err != nil {
		return nil, err
	}
	var frame map[string]any
	if err := json.Unmarshal(decoded, &frame); err != nil {
		return nil, err
	}
	return frame, nil
}

func emitGatewayFrame(ws *websocket.Conn, event map[string]any) error {
	inner, err := json.Marshal(event)
	if err != nil {
		return err
	}
	outer, _ := json.Marshal(map[string]string{"payload": base64.StdEncoding.EncodeToString(inner)})
	frame := quick.EncodeEventStreamMessage(map[string]string{
		":message-type": "event",
		":event-type":   "rawOutputEvent",
	}, outer)
	return ws.WriteMessage(websocket.BinaryMessage, frame)
}

func newGatewayServer(t *testing.T, tenantURL string) *Server {
	t.Helper()
	dir := newAccountsDir(t, `{"accounts":[{"id":"a1","tenant_url":"`+tenantURL+`","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	srv := New(cfg, store, manager)
	srv.keepAlive = 0
	return srv
}

func sseFrames(body string) []string {
	lines := strings.Split(strings.TrimSpace(body), "\n\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimPrefix(line, "data: ")
		if line == "" || line == "[DONE]" {
			continue
		}
		out = append(out, line)
	}
	return out
}

func TestChatCompletionsUsesNativeToolCallsAndReuse(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "read a.go" {
			t.Errorf("unexpected turn text: %v", payload["text"])
		}
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "text_delta",
			"payload": map[string]any{"delta": "Reading."},
		})
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
			},
		})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		if payload["tool_call_id"] != "tc1" {
			t.Errorf("unexpected tool result: %v", payload)
		}
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Done."},
		})
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-test")
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		srv.ServeHTTP(recorder, req)
		return recorder
	}

	// Sampling options Quick cannot honour stay accepted.
	first := post(`{
		"model":"quick-opus-5.5","stream":true,"temperature":0.4,"top_p":0.8,
		"messages":[{"role":"user","content":"read a.go"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first request failed: %d %s", first.Code, first.Body.String())
	}
	frames := sseFrames(first.Body.String())
	var content, toolName, args, finish string
	for _, frame := range frames {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Error any `json:"error"`
		}
		if err := json.Unmarshal([]byte(frame), &chunk); err != nil {
			t.Fatalf("invalid chunk %q: %v", frame, err)
		}
		if chunk.Error != nil {
			t.Fatalf("unexpected error chunk: %s", frame)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		choice := chunk.Choices[0]
		content += choice.Delta.Content
		for _, call := range choice.Delta.ToolCalls {
			if call.ID != "tc1" || call.Type != "function" {
				t.Fatalf("unexpected tool call: %s", frame)
			}
			toolName = call.Function.Name
			args = call.Function.Arguments
		}
		if choice.FinishReason != nil {
			finish = *choice.FinishReason
		}
	}
	if content != "Reading." || toolName != "read_file" || args != `{"path":"a.go"}` {
		t.Fatalf("unexpected first reply: content=%q tool=%q args=%q", content, toolName, args)
	}
	if finish != "tool_calls" {
		t.Fatalf("expected finish_reason tool_calls, got %q", finish)
	}

	// The client returns the tool result; the same cloud session must serve it.
	second := post(`{
		"model":"quick-opus-5.5","stream":true,
		"messages":[
			{"role":"user","content":"read a.go"},
			{"role":"assistant","content":"Reading.","tool_calls":[{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},
			{"role":"tool","tool_call_id":"tc1","content":"package main"}
		],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second request failed: %d %s", second.Code, second.Body.String())
	}
	content = ""
	for _, frame := range sseFrames(second.Body.String()) {
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		_ = json.Unmarshal([]byte(frame), &chunk)
		if len(chunk.Choices) > 0 {
			content += chunk.Choices[0].Delta.Content
		}
	}
	if content != "Done." {
		t.Fatalf("unexpected second reply: %q", content)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 1 {
		t.Fatalf("expected one cloud conversation across both calls, dials=%d", stub.dials)
	}
}
