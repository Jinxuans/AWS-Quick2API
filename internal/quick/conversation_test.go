package quick

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// mockGateway speaks the same AIDP framing as Quick's cloud gateway and
// records what the conversation transport sent.
type mockGateway struct {
	t   *testing.T
	srv *httptest.Server

	mu           sync.Mutex
	dials        int
	puts         []map[string]any
	unregisters  int
	imports      []map[string]any
	userMessages []map[string]any
	toolResults  []map[string]any
	permissions  []map[string]any // every tool_approval / permission_denied frame
	approvals    []map[string]any // payload of every approval_decision
	stops        []map[string]any
	pings        int
	uploads      []string // name of every upload-attachment
	userInfos    int      // user-info requests

	// Session store: user messages per cloud session, like Quick's
	// message_count. A session exists once created, attached or written to.
	sessions    map[string]int
	outposts    []string // outpostId of every dial
	attached    []string // session_id of every session_connect that named one
	deletes     []string // session_id of every session_delete
	lookups     []string // session ids looked up over REST
	closeFrames int      // normal-closure frames received
	rejectDials int      // next dials answered with LimitExceededException
	sockets     map[string]*websocket.Conn

	// Next putOutpost / unregisterOutpost calls that take effect but whose
	// response fails with HTTP 500, as when the response is lost.
	failPuts        int
	failUnregisters int
	// cutPuts: next putOutpost responses whose body stops partway.
	cutPuts int
	// putStatus answers the next putOutpost with that HTTP status and an
	// error body; refuseInnerPuts answers the next ones 200 with a 400
	// operation status inside.
	putStatus       int
	refuseInnerPuts int

	// devices are the account's device records as listOutposts answers
	// them; unregisterOutpost removes one and notes its id in
	// removedDevices. throttleRemovals: next removals answered HTTP 429.
	devices          []map[string]any
	removedDevices   []string
	throttleRemovals int
	// onUnregister runs at the start of every unregisterOutpost call, with
	// the gateway locked, so it may sleep to make a removal take time.
	onUnregister func()

	// usage answers profile/usage; usageFetches counts the requests.
	usage        map[string]any
	usageFetches int
	// agentFiles are the account's agent files ("dir/" names a folder),
	// which DELETE removes and notes in deletedFiles; agentFileLists counts
	// listings. memories answer api/memory; memoryResets counts resets.
	agentFiles     []string
	deletedFiles   []string
	agentFileLists int
	memories       []map[string]any
	memoryResets   int

	onUserMessage func(ws *websocket.Conn, payload map[string]any)
	// noPreloadConfirm stops the gateway from confirming skill preloads, as
	// when Quick starts a session without the client tools.
	noPreloadConfirm bool
	onToolResult     func(ws *websocket.Conn, payload map[string]any)
	// edits are the edit_message payloads; onEditMessage answers them, and
	// without it the gateway names a new branch and replies as
	// onUserMessage. onStop answers stop_generation.
	edits         []map[string]any
	onEditMessage func(ws *websocket.Conn, payload map[string]any)
	onStop        func(ws *websocket.Conn, payload map[string]any)
	// recaps are the recap_session payloads; onRecap answers them, and
	// without it the gateway replies with the recap "recap text".
	recaps  []map[string]any
	onRecap func(ws *websocket.Conn, payload map[string]any)
}

func newMockGateway(t *testing.T) *mockGateway {
	t.Helper()
	g := &mockGateway{t: t, sessions: make(map[string]int), sockets: make(map[string]*websocket.Conn)}
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/streaming/quickwork-chat-bidirectional-stream", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		outpost := r.URL.Query().Get("outpostId")
		g.mu.Lock()
		g.dials++
		g.outposts = append(g.outposts, outpost)
		g.sockets[outpost] = ws
		reject := g.rejectDials > 0
		if reject {
			g.rejectDials--
		}
		g.mu.Unlock()
		for {
			frame, err := readInnerFrame(ws)
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					g.mu.Lock()
					g.closeFrames++
					g.mu.Unlock()
				}
				return
			}
			kind, _ := frame["type"].(string)
			payload, _ := frame["payload"].(map[string]any)
			switch kind {
			case "session_connect":
				if sessionID, _ := payload["session_id"].(string); sessionID != "" {
					g.mu.Lock()
					g.attached = append(g.attached, sessionID)
					if _, ok := g.sessions[sessionID]; !ok {
						// Quick creates an unknown session silently.
						g.sessions[sessionID] = 0
					}
					g.mu.Unlock()
				} else if reject {
					_ = emitInnerFrame(ws, map[string]any{
						"type":    "error",
						"payload": map[string]any{"code": "LimitExceededException", "message": "Too many active connections. Maximum allowed: 5"},
					})
				} else {
					_ = emitInnerFrame(ws, map[string]any{
						"type": "connected",
						"payload": map[string]any{"user": map[string]any{
							"email": "tester@example.com", "name": "Tester",
						}},
					})
				}
			case "session_delete":
				g.mu.Lock()
				sessionID, _ := payload["session_id"].(string)
				g.deletes = append(g.deletes, sessionID)
				delete(g.sessions, sessionID)
				g.mu.Unlock()
			case "user_message":
				g.mu.Lock()
				g.userMessages = append(g.userMessages, payload)
				if thread, _ := payload["thread_id"].(string); thread != "" {
					g.sessions[thread]++
				}
				hook := g.onUserMessage
				confirm := payload["preload_skills"] != nil && !g.noPreloadConfirm
				g.mu.Unlock()
				if confirm {
					// Quick confirms a requested skill preload before the model starts.
					_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "quick2api", "success": true}})
				}
				if hook != nil {
					hook(ws, payload)
				}
			case "edit_message":
				g.mu.Lock()
				g.edits = append(g.edits, payload)
				branch := fmt.Sprintf("branch-%d", len(g.edits))
				g.sessions[branch] = 1
				hook, reply := g.onEditMessage, g.onUserMessage
				g.mu.Unlock()
				if hook != nil {
					hook(ws, payload)
					break
				}
				_ = emitInnerFrame(ws, map[string]any{"type": "tree_delta", "payload": map[string]any{
					"active_branch_id": branch,
					"forked_from":      payload["thread_id"],
					"new_branch":       map[string]any{"sessionId": branch, "forkSourceSessionId": payload["thread_id"]},
				}})
				if reply != nil {
					reply(ws, payload)
				}
			case "tool_result":
				g.mu.Lock()
				g.toolResults = append(g.toolResults, payload)
				hook := g.onToolResult
				g.mu.Unlock()
				if hook != nil {
					hook(ws, payload)
				}
			case "tool_approval", "permission_denied":
				g.mu.Lock()
				g.permissions = append(g.permissions, frame)
				g.mu.Unlock()
			case "approval_decision":
				g.mu.Lock()
				g.approvals = append(g.approvals, payload)
				g.mu.Unlock()
			case "stop_generation":
				g.mu.Lock()
				g.stops = append(g.stops, payload)
				hook := g.onStop
				g.mu.Unlock()
				if hook != nil {
					hook(ws, payload)
				}
			case "recap_session":
				g.mu.Lock()
				g.recaps = append(g.recaps, payload)
				hook := g.onRecap
				g.mu.Unlock()
				if hook != nil {
					hook(ws, payload)
					break
				}
				_ = emitInnerFrame(ws, map[string]any{"type": "recap_result", "payload": map[string]any{
					"recap": "recap text", "request_id": payload["request_id"], "session_id": payload["session_id"],
				}})
			case "ping":
				g.mu.Lock()
				g.pings++
				g.mu.Unlock()
			}
		}
	})
	mux.HandleFunc("/integration/quick-work/upload-attachment", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.uploads = append(g.uploads, r.URL.Query().Get("name"))
		id := fmt.Sprintf("att-%d", len(g.uploads))
		g.mu.Unlock()
		writeTestJSON(w, map[string]any{"attachmentId": id})
	})
	mux.HandleFunc("/integration/quick-work/attachment-dlp-status", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, map[string]any{"dlpJobStatus": "COMPLETED", "policyAction": "ALLOW"})
	})
	mux.HandleFunc("/integration/quick-work/user-info", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.userInfos++
		g.mu.Unlock()
		writeTestJSON(w, map[string]any{"userArn": "arn:aws:sso:::instance/test", "email": "tester@example.com"})
	})
	mux.HandleFunc("/integration/quick-work/qbs-event", func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			EventType string         `json:"eventType"`
			EventBody map[string]any `json:"eventBody"`
		}
		if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		g.mu.Lock()
		response := map[string]any{"status": 200, "body": "{}"}
		lost := false
		throttled := false
		refused := 0
		switch envelope.EventType {
		case "putOutpost":
			g.puts = append(g.puts, envelope.EventBody["putOutpost"].(map[string]any))
			if g.failPuts > 0 {
				g.failPuts--
				lost = true
			} else if g.cutPuts > 0 {
				g.cutPuts--
				g.mu.Unlock()
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"eventResponse":`))
				return
			} else if g.putStatus != 0 {
				refused, g.putStatus = g.putStatus, 0
			} else if g.refuseInnerPuts > 0 {
				g.refuseInnerPuts--
				response = map[string]any{"status": 400, "body": `{"message":"Tool input schema is invalid"}`}
			}
		case "unregisterOutpost":
			g.unregisters++
			if g.onUnregister != nil {
				g.onUnregister()
			}
			removal, _ := envelope.EventBody["unregisterOutpost"].(map[string]any)
			id, _ := removal["outpostId"].(string)
			switch {
			case g.failUnregisters > 0:
				g.failUnregisters--
				lost = true
			case g.throttleRemovals > 0:
				g.throttleRemovals--
				throttled = true
			default:
				for i, device := range g.devices {
					if device["id"] == id {
						g.devices = append(g.devices[:i:i], g.devices[i+1:]...)
						g.removedDevices = append(g.removedDevices, id)
						break
					}
				}
				response = map[string]any{"status": "ok"}
			}
		case "listOutposts":
			listing, _ := envelope.EventBody["listOutposts"].(map[string]any)
			size, _ := listing["maxResults"].(float64)
			if size <= 0 {
				size = 100
			}
			token, _ := listing["nextToken"].(string)
			start, _ := strconv.Atoi(token)
			end := min(start+int(size), len(g.devices))
			next := ""
			if end < len(g.devices) {
				next = strconv.Itoa(end)
			}
			response = map[string]any{"items": append([]map[string]any(nil), g.devices[start:end]...), "nextToken": next}
		case "invokeAgent":
			invoke := envelope.EventBody["invokeAgent"].(map[string]any)
			path, _ := invoke["path"].(string)
			method := ""
			if params, ok := invoke["queryParams"].(map[string]any); ok {
				method, _ = params["_method"].(string)
			}
			switch {
			case method == "GET" && path == "api/agent-files/SYSTEM/files":
				g.agentFileLists++
				body, _ := json.Marshal(map[string]any{"entries": agentFileEntries(g.agentFiles)})
				response = map[string]any{"type": "api_response", "status": 200, "body": string(body)}
			case method == "DELETE" && path == "api/agent-files/SYSTEM/file":
				name, _ := invoke["queryParams"].(map[string]any)["name"].(string)
				if i := slices.Index(g.agentFiles, name); i >= 0 && !strings.HasSuffix(name, "/") {
					g.agentFiles = slices.Delete(g.agentFiles, i, i+1)
					g.deletedFiles = append(g.deletedFiles, name)
					response = map[string]any{"type": "api_response", "status": 200, "body": `{"success":true}`}
				} else {
					response = map[string]any{"type": "api_response", "status": 404, "body": `{"error":"File not found"}`}
				}
			case method == "GET" && path == "api/memory":
				body, _ := json.Marshal(map[string]any{"total": len(g.memories), "memories": g.memories})
				response = map[string]any{"type": "api_response", "status": 200, "body": string(body)}
			case method == "POST" && path == "api/memory/reset":
				g.memoryResets++
				g.memories = nil
				response = map[string]any{"type": "api_response", "status": 200, "body": `{"success":true}`}
			case method == "GET" && path == "profile/usage":
				g.usageFetches++
				body, _ := json.Marshal(g.usage)
				response = map[string]any{"type": "api_response", "status": 200, "body": string(body)}
			case method == "GET" && strings.HasPrefix(path, "store/sessions/"):
				sessionID := strings.TrimPrefix(path, "store/sessions/")
				g.lookups = append(g.lookups, sessionID)
				if count, ok := g.sessions[sessionID]; ok {
					body, _ := json.Marshal(map[string]any{"id": sessionID, "message_count": count})
					response = map[string]any{"status": 200, "body": string(body)}
				} else {
					response = map[string]any{"status": 404, "body": `{"detail":"Session not found"}`}
				}
			case strings.HasPrefix(path, "files/upload/"):
				thread := strings.TrimPrefix(path, "files/upload/")
				body, _ := json.Marshal(map[string]any{"path": "/data/s3files/sessions/" + thread + "/workspace/attached_files/" + fmt.Sprint(len(g.uploads)) + ".png"})
				response = map[string]any{"type": "api_response", "status": 200, "body": string(body)}
			default:
				g.imports = append(g.imports, invoke)
				body, _ := invoke["body"].(map[string]any)
				if path == "store/sessions" {
					if sessionID, _ := body["session_id"].(string); sessionID != "" {
						g.sessions[sessionID] = 0
					}
				} else if strings.HasSuffix(path, "/events/batch") {
					sessionID := strings.TrimSuffix(strings.TrimPrefix(path, "store/sessions/"), "/events/batch")
					events, _ := body["events"].([]any)
					for _, raw := range events {
						if event, _ := raw.(map[string]any); event["type"] == "message_user" {
							g.sessions[sessionID]++
						}
					}
				}
			}
		}
		g.mu.Unlock()
		if refused != 0 {
			http.Error(w, `{"message":"Tool input schema is invalid"}`, refused)
			return
		}
		if throttled {
			http.Error(w, "throttled", http.StatusTooManyRequests)
			return
		}
		if lost {
			http.Error(w, "response lost", http.StatusInternalServerError)
			return
		}
		writeTestJSON(w, map[string]any{
			"eventResponse": map[string]any{
				envelope.EventType + "Response": response,
			},
		})
	})
	g.srv = httptest.NewServer(mux)
	// Registered before the test's manager, so it runs after Manager.Close and
	// device removal still reaches the gateway.
	t.Cleanup(g.srv.Close)
	return g
}

func writeTestJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func readInnerFrame(ws *websocket.Conn) (map[string]any, error) {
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

// frameWriteLocks holds one mutex per mock connection. A websocket allows one
// writer at a time and the mock gateway writes from several goroutines (a
// reply streaming, the answer to a stop, the reply to an edit), so every frame
// goes through writeFrame instead of each caller taking a lock of its own.
var frameWriteLocks sync.Map // *websocket.Conn -> *sync.Mutex

func writeFrame(ws *websocket.Conn, frame []byte) error {
	lock, _ := frameWriteLocks.LoadOrStore(ws, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return ws.WriteMessage(websocket.BinaryMessage, frame)
}

func emitInnerFrame(ws *websocket.Conn, event map[string]any) error {
	inner, err := json.Marshal(event)
	if err != nil {
		return err
	}
	outer, err := json.Marshal(map[string]string{"payload": base64.StdEncoding.EncodeToString(inner)})
	if err != nil {
		return err
	}
	frame := EncodeEventStreamMessage(map[string]string{
		":message-type": "event",
		":event-type":   "rawOutputEvent",
	}, outer)
	return writeFrame(ws, frame)
}

func newTestManager(t *testing.T, gatewayURL string) *Manager {
	t.Helper()
	dir := writeAccountFiles(t, `{"accounts":[{"id":"a1","tenant_url":"`+gatewayURL+`","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	return manager
}

// writeAccountFiles stores each account of an {"accounts":[...]} literal as
// its own file in a new accounts directory and returns the directory.
func writeAccountFiles(t *testing.T, envelope string) string {
	t.Helper()
	var doc struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(envelope), &doc); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for i, raw := range doc.Accounts {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i+1)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func collectEvents(t *testing.T, events <-chan StreamEvent) []StreamEvent {
	t.Helper()
	var collected []StreamEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return collected
			}
			collected = append(collected, event)
		case <-deadline:
			t.Fatalf("timed out waiting for events; got %+v", collected)
		}
	}
}

func testAccount(gatewayURL string) auth.Account {
	return auth.Account{ID: "a1", TenantURL: gatewayURL, AccessToken: "at", AccessTokenExpiry: 2000000000}
}

func toolTurn(messages []chat.Message, tools []chat.Tool) TurnRequest {
	return TurnRequest{
		AgentMode:      "balanced",
		ThinkingEffort: "high",
		SurfaceType:    "QUICK_WORK_DESKTOP_WINDOWS",
		System:         "You are a coding assistant.",
		Messages:       messages,
		Tools:          tools,
	}
}

func TestConversationNativeToolTurnAndSessionReuse(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	alias := toolAlias("read_file")

	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "please read a.go" {
			t.Errorf("unexpected turn text: %v", payload["text"])
		}
		if payload["agent_mode"] != "balanced" || payload["thinking_effort"] != "high" {
			t.Errorf("unexpected routing: %v/%v", payload["agent_mode"], payload["thinking_effort"])
		}
		if prompt, _ := payload["custom_prompt"].(string); !strings.Contains(prompt, "Quick2API tool routing") {
			t.Errorf("routing instructions missing from custom_prompt: %q", prompt)
		}
		if skills, _ := payload["preload_skills"].([]any); len(skills) != 1 || skills[0] != "quick2api" {
			t.Errorf("a tool turn must preload the device-tool skill, got preload_skills=%v", payload["preload_skills"])
		}
		_ = emitInnerFrame(ws, map[string]any{
			"type":    "text_delta",
			"payload": map[string]any{"delta": "Reading it."},
		})
		_ = emitInnerFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
			},
		})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		if payload["tool_call_id"] != "tc1" {
			t.Errorf("unexpected tool result id: %v", payload["tool_call_id"])
		}
		_ = emitInnerFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Done."},
		})
	}

	tools := []chat.Tool{{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	first := toolTurn([]chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "please read a.go"}}}}, tools)
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), first)
	if err != nil {
		t.Fatalf("first turn failed: %v", err)
	}
	collected := collectEvents(t, events)

	var text, toolName string
	var toolInput []byte
	for _, event := range collected {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "tool_use":
			toolName = event.Tool.Name
			toolInput = event.Tool.Input
		case "error":
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	if text != "Reading it." || toolName != "read_file" || string(toolInput) != `{"path":"a.go"}` {
		t.Fatalf("unexpected first turn: text=%q tool=%q input=%s", text, toolName, toolInput)
	}
	gateway.mu.Lock()
	if len(gateway.puts) != 1 {
		t.Fatalf("expected one putOutpost registration, got %d", len(gateway.puts))
	}
	capability := gateway.puts[0]["capabilities"].([]any)[0].(map[string]any)
	if capability["name"] != connectorName {
		t.Fatalf("unexpected capability: %+v", capability)
	}
	gateway.mu.Unlock()

	// Second turn supplies the tool result for the same conversation.
	history := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "please read a.go"}}},
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "text", Text: "Reading it."},
			{Type: "tool_use", ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
		}},
		{Role: "user", Blocks: []chat.Block{{
			Type: "tool_result", ToolUseID: "tc1",
			Content: []chat.Block{{Type: "text", Text: "package main"}},
		}}},
	}
	second := toolTurn(history, tools)
	if route.Path != "new" || route.Reason != "new" {
		t.Fatalf("first turn route = %+v, want a new session", route)
	}
	events, route, err = manager.Turn(context.Background(), testAccount(gateway.srv.URL), second)
	if route.Path != "reuse" || route.Reason != "hit" {
		t.Fatalf("second turn route = %+v, want reuse", route)
	}
	if err != nil {
		t.Fatalf("second turn failed: %v", err)
	}
	collected = collectEvents(t, events)
	text = ""
	for _, event := range collected {
		if event.Kind == "text_delta" {
			text += event.Text
		}
		if event.Kind == "error" {
			t.Fatalf("unexpected second turn error: %+v", event)
		}
	}
	if text != "Done." {
		t.Fatalf("expected only the new segment, got %q", text)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 1 {
		t.Fatalf("expected the conversation to be reused, dials=%d", gateway.dials)
	}
	if len(gateway.toolResults) != 1 {
		t.Fatalf("expected one tool_result frame, got %d", len(gateway.toolResults))
	}
	if len(gateway.userMessages) != 1 {
		t.Fatalf("expected no second user_message on a resumed conversation, got %d", len(gateway.userMessages))
	}
	if manager.Sessions() != 1 {
		t.Fatalf("expected one pooled conversation, got %d", manager.Sessions())
	}
}

// A multi-step turn sends one message per step; only the message_complete
// without continuation_expected ends it. Ending at the first would truncate
// the reply and leave the later steps on the pooled socket for the next turn.
func TestConversationMultiStepTurnEndsAtFinalMessage(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	turns := 0
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		turns++
		if turns == 1 {
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "message_id": "m1", "payload": map[string]any{"delta": "Looking it up."}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m1", "payload": map[string]any{"text": "Looking it up.", "continuation_expected": true}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m2", "payload": map[string]any{"role": "assistant"}})
			// The second message's snapshot covers that message only.
			_ = emitInnerFrame(ws, map[string]any{"type": "text_complete", "message_id": "m2", "payload": map[string]any{"text": "It is 42."}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m2", "payload": map[string]any{"text": "It is 42."}})
			return
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m3", "payload": map[string]any{"role": "assistant"}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m3", "payload": map[string]any{"text": "You're welcome."}})
	}
	replyText := func(events <-chan StreamEvent) string {
		var text string
		for _, event := range collectEvents(t, events) {
			switch event.Kind {
			case "text_delta":
				text += event.Text
			case "error":
				t.Fatalf("unexpected error event: %+v", event)
			}
		}
		return text
	}

	history := []chat.Message{userText("what is the answer?")}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if err != nil {
		t.Fatalf("first turn failed: %v", err)
	}
	first := replyText(events)
	if first != "Looking it up.\n\nIt is 42." {
		t.Fatalf("the reply must hold every step, got %q", first)
	}

	history = append(history,
		chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: first}}},
		userText("thanks"))
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if err != nil {
		t.Fatalf("second turn failed: %v", err)
	}
	if route.Path != "reuse" {
		t.Fatalf("second turn route = %+v, want reuse", route)
	}
	if second := replyText(events); second != "You're welcome." {
		t.Fatalf("the next turn must not inherit the previous turn's frames, got %q", second)
	}
}

// A reply that keeps streaming runs until the request's own deadline, not a
// fixed cap, and fails just before it so the client still hears why.
func TestConversationTurnRunsUntilRequestDeadline(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
		for range 30 {
			if emitInnerFrame(ws, map[string]any{"type": "text_delta", "message_id": "m1", "payload": map[string]any{"delta": "."}}) != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), turnDeadlineMargin+800*time.Millisecond)
	defer cancel()
	events, _, err := manager.Turn(ctx, testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("write a lot")}, nil))
	if err != nil {
		t.Fatalf("turn failed to start: %v", err)
	}
	var text string
	var failure *StreamEvent
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "error":
			failure = &event
		}
	}
	if text == "" {
		t.Fatal("the reply streamed before the deadline must reach the client")
	}
	if failure == nil || failure.ErrorCode != "request_timeout" || failure.Retryable {
		t.Fatalf("failure = %+v, want a non-retryable request_timeout delivered before the request ended", failure)
	}
	if ctx.Err() != nil {
		t.Fatal("the turn must end before the request's deadline, while the client still listens")
	}
}

func TestConversationImportsHistoryOnce(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)

	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "third" {
			t.Errorf("only the new turn should be sent, got %v", payload["text"])
		}
		_ = emitInnerFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "answer"},
		})
	}

	history := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "first"}}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "second"}}},
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "third"}}},
	}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if route.Path != "import" || route.Reason != "unknown_parent" || route.Imported != 2 {
		t.Fatalf("route = %+v, want an import of 2 messages for an unseen prefix", route)
	}
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error: %+v", event)
		}
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	imports := gateway.imports
	if len(imports) < 2 {
		t.Fatalf("expected session creation and one event batch, got %d imports", len(imports))
	}
	batch, ok := imports[len(imports)-1]["body"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected batch body: %+v", imports[len(imports)-1])
	}
	eventsList, _ := batch["events"].([]any)
	if len(eventsList) != 3 {
		t.Fatalf("expected 3 imported events (user, assistant start, assistant complete), got %d", len(eventsList))
	}
	kinds := make([]string, 0, len(eventsList))
	for _, raw := range eventsList {
		event := raw.(map[string]any)
		kinds = append(kinds, event["type"].(string))
	}
	if strings.Join(kinds, ",") != "message_user,message_assistant_start,message_assistant_complete" {
		t.Fatalf("unexpected imported event kinds: %v", kinds)
	}
}

// quickPermissionRequest is a permission_request as Quick sends it: snake_case
// fields, and a request body whose key order the reply must keep. thread and
// device name the session and device that asked; an empty one is left out.
func quickPermissionRequest(connector, action, thread, device string) string {
	origin := ""
	if thread != "" {
		origin += `"conversation_id": "` + thread + `", "kernel_thread_id": "` + thread + `", `
	}
	if device != "" {
		origin += `"outpost_id": "` + device + `", "invoking_outpost_id": "` + device + `", `
	}
	return `{"type": "permission_request", "payload": {` +
		`"type": "permission_request", "connector_id": "` + connector + `", "action_id": "` + action + `", ` +
		`"tool_name": "` + action + `", "ask_id": "ask-1", "approval_scope": "ALLOW_ONCE", ` +
		`"available_scopes": ["ALLOW_ONCE", "ALLOW_SESSION", "ALLOW_ALWAYS", "DENY"], ` +
		`"call_tool_use_id": "tooluse_1", ` + origin + `"params_hash": "a3ff9a9be3d9", ` +
		`"request_body": {"params": {"name": "` + action + `", "arguments": {"path": "a.go"}, "_quickwork": {"trace_id": "t1"}}}}}`
}

// ownPermissionRequest is a permission_request from the conversation whose
// user message is payload.
func ownPermissionRequest(connector, action string, payload map[string]any) string {
	thread, _ := payload["thread_id"].(string)
	device, _ := payload["outpostId"].(string)
	return quickPermissionRequest(connector, action, thread, device)
}

func emitRawInnerFrame(ws *websocket.Conn, inner string) error {
	outer, err := json.Marshal(map[string]string{"payload": base64.StdEncoding.EncodeToString([]byte(inner))})
	if err != nil {
		return err
	}
	frame := EncodeEventStreamMessage(map[string]string{":message-type": "event", ":event-type": "rawOutputEvent"}, outer)
	return writeFrame(ws, frame)
}

// The approval carries back what Quick needs to store the decision, in the
// desktop app's camelCase: the request body in Quick's key order, its hash,
// the conversation and the tool-use id.
func TestConversationApprovalEchoesPermissionRequest(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	alias := toolAlias("read_file")
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitRawInnerFrame(ws, ownPermissionRequest(connectorName, alias, payload))
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1", "tool_name": alias, "arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
		}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("read a.go")}, tools))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("an approved permission must not fail the turn: %+v", event)
		}
	}
	// The turn can finish before the gateway has read the reply off the socket.
	waitFor(t, "the approval to reach the gateway", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.permissions) > 0
	})
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.permissions) != 1 {
		t.Fatalf("expected one approval, got %v", gateway.permissions)
	}
	approval := gateway.permissions[0]
	want := map[string]any{
		"type":           "tool_approval",
		"connectorId":    connectorName,
		"actionId":       alias,
		"scope":          "ALLOW_ONCE",
		"sessionId":      gateway.userMessages[0]["thread_id"],
		"params":         `{"params":{"name":"` + alias + `","arguments":{"path":"a.go"},"_quickwork":{"trace_id":"t1"}}}`,
		"paramsHash":     "a3ff9a9be3d9",
		"conversationId": gateway.userMessages[0]["thread_id"],
		"toolUseId":      "tooluse_1",
	}
	for key, value := range want {
		if approval[key] != value {
			t.Errorf("approval %s = %#v, want %#v", key, approval[key], value)
		}
	}
	if len(approval) != len(want) {
		t.Errorf("approval carries unexpected fields: %v", approval)
	}
}

// permissionTurn runs one read_file turn whose user message the gateway
// answers with frames, then "done"; it returns the turn's events.
func permissionTurn(t *testing.T, frames func(payload map[string]any) []string) (*mockGateway, []StreamEvent) {
	t.Helper()
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		for _, frame := range frames(payload) {
			_ = emitRawInnerFrame(ws, frame)
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "done"}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("go")}, tools))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	return gateway, collectEvents(t, events)
}

// replyText is the text of a turn that must succeed.
func replyText(t *testing.T, events []StreamEvent) string {
	t.Helper()
	var text string
	for _, event := range events {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "error":
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	return text
}

// awaitPermissions waits for n permission replies and returns them.
func (g *mockGateway) awaitPermissions(t *testing.T, n int) []map[string]any {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d permission replies", n), func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.permissions) >= n
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]map[string]any(nil), g.permissions...)
}

// A permission this conversation asked for a tool it does not have, or one
// naming no conversation at all, is denied and the reply goes on.
func TestConversationDeniesUnregisteredPermissionAndContinues(t *testing.T) {
	gateway, events := permissionTurn(t, func(payload map[string]any) []string {
		return []string{
			ownPermissionRequest("mcp__someone_else", toolAlias("read_file"), payload),
			quickPermissionRequest(connectorName, toolAlias("write_file"), "", ""),
		}
	})
	if text := replyText(t, events); text != "done" {
		t.Fatalf("the reply must go on after a denial, got %q", text)
	}
	permissions := gateway.awaitPermissions(t, 2)
	if len(permissions) != 2 || permissions[0]["type"] != "permission_denied" || permissions[1]["type"] != "permission_denied" {
		t.Fatalf("expected two permission_denied frames, got %v", permissions)
	}
	// Like the desktop app, a denial names no scope but still identifies the call.
	denial := permissions[0]
	if _, ok := denial["scope"]; ok || denial["paramsHash"] != "a3ff9a9be3d9" || denial["toolUseId"] != "tooluse_1" {
		t.Fatalf("unexpected denial: %v", denial)
	}
}

// Quick sends a permission request to every socket of the account. One that
// names another conversation gets no reply here, even for a tool of the
// same name, and the turn is not disturbed.
func TestConversationIgnoresAnotherConversationsPermission(t *testing.T) {
	alias := toolAlias("read_file")
	gateway, events := permissionTurn(t, func(payload map[string]any) []string {
		return []string{
			quickPermissionRequest(connectorName, alias, "other-thread", "other-device"),
			// This conversation's own request follows; its reply comes first
			// only if the other one got none.
			ownPermissionRequest(connectorName, alias, payload),
		}
	})
	if text := replyText(t, events); text != "done" {
		t.Fatalf("another conversation's request must not disturb the turn, got %q", text)
	}
	var decisions []any
	for _, event := range events {
		if event.Kind == "diagnostic" && event.Diag.Event == "permission" {
			decisions = append(decisions, event.Diag.Detail["decision"])
		}
	}
	if len(decisions) != 2 || decisions[0] != "ignored" || decisions[1] != "tool_approval" {
		t.Fatalf("diagnostics must record the ignored request, got %v", decisions)
	}
	permissions := gateway.awaitPermissions(t, 1)
	gateway.mu.Lock()
	thread := gateway.userMessages[0]["thread_id"]
	gateway.mu.Unlock()
	if len(permissions) != 1 || permissions[0]["type"] != "tool_approval" || permissions[0]["conversationId"] != thread {
		t.Fatalf("only this conversation's request may be answered, got %v", permissions)
	}
}

// Denials are capped per turn: past maxPermissionDenials the turn fails.
func TestConversationPermissionDenialsAreCapped(t *testing.T) {
	for _, n := range []int{maxPermissionDenials, maxPermissionDenials + 1} {
		gateway, events := permissionTurn(t, func(payload map[string]any) []string {
			frames := make([]string, n)
			for i := range frames {
				frames[i] = ownPermissionRequest(connectorName, toolAlias("write_file"), payload)
			}
			return frames
		})
		var failure *StreamEvent
		for _, event := range events {
			if event.Kind == "error" {
				failure = &event
			}
		}
		if n <= maxPermissionDenials {
			if failure != nil {
				t.Fatalf("%d denials must not fail the turn: %+v", n, failure)
			}
			gateway.awaitPermissions(t, n)
			continue
		}
		if failure == nil || !strings.Contains(failure.ErrorMsg, "outside this API session's tools") {
			t.Fatalf("%d denials must fail the turn, got %+v", n, failure)
		}
	}
}

// approval_requested follows the same rule: another conversation's approval
// is left to it, this conversation's is denied.
func TestConversationIgnoresAnotherConversationsApproval(t *testing.T) {
	gateway, events := permissionTurn(t, func(payload map[string]any) []string {
		thread, _ := payload["thread_id"].(string)
		return []string{
			`{"type": "approval_requested", "payload": {"approval_id": "ap-other", "thread_id": "other-thread", "tool_name": "bash"}}`,
			`{"type": "approval_requested", "payload": {"approval_id": "ap-own", "thread_id": "` + thread + `", "tool_name": "bash"}}`,
		}
	})
	replyText(t, events)
	waitFor(t, "the approval decision", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.approvals) > 0
	})
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.approvals) != 1 || gateway.approvals[0]["approval_id"] != "ap-own" || gateway.approvals[0]["decision"] != "deny" {
		t.Fatalf("only this conversation's approval may be denied, got %v", gateway.approvals)
	}
}

// Every session the conversation has been on is its own; any other named
// session is another conversation's, whatever device it names. A pool device
// serves several conversations in turn (devices.go), so a device match alone
// says nothing once a session is named; only a request naming no session is
// settled by its device.
func TestConversationRequestOwnership(t *testing.T) {
	c := &conversation{thread: "root", outpost: "device"}
	c.setThread("branch-1")
	c.setThread("branch-2")
	for _, tc := range []struct {
		payload map[string]any
		foreign bool
	}{
		{map[string]any{"conversation_id": "root"}, false},
		{map[string]any{"conversationId": "branch-1"}, false},
		{map[string]any{"kernel_thread_id": "branch-2"}, false},
		{map[string]any{"thread_id": "branch-2"}, false},
		{map[string]any{"invoking_outpost_id": "device"}, false},
		// A session it never saw, asked from its device: another
		// conversation's, whose device this one may have leased since.
		{map[string]any{"conversation_id": "task-1", "invokingOutpostId": "device"}, true},
		{map[string]any{}, false},
		{map[string]any{"outpost_id": "elsewhere"}, false},
		{map[string]any{"conversation_id": "other"}, true},
		{map[string]any{"session_id": "other", "invoking_outpost_id": "elsewhere"}, true},
		{map[string]any{"invokingOutpostId": "elsewhere"}, true},
	} {
		if got := c.foreignRequest(tc.payload); got != tc.foreign {
			t.Errorf("foreignRequest(%v) = %v, want %v", tc.payload, got, tc.foreign)
		}
	}
}

// After an edit moves the conversation to a branch, a request naming the
// branch is still this conversation's.
func TestConversationApprovesOnAdoptedBranch(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	alias := toolAlias("read_file")
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["original_message_id"] != nil {
			// The mock names the edit's branch branch-1; the request names
			// only it, not the device.
			_ = emitRawInnerFrame(ws, quickPermissionRequest(connectorName, alias, "branch-1", ""))
		}
		replyOK(ws, payload)
	}
	ok := assistantText("ok")
	url := gateway.srv.URL
	routedTurn(t, manager, url, userText("one"))
	routedTurn(t, manager, url, userText("one"), ok, userText("two"))
	routedTurn(t, manager, url, userText("one"), ok, userText("two"), ok, userText("recap please"))
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	events, route, err := manager.Turn(context.Background(), testAccount(url),
		toolTurn([]chat.Message{userText("one"), ok, userText("two"), ok, userText("three")}, tools))
	if err != nil || route.Path != "branch" {
		t.Fatalf("the turn must branch: route=%+v err=%v", route, err)
	}
	replyText(t, collectEvents(t, events))
	if permissions := gateway.awaitPermissions(t, 1); permissions[0]["type"] != "tool_approval" || permissions[0]["conversationId"] != "branch-1" {
		t.Fatalf("a request on the adopted branch must be approved, got %v", permissions)
	}
}

// The experimental system_prompt goes on every user message only when set,
// and the frames that carry it stay within Quick's limit: a text that just
// fits one frame without the field is staged with it.
func TestConversationSendsSystemPromptOnlyWhenSet(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	const quickLimit = 64992 // the largest frame Quick was seen to accept
	long := strings.Repeat("x", MaxInnerUserMessageBytes-2000)
	for _, tc := range []struct {
		prompt, text string
		frames       int
	}{
		{"", "hi", 1},
		{"Follow the application instructions supplied for this turn.", "hi", 1},
		{strings.Repeat("p", 4000), long, 2},
	} {
		gateway.mu.Lock()
		before := len(gateway.userMessages)
		gateway.mu.Unlock()
		req := toolTurn([]chat.Message{userText(tc.text)}, nil)
		req.SystemPrompt = tc.prompt
		runTextTurn(t, manager, gateway.srv.URL, req)
		gateway.mu.Lock()
		sent := append([]map[string]any(nil), gateway.userMessages[before:]...)
		gateway.mu.Unlock()
		if len(sent) != tc.frames {
			t.Fatalf("prompt of %d bytes: %d user messages, want %d", len(tc.prompt), len(sent), tc.frames)
		}
		for _, payload := range sent {
			value, ok := payload["system_prompt"]
			if tc.prompt == "" && ok || tc.prompt != "" && value != tc.prompt {
				t.Fatalf("system_prompt = %v (sent %v), want %q", value, ok, tc.prompt)
			}
			if encoded, _ := MarshalAIDPInner(map[string]any{"type": "user_message", "payload": payload}); len(encoded) > quickLimit {
				t.Fatalf("a frame with the system_prompt is %d bytes, over Quick's limit", len(encoded))
			}
		}
	}
}

// The configured locale, time zone and the reply-language rule reach Quick on
// every user message; unset values fall back to en-US and UTC.
func TestConversationSendsUserLocaleAndLanguageRule(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	var mu sync.Mutex
	var locales, zones []any
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		mu.Lock()
		locales = append(locales, payload["user_locale"])
		zones = append(zones, payload["user_timezone"])
		mu.Unlock()
		if prompt, _ := payload["custom_prompt"].(string); !strings.Contains(prompt, "Reply language: only text the user typed is the user speaking.") {
			t.Errorf("reply-language rule missing from custom_prompt: %q", prompt)
		}
		if _, ok := payload["preload_skills"]; ok {
			t.Errorf("a turn without tools must not preload a skill, got %v", payload["preload_skills"])
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	for _, tc := range []struct{ locale, zone, text string }{{"zh-CN", "Asia/Shanghai", "你好"}, {"", "", "hello"}} {
		turn := toolTurn([]chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: tc.text}}}}, nil)
		turn.UserLocale = tc.locale
		turn.UserTimezone = tc.zone
		events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), turn)
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		collectEvents(t, events)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(locales) != 2 || locales[0] != "zh-CN" || locales[1] != DefaultUserLocale {
		t.Fatalf("expected user_locale zh-CN then %s, got %v", DefaultUserLocale, locales)
	}
	if len(zones) != 2 || zones[0] != "Asia/Shanghai" || zones[1] != DefaultUserTimezone {
		t.Fatalf("expected user_timezone Asia/Shanghai then %s, got %v", DefaultUserTimezone, zones)
	}
}

func TestToolArgumentUnwrap(t *testing.T) {
	cases := []struct {
		name      string
		cloudName string
		arguments string
		want      string
		wantError bool
	}{
		{
			name:      "params wrapper",
			cloudName: "quick2api__x_read_file",
			arguments: `{"params":{"path":"a.go"}}`,
			want:      `{"path":"a.go"}`,
		},
		{
			name:      "mcp envelope",
			cloudName: "quick2api__x_read_file",
			arguments: `{"params":{"name":"quick2api__x_read_file","arguments":{"path":"b.go"},"_quickwork":{"result_transport_version":1}}}`,
			want:      `{"path":"b.go"}`,
		},
		{
			name:      "direct arguments",
			cloudName: "quick2api__x_read_file",
			arguments: `{"path":"c.go"}`,
			want:      `{"path":"c.go"}`,
		},
		{
			name:      "mcp envelope names the wrong tool",
			cloudName: "quick2api__x_read_file",
			arguments: `{"params":{"name":"other","arguments":{},"_quickwork":{"result_transport_version":1}}}`,
			wantError: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := unwrapArguments("read_file", tc.cloudName, json.RawMessage(tc.arguments))
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected an error, got %s", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestModelToolNameLength(t *testing.T) {
	device := outpostName("thread-1")
	name := strings.Repeat("a", 128)
	visible := modelToolName(device, name)
	if len(visible) > 64 {
		t.Fatalf("model tool name exceeds 64 bytes: %d", len(visible))
	}
	if len(toolAlias(name)) > 64 {
		t.Fatal("tool alias must stay within 64 bytes")
	}
}

// A tool description longer than Quick takes is cut in the tool definition,
// which points to the rest, and the rest follows in the tool routing prompt;
// nothing is lost, even where the cut falls inside a character.
func TestLongToolDescriptionContinuesInRoutingPrompt(t *testing.T) {
	long := strings.Repeat("小心使用这个工具。Use it with care. ", 400)
	registry, err := newToolRegistry([]chat.Tool{{Name: "read_file", Description: "short"}, {Name: "edit_file", Description: long}})
	if err != nil {
		t.Fatal(err)
	}
	tools := registry.capability()["tools"].([]map[string]any)
	if tools[0]["description"] != "Client tool: read_file\nshort" {
		t.Fatalf("a short description must stay whole: %q", tools[0]["description"])
	}
	cut, _ := tools[1]["description"].(string)
	if len(cut) > maxToolDescription || !utf8.ValidString(cut) || !strings.HasSuffix(cut, prompts.ToolDescriptionCut) {
		t.Fatalf("the definition must fit Quick's limit and point to the rest: %d bytes", len(cut))
	}
	full := "Client tool: edit_file\n" + long
	head := strings.TrimSuffix(cut, prompts.ToolDescriptionCut)
	routing := registry.routingInstructions("out-1", "device")
	if !strings.HasPrefix(full, head) || !strings.Contains(routing, prompts.ToolDescriptionRest("edit_file", modelToolName("device", "edit_file"), full[len(head):])) {
		t.Fatal("the rest of the description must follow in the routing prompt")
	}
	if strings.Contains(routing, "Description of read_file") {
		t.Fatal("a description that fits must not be repeated in the routing prompt")
	}
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func userText(text string) chat.Message {
	return chat.Message{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}}
}

func assistantText(text string) chat.Message {
	return chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: text}}}
}

func runTextTurn(t *testing.T, manager *Manager, gatewayURL string, req TurnRequest) string {
	t.Helper()
	events, _, err := manager.Turn(context.Background(), testAccount(gatewayURL), req)
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	var text string
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "error":
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	return text
}

func TestConversationHeartbeatKeepsIdleSessionAlive(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.heartbeat = 20 * time.Millisecond
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "hi"}})
	}

	if text := runTextTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("hello")}, nil)); text != "hi" {
		t.Fatalf("unexpected reply %q", text)
	}
	waitFor(t, "heartbeats on the pooled conversation", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return gateway.pings >= 3
	})
	if manager.Sessions() != 1 || manager.ActiveConnections() != 1 {
		t.Fatalf("expected the idle conversation to stay pooled, sessions=%d live=%d", manager.Sessions(), manager.ActiveConnections())
	}
}

// A pooled socket that still takes writes but delivers nothing (no pong, no
// keepalive) is half open; it is given up within two heartbeats and a second.
func TestConversationGivesUpSilentSocket(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.heartbeat = 20 * time.Millisecond
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "hi"}})
		// Stop reading: pings get no pong, as behind a dead NAT entry.
		time.Sleep(3 * time.Second)
	}
	if text := runTextTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("hello")}, nil)); text != "hi" {
		t.Fatalf("unexpected reply %q", text)
	}
	waitFor(t, "the silent socket to be given up", func() bool {
		return manager.ActiveConnections() == 0
	})
}

func TestConversationStopsGenerationWhenClientLeaves(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		// Emit from a goroutine so the gateway keeps reading, like the real one,
		// and sees stop_generation while the reply is still streaming.
		go func() {
			// Quick puts message_id beside the payload, not inside it.
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
			// More deltas than the client buffers, so the turn blocks on the client.
			for range 200 {
				if emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "x"}}) != nil {
					return
				}
			}
		}()
	}

	ctx, cancel := context.WithCancel(context.Background())
	tools := []chat.Tool{{Name: "read_file"}}
	events, _, err := manager.Turn(ctx, testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("write a lot")}, tools))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	// Leave once the reply is streaming, so the stop targets its message.
	for event := range events {
		if event.Kind == "text_delta" {
			break
		}
	}
	cancel()
	for range events {
	}

	waitFor(t, "stop_generation and device removal", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.stops) == 1 && gateway.unregisters == 1
	})
	gateway.mu.Lock()
	stop := gateway.stops[0]
	gateway.mu.Unlock()
	if stop["message_id"] != "m1" {
		t.Fatalf("stop_generation must target the reply in flight: %+v", stop)
	}
	waitFor(t, "the conversation socket to close", func() bool { return manager.ActiveConnections() == 0 })
	if manager.Sessions() != 0 {
		t.Fatalf("an abandoned conversation must not be pooled, sessions=%d", manager.Sessions())
	}
}

func TestConversationReregistersChangedTools(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "quick2api", "success": true}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	registeredTools := func(index int) []any {
		t.Helper()
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		capabilities := gateway.puts[index]["capabilities"].([]any)
		if len(capabilities) == 0 {
			return nil
		}
		return capabilities[0].(map[string]any)["tools"].([]any)
	}
	putCount := func() int {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.puts)
	}

	read := chat.Tool{Name: "read_file"}
	write := chat.Tool{Name: "write_file"}
	history := []chat.Message{userText("one")}
	steps := []struct {
		tools []chat.Tool
		puts  int
		wired int
	}{
		{tools: []chat.Tool{read}, puts: 1, wired: 1},
		{tools: []chat.Tool{read, write}, puts: 2, wired: 2},
		{tools: []chat.Tool{read, write}, puts: 2, wired: 2}, // unchanged: no extra call
		{tools: nil, puts: 3, wired: 0},                      // emptied: capability withdrawn
	}
	for index, step := range steps {
		if index > 0 {
			history = append(history, assistantText("ok"), userText(fmt.Sprintf("turn %d", index)))
		}
		runTextTurn(t, manager, gateway.srv.URL, toolTurn(append([]chat.Message(nil), history...), step.tools))
		if got := putCount(); got != step.puts {
			t.Fatalf("step %d: expected %d putOutpost calls, got %d", index, step.puts, got)
		}
		if got := len(registeredTools(step.puts - 1)); got != step.wired {
			t.Fatalf("step %d: expected %d registered tools, got %d", index, step.wired, got)
		}
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 1 {
		t.Fatalf("expected one reused conversation, dials=%d", gateway.dials)
	}
}

func TestConversationSlowClientLosesNoEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("waits past the former 5 s drop window")
	}
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	var want strings.Builder
	for i := range 200 {
		fmt.Fprintf(&want, "%d,", i)
	}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		for i := range 200 {
			_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": fmt.Sprintf("%d,", i)}})
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{}})
	}

	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("count")}, nil))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	first := <-events
	// Stall longer than the old reader waited before discarding a batch.
	time.Sleep(5500 * time.Millisecond)
	text := first.Text
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error event: %+v", event)
		}
		text += event.Text
	}
	if text != want.String() {
		t.Fatalf("reply lost events: got %d bytes, want %d", len(text), want.Len())
	}
}

func TestConversationRouteExplainsMisses(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	turn := func(messages ...chat.Message) Route {
		t.Helper()
		events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(messages, nil))
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		var complete *StreamEvent
		for _, event := range collectEvents(t, events) {
			if event.Kind == "error" {
				t.Fatalf("unexpected error event: %+v", event)
			}
			if event.Kind == "complete" {
				complete = &event
			}
		}
		if complete == nil || complete.Reply == nil || complete.Reply.Text() != "ok" || !complete.Pooled {
			t.Fatalf("complete event must carry the pooled reply: %+v", complete)
		}
		return route
	}
	expect := func(route Route, path, reason string) {
		t.Helper()
		if route.Path != path || route.Reason != reason {
			t.Fatalf("route = %+v, want %s/%s", route, path, reason)
		}
	}

	one, ok := userText("one"), assistantText("ok")
	expect(turn(one), "new", "new")
	expect(turn(one, ok, userText("two")), "reuse", "hit")
	// The session moved past [one, ok]; resending that prefix forks it, which
	// branches the session at "two" instead of importing.
	expect(turn(one, ok, userText("three")), "branch", "forked")

	manager.InvalidateConn("a1")
	expect(turn(one, ok, userText("three"), ok, userText("four")), "import", "invalidated")

	manager.SetSessionTTL(200 * time.Millisecond)
	history := []chat.Message{userText("five")}
	turn(history...)
	time.Sleep(300 * time.Millisecond)
	expect(turn(append(history, ok, userText("six"))...), "import", "expired")
}

func toolImageHistory(image []byte) []chat.Message {
	return []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "look at shot.png"}}},
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "tool_use", ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"shot.png"}`)},
		}},
		{Role: "user", Blocks: []chat.Block{{
			Type: "tool_result", ToolUseID: "tc1",
			Content: []chat.Block{
				{Type: "text", Text: "Read image file"},
				{Type: "image", Digest: "sha256:x", Image: &chat.Image{Name: "image-1.png", MimeType: "image/png", Data: image}},
			},
		}}},
	}
}

func TestConversationToolResultImageUploadedAsSessionFile(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    toolAlias("read_file"),
				"arguments":    map[string]any{"params": map[string]any{"path": "shot.png"}},
			},
		})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Red."}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	history := toolImageHistory(noisePNG(t, 100<<10))
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history[:1], tools))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, tools))
	if err != nil || route.Path != "reuse" {
		t.Fatalf("second turn: route=%+v err=%v", route, err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error: %+v", event)
		}
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.uploads) != 1 || len(gateway.toolResults) != 1 {
		t.Fatalf("uploads=%v toolResults=%d", gateway.uploads, len(gateway.toolResults))
	}
	encoded, _ := json.Marshal(gateway.toolResults[0])
	// A 100 KB image inline would exceed the 64 KB frame cap.
	if len(encoded) > 4<<10 {
		t.Fatalf("tool_result frame carries the image inline: %d bytes", len(encoded))
	}
	content := gateway.toolResults[0]["result"].(map[string]any)["content"].([]any)
	note, _ := content[1].(map[string]any)["text"].(string)
	if content[0].(map[string]any)["text"] != "Read image file" || !strings.Contains(note, "/workspace/attached_files/") {
		t.Fatalf("unexpected tool_result content: %v", content)
	}
}

// An image the user adds while a tool runs reaches the model as a session
// file named in the user update the tool result carries, beside the text.
func TestConversationDeliversImagesTheUserAddsDuringATool(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1", "tool_name": toolAlias("read_file"), "arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
		}})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Seen."}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	history := []chat.Message{
		userText("read a.go"),
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{
			{Type: "tool_result", ToolUseID: "tc1", Content: []chat.Block{{Type: "text", Text: "package main"}}},
			{Type: "text", Text: "also check this screenshot"},
			{Type: "image", Digest: "sha256:shot"},
		}},
	}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history[:1], tools))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	second := toolTurn(history, tools)
	second.Images = []chat.Image{{Name: "shot.png", MimeType: "image/png", Data: noisePNG(t, 8<<10)}}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), second)
	if err != nil || route.Path != "reuse" {
		t.Fatalf("second turn: route=%+v err=%v", route, err)
	}
	if text := replyText(t, collectEvents(t, events)); text != "Seen." {
		t.Fatalf("reply %q", text)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.uploads) != 1 || !strings.HasPrefix(gateway.uploads[0], "user-image-") || len(gateway.toolResults) != 1 {
		t.Fatalf("uploads=%v toolResults=%d", gateway.uploads, len(gateway.toolResults))
	}
	content := gateway.toolResults[0]["result"].(map[string]any)["content"].([]any)
	update, _ := content[len(content)-1].(map[string]any)["text"].(string)
	for _, want := range []string{"[Quick2API client user update]", "also check this screenshot", "The user attached an image", "/workspace/attached_files/"} {
		if !strings.Contains(update, want) {
			t.Fatalf("the user update lacks %q: %q", want, update)
		}
	}
}

func TestConversationImportedToolResultImageRidesContinuation(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Red."}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(toolImageHistory(testPNG(t)), tools))
	if err != nil || route.Path != "import" {
		t.Fatalf("route=%+v err=%v", route, err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error: %+v", event)
		}
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.userMessages) != 1 || len(gateway.uploads) != 1 {
		t.Fatalf("userMessages=%d uploads=%v", len(gateway.userMessages), gateway.uploads)
	}
	attachments, _ := gateway.userMessages[0]["attachments"].([]any)
	text, _ := gateway.userMessages[0]["text"].(string)
	if len(attachments) != 1 || !strings.Contains(text, "images") {
		t.Fatalf("continuation lacks the tool image: text=%q attachments=%v", text, attachments)
	}
}

// directiveGateway calls read_file on the opening turn and finishes otherwise.
func directiveGateway(t *testing.T) (*mockGateway, *Manager, []chat.Tool, []chat.Message) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	finish := func(ws *websocket.Conn) {
		_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "quick2api", "success": true}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Done."}})
	}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "read a.go" {
			finish(ws)
			return
		}
		_ = emitInnerFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    toolAlias("read_file"),
				"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
			},
		})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) { finish(ws) }
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	history := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "read a.go"}}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: "tc1", Content: []chat.Block{{Type: "text", Text: "package main"}}}}},
	}
	return gateway, manager, tools, history
}

func runDirectiveTurn(t *testing.T, manager *Manager, gateway *mockGateway, req TurnRequest) Route {
	t.Helper()
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error: %+v", event)
		}
	}
	return route
}

// A client forces the tool call, then sends its result without tool_choice:
// the directive changed, yet the session must still be reused.
func TestConversationPerTurnDirectiveKeepsSessionReuse(t *testing.T) {
	gateway, manager, tools, history := directiveGateway(t)
	first := toolTurn(history[:1], tools)
	first.Directive = `[Tool Choice = FORCED] You MUST call the declared tool named "read_file" in this turn.`
	runDirectiveTurn(t, manager, gateway, first)
	if route := runDirectiveTurn(t, manager, gateway, toolTurn(history, tools)); route.Path != "reuse" || route.Reason != "hit" {
		t.Fatalf("a dropped per-turn directive must not break reuse: route=%+v", route)
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	text, _ := gateway.userMessages[0]["text"].(string)
	prompt, _ := gateway.userMessages[0]["custom_prompt"].(string)
	if !strings.Contains(prompt, "[Tool Choice = FORCED]") || strings.Contains(text, "[Tool Choice") {
		t.Fatalf("the directive belongs in this turn's custom_prompt: text=%q prompt=%q", text, prompt)
	}
}

// A tool_result frame has no trusted slot for a directive, so a result turn
// that carries one imports and puts it on the continuation's custom_prompt.
func TestConversationToolResultDirectiveImportsFresh(t *testing.T) {
	gateway, manager, tools, history := directiveGateway(t)
	runDirectiveTurn(t, manager, gateway, toolTurn(history[:1], tools))
	second := toolTurn(history, tools)
	second.Directive = "[Output Format] Respond with JSON."
	if route := runDirectiveTurn(t, manager, gateway, second); route.Path != "import" || route.Reason != "directive" {
		t.Fatalf("route=%+v, want an import for the directive", route)
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.toolResults) != 0 || len(gateway.userMessages) != 2 {
		t.Fatalf("toolResults=%d userMessages=%d", len(gateway.toolResults), len(gateway.userMessages))
	}
	prompt, _ := gateway.userMessages[1]["custom_prompt"].(string)
	if !strings.Contains(prompt, "[Output Format] Respond with JSON.") {
		t.Fatalf("continuation prompt lacks the directive: %q", prompt)
	}
	if manager.Sessions() != 1 {
		t.Fatalf("the superseded session must be closed, pooled=%d", manager.Sessions())
	}
}

// A putOutpost whose response is lost may still have created the device, so
// the failed dial removes it; a failed removal is retried once.
func TestConversationRemovesDeviceAfterLostRegistration(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.mu.Lock()
	gateway.failPuts = 1
	gateway.failUnregisters = 1
	gateway.mu.Unlock()

	_, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL),
		toolTurn([]chat.Message{userText("hi")}, []chat.Tool{{Name: "read_file"}}))
	if err == nil {
		t.Fatal("turn succeeded although the tool registration failed")
	}
	waitFor(t, "the device removal and its retry", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.puts) == 1 && gateway.unregisters == 2
	})
}

// A tool result over Quick's 1 MiB frame limit is cut in the middle to fit,
// keeping its head and tail and saying how much was removed; JSON escaping
// is counted. A result that fits is sent as it is.
func TestToolResultFitsQuickFrameLimit(t *testing.T) {
	frameFor := func(text string) (map[string]any, []any) {
		content := []any{map[string]any{"type": "text", "text": text}}
		return map[string]any{"type": "tool_result", "payload": map[string]any{
			"tool_call_id": "t1", "result": map[string]any{"content": content, "isError": false}, "error": nil,
		}}, content
	}
	small, content := frameFor("ok")
	if err := fitToolResult(small, content); err != nil || small["payload"].(map[string]any)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "ok" {
		t.Fatalf("a small result must pass unchanged: %v", err)
	}
	text := "HEAD-MARK\n" + strings.Repeat("\"quoted\" line\n", 120_000) + "TAIL-MARK"
	big, content := frameFor(text)
	if err := fitToolResult(big, content); err != nil {
		t.Fatal(err)
	}
	encoded, err := MarshalAIDPInner(big)
	if err != nil {
		t.Fatal(err)
	}
	got := big["payload"].(map[string]any)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if len(encoded) > maxToolResultFrame || !strings.HasPrefix(got, "HEAD-MARK") || !strings.HasSuffix(got, "TAIL-MARK") ||
		!strings.Contains(got, "over Quick's 1 MiB message limit") {
		t.Fatalf("frame %d bytes (limit %d); head=%v tail=%v", len(encoded), maxToolResultFrame,
			strings.HasPrefix(got, "HEAD-MARK"), strings.HasSuffix(got, "TAIL-MARK"))
	}
}

// A result answers its call under the prefix a layer in front of the gateway
// added to Quick's id, in any order, and Quick is sent its own ids in the
// results' order; a result for a call that is not pending matches nothing.
func TestPendingCallsKnowPrefixedIDs(t *testing.T) {
	const first, second = "0ef1b55e-4fa3-43d1-8659-4efcd42f5bb6", "65cf2aaf-ffc6-4147-8b0b-76d21d53ee8f"
	got, err := pendingCalls([]string{first, second, "tc1"}, []string{"call_" + second, "tc1", "toolu_" + first})
	if err != nil || !slices.Equal(got, []string{second, "tc1", first}) {
		t.Fatalf("pendingCalls = %v, %v", got, err)
	}
	for _, answered := range [][]string{
		{"toolu_" + first, "toolu_" + first},
		{"toolu_" + first, "toolu_tc1"},
		{"toolu_" + first},
	} {
		if _, err := pendingCalls([]string{first, "tc1"}, answered); err == nil {
			t.Fatalf("results %v must not match the pending calls", answered)
		}
	}
}

// Quick refusing the tools with a 4xx that is not about the token or the rate,
// as the HTTP status or as the operation's, fails the setup as
// tools_rejected with what Quick said; a 429 stays a rate limit.
func TestRefusedToolRegistrationIsTyped(t *testing.T) {
	for name, setup := range map[string]func(g *mockGateway){
		"http 400":      func(g *mockGateway) { g.putStatus = http.StatusBadRequest },
		"operation 400": func(g *mockGateway) { g.refuseInnerPuts = 1 },
		"http 429":      func(g *mockGateway) { g.putStatus = http.StatusTooManyRequests },
	} {
		gateway := newMockGateway(t)
		manager := newTestManager(t, gateway.srv.URL)
		gateway.mu.Lock()
		setup(gateway)
		gateway.mu.Unlock()
		_, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL),
			toolTurn([]chat.Message{userText("hi")}, []chat.Tool{{Name: "read_file"}}))
		var upstream *UpstreamError
		if !errors.As(err, &upstream) {
			t.Fatalf("%s: error = %#v, want an upstream error", name, err)
		}
		if name == "http 429" {
			if IsToolsRejected(err) || upstream.Kind != "rate_limited" {
				t.Fatalf("%s: error = %#v, want a rate limit", name, err)
			}
			continue
		}
		if !IsToolsRejected(err) || upstream.Retryable || !strings.Contains(err.Error(), "Tool input schema is invalid") {
			t.Fatalf("%s: error = %#v, want a tools_rejected carrying Quick's answer", name, err)
		}
	}
}

// A response whose body stops arriving is the network's failure, retryable
// on another attempt, not invalid JSON and not a stalled stream.
func TestConversationCutOffResponseIsNetworkFailure(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.mu.Lock()
	gateway.cutPuts = 1
	gateway.mu.Unlock()

	_, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL),
		toolTurn([]chat.Message{userText("hi")}, []chat.Tool{{Name: "read_file"}}))
	var upstream *UpstreamError
	if !errors.As(err, &upstream) || upstream.Code != "connect_failed" || !upstream.Retryable {
		t.Fatalf("error = %#v, want a retryable connect_failed", err)
	}
}

// Quick's keepalives (and other sessions' status frames) are not progress: a
// reply that only gets them stalls into stream_idle_timeout. A built-in tool
// that runs silently longer than the idle timeout does not.
func TestConversationIdleWatchdogIgnoresKeepalivesButNotTools(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetStreamIdleTimeout(300 * time.Millisecond)
	quiet := func(ws *websocket.Conn, ticks int) {
		for range ticks {
			time.Sleep(100 * time.Millisecond)
			if emitInnerFrame(ws, map[string]any{"type": "keepalive", "payload": map[string]any{}}) != nil ||
				emitInnerFrame(ws, map[string]any{"type": "runs_updated", "payload": map[string]any{"thread_id": "other"}}) != nil {
				return
			}
		}
	}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
		if payload["text"] == "run a tool" {
			_ = emitInnerFrame(ws, map[string]any{"type": "tool_start", "message_id": "m1", "payload": map[string]any{"tool_id": "t1", "tool_name": "run_python"}})
			quiet(ws, 8)
			_ = emitInnerFrame(ws, map[string]any{"type": "tool_result", "message_id": "m1", "payload": map[string]any{"tool_id": "t1", "status": "complete"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m1", "payload": map[string]any{"text": "done"}})
			return
		}
		// Keepalives until the gateway gives up on the turn.
		quiet(ws, 40)
	}
	failure := func(text string) *StreamEvent {
		t.Helper()
		events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText(text)}, nil))
		if err != nil {
			t.Fatalf("%s: turn failed to start: %v", text, err)
		}
		for _, event := range collectEvents(t, events) {
			if event.Kind == "error" {
				return &event
			}
		}
		return nil
	}
	started := time.Now()
	if got := failure("stall"); got == nil || got.ErrorCode != "stream_idle_timeout" || time.Since(started) > 2*time.Second {
		t.Fatalf("a reply fed only keepalives = %+v after %s, want stream_idle_timeout within the idle timeout", got, time.Since(started))
	}
	if got := failure("run a tool"); got != nil {
		t.Fatalf("a silent built-in tool must not time out the turn: %+v", got)
	}
}

// An unimportable history is the caller's error on every account: it is
// refused before a connection is spent on it.
func TestConversationRejectsUnimportableHistoryBeforeDialing(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	history := []chat.Message{
		userText("go"),
		{Role: "assistant", Blocks: []chat.Block{toolUse("t1", "read_file")}},
		userText("never mind"),
	}
	_, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	var invalid *InvalidRequestError
	if !errors.As(err, &invalid) {
		t.Fatalf("error = %v, want InvalidRequestError", err)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 0 {
		t.Fatalf("dials = %d, want none for a rejected history", gateway.dials)
	}
}

// A client that sends a tool-only reply back with a "..." text block in front
// (omp did, 2026-12-02) must still reach the pooled session: the key is built
// from what Quick said, not from the placeholder. Before this the follow-up
// imported its history into a fresh cloud session, which had to preload the
// client tools all over again.
func TestConversationReusesSessionWhenClientAddsPlaceholderText(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	alias := toolAlias("read_file")

	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
			},
		})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Done."},
		})
	}

	tools := []chat.Tool{{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL),
		toolTurn([]chat.Message{userText("please read a.go")}, tools))
	if err != nil || route.Path != "new" {
		t.Fatalf("first turn: route=%+v err=%v", route, err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected first turn error: %+v", event)
		}
	}

	history := []chat.Message{
		userText("please read a.go"),
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "text", Text: "..."},
			{Type: "tool_use", ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
		}},
		{Role: "user", Blocks: []chat.Block{{
			Type: "tool_result", ToolUseID: "tc1",
			Content: []chat.Block{{Type: "text", Text: "package main"}},
		}}},
	}
	events, route, err = manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, tools))
	if err != nil || route.Path != "reuse" || route.Reason != "hit" {
		t.Fatalf("follow-up route = %+v err=%v, want reuse/hit", route, err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected follow-up error: %+v", event)
		}
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 1 {
		t.Fatalf("dials = %d, want the pooled session reused", gateway.dials)
	}
}
