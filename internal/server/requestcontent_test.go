package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

const testAdminPassword = "ContentTestPass!42"

type contentBody struct {
	Req    string `json:"req"`
	Mode   string `json:"mode"`
	System *struct {
		SHA   string `json:"sha"`
		Text  string `json:"text"`
		Bytes int    `json:"bytes"`
	} `json:"system"`
	Messages []struct {
		Role    string `json:"role"`
		Reply   bool   `json:"reply"`
		Partial bool   `json:"partial"`
		Blocks  []struct {
			Type      string `json:"type"`
			Text      string `json:"text"`
			ID        string `json:"id"`
			Name      string `json:"name"`
			ToolUseID string `json:"tool_use_id"`
			Bytes     int    `json:"bytes"`
		} `json:"blocks"`
	} `json:"messages"`
}

// newContentServer serves one stub account with the request log on and
// content logging in mode.
func newContentServer(t *testing.T, mode string) (*gatewayStub, *Server, *convlog.Logger, string) {
	t.Helper()
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	srv.conf().RequestLogContent = mode
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour, convlog.WithContentRetention(3*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(requestLog.Close)
	srv.SetConversationLog(requestLog)
	return stub, srv, requestLog, logDir
}

// adminCookie signs in through the console's login endpoint.
func adminCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, testAdminPassword)
	req := httptest.NewRequest(http.MethodPost, "/admin/auth/login",
		strings.NewReader(`{"username":"root","password":"`+testAdminPassword+`"}`))
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected one session cookie, got %v", cookies)
	}
	return cookies[0]
}

func getContent(t *testing.T, srv *Server, id string, cookie *http.Cookie) (int, contentBody, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/content?id="+id, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	} else {
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
	}
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	var body contentBody
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	return recorder.Code, body, recorder.Body.String()
}

func errorCode(raw string) string {
	var parsed struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &parsed)
	return parsed.Error.Code
}

// assertAligned checks that content messages mirror the detail's message
// events one for one, block for block.
func assertAligned(t *testing.T, srv *Server, id string, content contentBody) []map[string]any {
	t.Helper()
	code, detail, _ := getDetail(t, srv, id)
	if code != http.StatusOK {
		t.Fatalf("detail for %s: %d", id, code)
	}
	messages := eventsOfType(detail.Events, "message")
	if len(messages) != len(content.Messages) {
		t.Fatalf("%s: %d metadata messages vs %d content messages: %v / %+v", id, len(messages), len(content.Messages), messages, content.Messages)
	}
	for i, meta := range messages {
		got := content.Messages[i]
		partial, _ := meta["partial"].(bool)
		blocks, _ := meta["blocks"].([]any)
		if meta["role"] != got.Role || partial != got.Partial || len(blocks) != len(got.Blocks) {
			t.Fatalf("%s message %d: metadata %v vs content %+v", id, i, meta, got)
		}
		for j, raw := range blocks {
			if raw.(map[string]any)["type"] != got.Blocks[j].Type {
				t.Fatalf("%s message %d block %d: metadata %v vs content %+v", id, i, j, raw, got.Blocks[j])
			}
		}
	}
	return messages
}

func contentFiles(t *testing.T, logDir string) []string {
	t.Helper()
	var files []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(entry.Name(), ".content.jsonl") {
			files = append(files, path)
		}
		return nil
	})
	return files
}

// "all" records the system prompt, the inputs, the reply text, thinking and
// tool arguments verbatim, and only a signed-in admin reads them.
func TestRequestContentAllRecordsConversation(t *testing.T) {
	stub, srv, requestLog, logDir := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{"type": "thinking_delta", "payload": map[string]any{"delta": "Let me think."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Reading the file."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1",
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": "secret.go"}},
		}})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		complete(ws, "It declares package main.")
	}
	const tools = `"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]`
	// ~40 KB: past the old 32 KiB per-block cap, still one upstream frame.
	userText := "open secret.go\n" + strings.Repeat("长文本 line ", 2700)
	user, _ := json.Marshal(userText)
	system, _ := json.Marshal("You are terse.")
	first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[
		{"role":"system","content":`+string(system)+`},{"role":"user","content":`+string(user)+`}],`+tools+`}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first request failed: %d %s", first.Code, first.Body.String())
	}
	second := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[
		{"role":"system","content":`+string(system)+`},{"role":"user","content":`+string(user)+`},
		{"role":"assistant","content":"Reading the file.","tool_calls":[{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"secret.go\"}"}}]},
		{"role":"tool","tool_call_id":"tc1","content":"package main // hunter2"}],`+tools+`}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second request failed: %d %s", second.Code, second.Body.String())
	}
	firstID, secondID := first.Header().Get("X-Request-Id"), second.Header().Get("X-Request-Id")

	if code, _, raw := getContent(t, srv, firstID, nil); code != http.StatusUnauthorized || errorCode(raw) != "admin_auth_required" {
		t.Fatalf("an inference key must not read content: %d %s", code, raw)
	}
	adminKey := srv.conf().AdminAPIKeys[0]
	if w := serveWith(srv, http.MethodGet, "/admin/requests/content?id="+firstID, bearer(adminKey)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "You are terse.") {
		t.Fatalf("an admin key must read content: %d %s", w.Code, w.Body.String())
	}
	if w := serveWith(srv, http.MethodGet, "/admin/requests/content?id="+firstID, func(r *http.Request) { r.Header.Set("x-api-key", adminKey) }); w.Code != http.StatusOK {
		t.Fatalf("an admin x-api-key must read content: %d %s", w.Code, w.Body.String())
	}

	code, content, raw := getContent(t, srv, firstID, cookie)
	if code != http.StatusOK || content.Req != firstID || content.Mode != config.ContentAll {
		t.Fatalf("content for the first request: %d %s", code, raw)
	}
	if content.System == nil || content.System.Text != "You are terse." || content.System.SHA == "" {
		t.Fatalf("the system prompt must be recorded verbatim: %s", raw)
	}
	assertAligned(t, srv, firstID, content)
	if len(content.Messages) != 2 {
		t.Fatalf("expected the user message and the reply: %s", raw)
	}
	input := content.Messages[0]
	if input.Role != "user" || input.Reply || input.Blocks[0].Type != "text" ||
		input.Blocks[0].Text != userText || input.Blocks[0].Bytes != len(userText) {
		t.Fatalf("the input must be recorded whole: role=%s type=%s bytes=%d want %d",
			input.Role, input.Blocks[0].Type, input.Blocks[0].Bytes, len(userText))
	}
	reply := content.Messages[1]
	if reply.Role != "assistant" || !reply.Reply || reply.Partial || len(reply.Blocks) != 3 {
		t.Fatalf("unexpected reply content: %+v", reply)
	}
	if reply.Blocks[0].Type != "thinking" || reply.Blocks[0].Text != "Let me think." ||
		reply.Blocks[1].Type != "text" || reply.Blocks[1].Text != "Reading the file." ||
		reply.Blocks[2].Type != "tool_use" || reply.Blocks[2].ID != "tc1" || reply.Blocks[2].Name != "read_file" ||
		!strings.Contains(reply.Blocks[2].Text, "secret.go") {
		t.Fatalf("the reply must keep thinking, text and tool arguments: %+v", reply.Blocks)
	}

	code, content, raw = getContent(t, srv, secondID, cookie)
	if code != http.StatusOK {
		t.Fatalf("content for the second request: %d %s", code, raw)
	}
	assertAligned(t, srv, secondID, content)
	if content.System == nil || !strings.Contains(content.System.Text, "You are terse.") {
		t.Fatalf("a continued request must still show its system prompt: %s", raw)
	}
	if len(content.Messages) != 2 || content.Messages[0].Blocks[0].Type != "tool_result" ||
		content.Messages[0].Blocks[0].ToolUseID != "tc1" || content.Messages[0].Blocks[0].Text != "package main // hunter2" ||
		content.Messages[1].Blocks[0].Text != "It declares package main." {
		t.Fatalf("the second request must hold the tool result and the answer: %s", raw)
	}

	if code, _, raw := getContent(t, srv, "chatcmpl-unknown", cookie); code != http.StatusNotFound || errorCode(raw) != "request_content_not_found" {
		t.Fatalf("an unknown request must be a 404: %d %s", code, raw)
	}

	requestLog.Flush()
	files := contentFiles(t, logDir)
	if len(files) != 1 {
		t.Fatalf("expected one content file, got %v", files)
	}
	disk, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if systems := strings.Count(string(disk), `"type":"system"`); systems != 1 {
		t.Fatalf("the system prompt must be written once per session, got %d", systems)
	}
}

// "errors" records nothing for a request that succeeded and everything for
// one that failed.
func TestRequestContentErrorsRecordsOnlyFailures(t *testing.T) {
	stub, srv, requestLog, logDir := newContentServer(t, config.ContentErrors)
	cookie := adminCookie(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if strings.Contains(string(mustJSON(payload)), "please fail") {
			_ = emitGatewayFrame(ws, map[string]any{"type": "rate_limited", "payload": map[string]any{"message": "slow down"}})
			return
		}
		complete(ws, "fine")
	}
	ok := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"this one works"}]}`)
	failed := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"please fail"}]}`)
	if ok.Code != http.StatusOK || failed.Code != http.StatusTooManyRequests {
		t.Fatalf("unexpected statuses: %d %s / %d %s", ok.Code, ok.Body.String(), failed.Code, failed.Body.String())
	}
	if code, _, raw := getContent(t, srv, ok.Header().Get("X-Request-Id"), cookie); code != http.StatusNotFound || errorCode(raw) != "request_content_not_found" {
		t.Fatalf("a request that succeeded must have no text: %d %s", code, raw)
	}
	failedID := failed.Header().Get("X-Request-Id")
	code, content, raw := getContent(t, srv, failedID, cookie)
	if code != http.StatusOK || content.Mode != config.ContentErrors || len(content.Messages) != 1 ||
		content.Messages[0].Blocks[0].Text != "please fail" {
		t.Fatalf("a failed request must keep its text: %d %s", code, raw)
	}
	assertAligned(t, srv, failedID, content)

	requestLog.Flush()
	for _, file := range contentFiles(t, logDir) {
		if disk, _ := os.ReadFile(file); strings.Contains(string(disk), "this one works") {
			t.Fatalf("a request that succeeded reached the content file:\n%s", disk)
		}
	}
}

func mustJSON(v any) []byte {
	encoded, _ := json.Marshal(v)
	return encoded
}

func TestRequestContentDisabled(t *testing.T) {
	_, srv, _, _ := newContentServer(t, config.ContentOff)
	cookie := adminCookie(t, srv)
	if code, _, raw := getContent(t, srv, "chatcmpl-any", cookie); code != http.StatusNotFound || errorCode(raw) != "request_log_content_disabled" {
		t.Fatalf("content must be off: %d %s", code, raw)
	}
}

// A client that leaves mid-stream leaves a partial reply line, in the
// metadata and in the content.
func TestRequestContentPartialReplyOnDisconnect(t *testing.T) {
	stub, srv, requestLog, _ := newContentServer(t, config.ContentAll)
	cookie := adminCookie(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "partial answer"}})
	}
	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"tell me"}]}`))
	req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	id := resp.Header.Get("X-Request-Id")
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended before the first text: %v", err)
		}
		if strings.Contains(line, "partial answer") {
			break
		}
	}
	cancel()
	_ = resp.Body.Close()

	deadline := time.Now().Add(10 * time.Second)
	for {
		detail, err := requestLog.Lookup(id)
		if err == nil && strings.Contains(string(detail.Events[len(detail.Events)-1]), `"type":"turn_end"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the request never ended: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	code, content, raw := getContent(t, srv, id, cookie)
	if code != http.StatusOK {
		t.Fatalf("content: %d %s", code, raw)
	}
	messages := assertAligned(t, srv, id, content)
	reply := messages[len(messages)-1]
	if reply["role"] != "assistant" || reply["partial"] != true {
		t.Fatalf("the metadata must keep a partial reply: %v", reply)
	}
	got := content.Messages[len(content.Messages)-1]
	if !got.Reply || !got.Partial || len(got.Blocks) != 1 || got.Blocks[0].Text != "partial answer" {
		t.Fatalf("the content must keep the partial reply: %s", raw)
	}
	_, detail, _ := getDetail(t, srv, id)
	ends := eventsOfType(detail.Events, "turn_end")
	if len(ends) != 1 || ends[0]["status"] != "client_gone" {
		t.Fatalf("the turn must end as client_gone: %v", ends)
	}
}
