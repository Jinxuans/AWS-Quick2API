package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
)

func readLogLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var lines []map[string]any
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		var parsed map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid log line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, parsed)
	}
	return lines
}

func linesOfType(lines []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, line := range lines {
		if line["type"] == kind {
			out = append(out, line)
		}
	}
	return out
}

func TestRequestLogRecordsConversationWithoutContent(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Reading the secret file."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1",
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": "secret.go"}},
		}})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 120, "cache_read_tokens": 80, "output_tokens": 7}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "It declares package main."}})
	}
	post := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("User-Agent", "test-agent/1.0")
		recorder := httptest.NewRecorder()
		srv.ServeHTTP(recorder, req)
		return recorder
	}
	const tools = `"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]`

	first := post("sk-test", `{"model":"quick-opus-5.5","stream":true,
		"messages":[{"role":"user","content":"open secret.go please"}],`+tools+`}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first request failed: %d %s", first.Code, first.Body.String())
	}
	second := post("sk-test", `{"model":"quick-opus-5.5","stream":true,
		"messages":[
			{"role":"user","content":"open secret.go please"},
			{"role":"assistant","content":"Reading the secret file.","tool_calls":[{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"secret.go\"}"}}]},
			{"role":"tool","tool_call_id":"tc1","content":"package main // hunter2"}
		],`+tools+`}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second request failed: %d %s", second.Code, second.Body.String())
	}
	if rejected := post("wrong-key", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`); rejected.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a bad key, got %d", rejected.Code)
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
		t.Fatalf("both turns must land in one session file, got %v", sessions)
	}
	raw, err := os.ReadFile(sessions[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"open secret.go", "Reading the secret", "secret.go", "hunter2", "package main"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("conversation content %q reached the log:\n%s", secret, raw)
		}
	}

	lines := readLogLines(t, sessions[0])
	header := linesOfType(lines, "session")
	if len(header) != 1 || header[0]["protocol"] != "openai_chat" || header[0]["client"] != "test-agent/1.0" {
		t.Fatalf("unexpected session header: %v", header)
	}
	attempts := linesOfType(lines, "attempt")
	if len(attempts) != 2 {
		t.Fatalf("expected one attempt per request, got %v", attempts)
	}
	if attempts[0]["path"] != "new" || attempts[0]["reason"] != "new" || attempts[0]["account"] != "a1" {
		t.Fatalf("first attempt must open a new cloud session: %v", attempts[0])
	}
	if attempts[1]["path"] != "reuse" || attempts[1]["reason"] != "hit" || attempts[1]["sticky"] != true {
		t.Fatalf("second attempt must reuse the pooled session: %v", attempts[1])
	}
	for _, end := range linesOfType(lines, "attempt_end") {
		if end["ok"] != true || end["frames"] != float64(1) {
			t.Fatalf("attempts must succeed with one frame: %v", end)
		}
	}

	ends := linesOfType(lines, "turn_end")
	if len(ends) != 2 {
		t.Fatalf("expected two turn_end lines, got %v", ends)
	}
	if ends[0]["status"] != "ok" || ends[0]["stop"] != "tool_calls" || ends[0]["close"] != "pooled" {
		t.Fatalf("unexpected first turn_end: %v", ends[0])
	}
	if ends[1]["status"] != "ok" || ends[1]["stop"] != "stop" || ends[1]["http"] != float64(200) {
		t.Fatalf("unexpected second turn_end: %v", ends[1])
	}
	usage, _ := ends[1]["usage"].(map[string]any)
	if usage["input"] != float64(120) || usage["cache_read"] != float64(80) || usage["output"] != float64(7) {
		t.Fatalf("usage must be Quick's raw report: %v", ends[1]["usage"])
	}
	starts := linesOfType(lines, "turn_start")
	if len(starts) != 2 || starts[1]["parent"] != ends[0]["key"] || starts[1]["parent"] == nil {
		t.Fatalf("the second turn must continue the first turn's key: starts=%v ends=%v", starts, ends)
	}

	// The second request logs only the message it added: the tool result.
	messages := linesOfType(lines, "message")
	if len(messages) != 4 {
		t.Fatalf("expected user, assistant, tool result, assistant messages, got %d: %v", len(messages), messages)
	}
	toolResult := messages[2]["blocks"].([]any)[0].(map[string]any)
	if messages[2]["role"] != "user" || toolResult["type"] != "tool_result" || toolResult["tool_use_id"] != "tc1" || toolResult["bytes"] != float64(len("package main // hunter2")) {
		t.Fatalf("unexpected tool result shape: %v", messages[2])
	}
	reply := messages[1]["blocks"].([]any)
	call := reply[len(reply)-1].(map[string]any)
	if call["type"] != "tool_use" || call["name"] != "read_file" || call["id"] != "tc1" {
		t.Fatalf("unexpected tool call shape: %v", messages[1])
	}

	rejected, _ := filepath.Glob(filepath.Join(logDir, "rejected-*.jsonl"))
	if len(rejected) != 1 {
		t.Fatalf("expected one rejected log, got %v", rejected)
	}
	refused := readLogLines(t, rejected[0])
	if len(refused) != 1 || refused[0]["http"] != float64(401) || refused[0]["path"] != "/v1/chat/completions" {
		t.Fatalf("unexpected rejected entry: %v", refused)
	}
	if errInfo, _ := refused[0]["error"].(map[string]any); errInfo["code"] != "invalid_api_key" {
		t.Fatalf("rejected entry must carry the error code: %v", refused[0])
	}
}

func TestRequestLogRecordsAccountRotation(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)

	var turns atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if turns.Add(1) == 1 {
			_ = emitGatewayFrame(ws, map[string]any{"type": "rate_limited", "payload": map[string]any{"message": "slow down"}})
			return
		}
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "hi"}})
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer sk-test")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", recorder.Code, recorder.Body.String())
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
		t.Fatalf("expected one session file, got %v", sessions)
	}
	lines := readLogLines(t, sessions[0])
	attempts := linesOfType(lines, "attempt")
	ends := linesOfType(lines, "attempt_end")
	if len(attempts) != 2 || len(ends) != 2 {
		t.Fatalf("expected two attempts, got %v / %v", attempts, ends)
	}
	if attempts[0]["account"] == attempts[1]["account"] {
		t.Fatalf("the retry must move to another account: %v", attempts)
	}
	failed, _ := ends[0]["error"].(map[string]any)
	if ends[0]["ok"] != false || ends[0]["retry"] != "rotate_account" || failed["code"] != "rate_limited" || failed["msg"] != "slow down" {
		t.Fatalf("first attempt must record the rotation and upstream error: %v", ends[0])
	}
	if ends[1]["ok"] != true {
		t.Fatalf("second attempt must succeed: %v", ends[1])
	}
	turnEnd := linesOfType(lines, "turn_end")
	if len(turnEnd) != 1 || turnEnd[0]["status"] != "ok" || turnEnd[0]["attempts"] != float64(2) {
		t.Fatalf("unexpected turn_end: %v", turnEnd)
	}
}
