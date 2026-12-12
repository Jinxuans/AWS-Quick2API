package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// A finished request lands in the key's daily per-model buckets; the console
// view sums today and the month, and the CSV export is admin-only.
func TestKeyUsageBucketsCSVAndTotals(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = -1
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "ok"})
		gatewayFrame(ws, "turn_usage", map[string]any{
			"input_tokens": 10, "cache_read_tokens": 4, "cache_write_tokens": 2, "output_tokens": 3,
			"served_model_id": "us.anthropic.claude-opus-5-5",
		})
		gatewayFrame(ws, "message_complete", map[string]any{"text": "ok"})
	}
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`); w.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", w.Code, w.Body.String())
	}

	view := srv.keyLimits("sk-test")
	if view.Today.Requests != 1 || view.Today.InputTokens != 10 || view.Today.CacheReadTokens != 4 ||
		view.Today.CacheWriteTokens != 2 || view.Today.OutputTokens != 3 || view.Today.TotalTokens != 19 {
		t.Fatalf("today = %+v", view.Today)
	}
	if view.Month.Requests != 1 || view.Month.TotalTokens != 19 {
		t.Fatalf("month = %+v", view.Month)
	}

	id := keyID("sk-test")
	path := "/admin/keys/" + id + "/usage.csv"
	if w := serve(t, srv, http.MethodGet, path, "", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated CSV: %d %s", w.Code, w.Body.String())
	}
	w := serve(t, srv, http.MethodGet, path, "sk-test-admin", "", nil)
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("CSV: %d %s", w.Code, w.Body.String())
	}
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "day,model,requests,input_tokens") {
		t.Fatalf("CSV header/rows = %q", lines)
	}
	if !strings.Contains(lines[1], "claude-opus-5-5") || !strings.Contains(lines[1], ",10,4,2,3") {
		t.Fatalf("CSV row = %q", lines[1])
	}
	if w := serve(t, srv, http.MethodGet, "/admin/keys/nope/usage.csv", "sk-test-admin", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown key CSV: %d %s", w.Code, w.Body.String())
	}
}
