package server

import (
	"bufio"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
)

// stsText is the AWS token message Quick forwards; new-api's default
// AutomaticDisableKeywords contains it, and it names the provider's auth
// system, so it must never reach a client.
const stsText = "The security token included in the request is invalid"

// new-api's defaults (setting/operation_setting/operation_setting.go).
var newAPIDisableKeywords = []string{
	"Your credit balance is too low",
	"This organization has been disabled.",
	"You exceeded your current quota",
	"Permission denied",
	"The security token included in the request is invalid",
	"Operation not allowed",
	"Your account is not authorized",
}

// The fixed sentences must not carry a provider name, an account detail, or a
// phrase a reseller platform treats as a dead channel.
func TestClientErrorTextIsProviderNeutral(t *testing.T) {
	codes := []string{
		"upstream_auth_error", "auth_error", "rate_limit_exceeded", "rate_limited",
		"usage_blocked", "request_timeout", "stream_idle_timeout", "empty_stream",
		"content_filter", "invalid_request", "context_length_exceeded", "upstream_error",
		"delivery_failure", "service_overloaded", "frame_too_large", "tools_rejected",
	}
	forbidden := append([]string{"quick", "amazon", "aws", "account", "outpost", "device", "arn", "email"}, newAPIDisableKeywords...)
	for _, code := range codes {
		text := strings.ToLower(clientErrorText(code, "msg_0123456789"))
		for _, word := range forbidden {
			if strings.Contains(text, strings.ToLower(word)) {
				t.Errorf("code %s: %q contains %q", code, text, word)
			}
		}
		if !strings.HasSuffix(text, "(request id: msg_0123456789)") {
			t.Errorf("code %s: %q must end with the request id", code, text)
		}
	}
}

func emitUpstreamError(ws *websocket.Conn) {
	_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "InternalFailure", "message": stsText})
}

// Every protocol, before output and after output, replaces upstream text with
// the fixed sentence; the raw text stays out of the response.
func TestUpstreamTextNeverReachesTheClient(t *testing.T) {
	paths := []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`},
		{"anthropic", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`},
		{"responses", "/v1/responses", `{"model":"quick-opus-5.5","input":"hi"}`},
	}
	for _, p := range paths {
		for _, midStream := range []bool{false, true} {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1")
			srv.conf().SSEKeepAliveSec = -1
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				if midStream {
					_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "partial "}})
				}
				emitUpstreamError(ws)
			}
			body := p.body
			if midStream {
				body = strings.Replace(body, `{`, `{"stream":true,`, 1)
			}
			w := postAPI(srv, p.path, body)
			text := w.Body.String()
			for _, leaked := range []string{stsText, "security token", "Quick", "Amazon", "AWS"} {
				if strings.Contains(text, leaked) {
					t.Fatalf("%s mid-stream=%v: %q leaked into the response:\n%s", p.name, midStream, leaked, text)
				}
			}
			if !strings.Contains(text, "(request id: ") {
				t.Fatalf("%s mid-stream=%v: the message must name the request id:\n%s", p.name, midStream, text)
			}
		}
	}
}

// The console request log keeps the raw upstream text the client never saw.
func TestRequestLogKeepsRawUpstreamText(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { emitUpstreamError(ws) }

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), stsText) {
		t.Fatalf("the client body leaked the upstream text: %s", w.Body.String())
	}
	requestLog.Flush()

	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	if len(sessions) == 0 {
		t.Fatal("no request log was written")
	}
	found := false
	for _, path := range sessions {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 0, 4096), 1<<20)
		for scanner.Scan() {
			var line map[string]any
			if json.Unmarshal(scanner.Bytes(), &line) != nil {
				continue
			}
			if strings.Contains(scanner.Text(), stsText) {
				found = true
			}
		}
		_ = file.Close()
	}
	if !found {
		t.Fatalf("the request log must keep the raw upstream text")
	}
}
