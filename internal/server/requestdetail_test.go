package server

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
	"quick2api/internal/convlog"
)

// syncBuffer is a log destination safe for concurrent writers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type requestDetail struct {
	Req     string           `json:"req"`
	SID     string           `json:"sid"`
	Session map[string]any   `json:"session"`
	Events  []map[string]any `json:"events"`
	Turns   []struct {
		Req      string `json:"req"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
	} `json:"turns"`
}

func getDetail(t *testing.T, srv *Server, id string) (int, requestDetail, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/detail?id="+id, nil)
	req.Header.Set("Authorization", "Bearer "+srv.conf().AdminAPIKeys[0])
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	var detail requestDetail
	var raw map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &detail)
	_ = json.Unmarshal(recorder.Body.Bytes(), &raw)
	return recorder.Code, detail, raw
}

func eventsOfType(events []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, event := range events {
		if event["type"] == kind {
			out = append(out, event)
		}
	}
	return out
}

// A request ID from the console's request tables or a runtime log line opens
// that request's conversation log lines, and its session lists every turn.
func TestRequestDetailJoinsRequestsAndRuntimeLogs(t *testing.T) {
	var runtime syncBuffer
	log.SetOutput(&runtime)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	requestLog, err := convlog.Open(t.TempDir(), 14*24*time.Hour)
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
		complete(ws, "ok")
	}
	first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`)
	second := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[
		{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"}]}`)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("requests failed: %d %s / %d %s", first.Code, first.Body.String(), second.Code, second.Body.String())
	}
	firstID, secondID := first.Header().Get("X-Request-Id"), second.Header().Get("X-Request-Id")

	// The runtime log names the request it acted for.
	if !strings.Contains(runtime.String(), "req="+firstID) {
		t.Fatalf("runtime log lines must name request %s:\n%s", firstID, runtime.String())
	}

	code, detail, _ := getDetail(t, srv, firstID)
	if code != http.StatusOK || detail.Req != firstID || detail.Session["protocol"] != "openai_chat" {
		t.Fatalf("detail for the first request: %d %+v", code, detail)
	}
	for _, event := range detail.Events {
		if event["req"] != firstID {
			t.Fatalf("detail must hold only the request's own lines: %v", event)
		}
	}
	attempts := eventsOfType(detail.Events, "attempt")
	ends := eventsOfType(detail.Events, "attempt_end")
	if len(attempts) != 2 || len(ends) != 2 || ends[0]["retry"] != "rotate_account" {
		t.Fatalf("the first request must show both attempts and the rotation: %v / %v", attempts, ends)
	}
	for _, attempt := range attempts {
		if thread, _ := attempt["thread"].(string); thread == "" {
			t.Fatalf("each attempt must name its cloud session: %v", attempt)
		}
	}

	code, detail, _ = getDetail(t, srv, secondID)
	if code != http.StatusOK {
		t.Fatalf("detail for the second request: %d", code)
	}
	reuse := eventsOfType(detail.Events, "attempt")
	if len(reuse) != 1 || reuse[0]["path"] != "reuse" || reuse[0]["thread"] != attempts[1]["thread"] {
		t.Fatalf("the second request must reuse the first one's cloud session: %v vs %v", reuse, attempts[1])
	}
	if len(detail.Turns) != 2 || detail.Turns[0].Req != firstID || detail.Turns[1].Req != secondID ||
		detail.Turns[0].Status != "ok" || detail.Turns[0].Attempts != 2 || detail.Turns[1].Status != "ok" {
		t.Fatalf("the session must list both turns in order: %+v", detail.Turns)
	}

	if code, _, raw := getDetail(t, srv, "chatcmpl-unknown"); code != http.StatusNotFound || raw["error"].(map[string]any)["code"] != "request_not_found" {
		t.Fatalf("an unknown request must be a 404 request_not_found: %d %v", code, raw)
	}

	status := httptest.NewRecorder()
	statusReq := httptest.NewRequest(http.MethodGet, "/admin/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+srv.conf().AdminAPIKeys[0])
	srv.ServeHTTP(status, statusReq)
	if !strings.Contains(status.Body.String(), `"request_log":true`) {
		t.Fatalf("status must tell the console that details exist: %s", status.Body.String())
	}
}

// The detail names the inference key a request came with as the console's key
// list does: its policy's name, the masked key and its id. A key revoked since
// is known by its id alone.
func TestRequestDetailNamesTheKey(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	requestLog, err := convlog.Open(t.TempDir(), 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)
	answerOK(stub)
	const key = "sk-customer-0123456789abcdef"
	srv.conf().APIKeys = append(srv.conf().APIKeys, key)
	if err := srv.keys.SetPolicy(key, &apikeys.Policy{Name: "客户 A"}); err != nil {
		t.Fatal(err)
	}
	response := serve(t, srv, http.MethodPost, "/v1/chat/completions", key, `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
	}
	id := response.Header().Get("X-Request-Id")
	keyOf := func() map[string]any {
		t.Helper()
		code, _, raw := getDetail(t, srv, id)
		if code != http.StatusOK {
			t.Fatalf("detail: %d %v", code, raw)
		}
		named, _ := raw["key"].(map[string]any)
		return named
	}
	if named := keyOf(); named["id"] != keyID(key) || named["name"] != "客户 A" || named["masked"] != maskKey(key) || named["revoked"] != nil {
		t.Fatalf("the detail must name the key: %v", named)
	}
	srv.conf().APIKeys = srv.conf().APIKeys[:1]
	if named := keyOf(); named["id"] != keyID(key) || named["revoked"] != true || named["masked"] != nil || named["name"] != nil {
		t.Fatalf("a revoked key must be known by its id alone: %v", named)
	}
}

func TestRequestDetailWithoutRequestLog(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	code, _, raw := getDetail(t, srv, "chatcmpl-any")
	if code != http.StatusNotFound || raw["error"].(map[string]any)["code"] != "request_log_disabled" {
		t.Fatalf("details need the request log: %d %v", code, raw)
	}
}
