package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A key holder can name any model that resolves (claude-opus-<n> resolves to
// the smart tier), so labelling a turn with the client's string lets one key
// grow a series per request. A turn Quick reported no usage for is labelled
// with the catalog tier instead.
func TestMetricsModelLabelIsNotClientChosen(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "guardrail_blocked", "payload": map[string]any{"message": "no"}})
	}
	for i := range 5 {
		body := fmt.Sprintf(`{"model":"claude-opus-customer-%d","messages":[{"role":"user","content":"hi"}]}`, i)
		if w := postAPI(srv, "/v1/chat/completions", body); w.Code != http.StatusBadRequest {
			t.Fatalf("guardrail turn %d = %d %s, want 400", i, w.Code, w.Body.String())
		}
	}
	w := serve(t, srv, http.MethodGet, "/metrics", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics = %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	series := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "quick2api_requests_total{") {
			if i := strings.Index(line, `model="`); i >= 0 {
				series[line[i:]] = true
			}
		}
	}
	if len(series) != 1 {
		t.Fatalf("5 requests with 5 client-chosen model names produced %d requests_total series: %v", len(series), series)
	}
	if !strings.Contains(body, `quick2api_requests_total{code="content_filter",model="quick-smart",protocol="chat",status="400"} 5`) {
		t.Fatalf("the turn is not labelled with the catalog tier:\n%s", body)
	}
	if strings.Contains(body, "claude-opus-customer-") {
		t.Fatal("the client's model name reached the exposition")
	}
}

// A client that leaves after part of the reply has no served model, so the
// usage is estimated. The per-key usage and the per-model statistics must file
// it under the catalog tier: the key's usage is persisted for 31 days, and a
// key holder varying the name would grow that file without limit.
func TestClientGoneUsageUsesCatalogModel(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": strings.Repeat("part of the reply ", 40)})
		time.Sleep(200 * time.Millisecond)
		leave()
	}
	body := `{"model":"claude-opus-zz-999","stream":true,"messages":[{"role":"user","content":"hello"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(httptest.NewRecorder(), request)

	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 1 || recent[0].Status != "client_gone" || recent[0].HTTPStatus != 499 {
		t.Fatalf("recorded %+v, want one client_gone turn", recent)
	}
	if recent[0].TotalTokens == 0 {
		t.Fatal("the estimated usage of a departed client was not recorded")
	}
	if recent[0].Model != "quick-smart" {
		t.Fatalf("recorded model = %q, want the catalog tier", recent[0].Model)
	}
	snap := srv.metrics.Snapshot()
	if len(snap.ByModel) != 1 || snap.ByModel[0].Model != "quick-smart" {
		t.Fatalf("per-model statistics = %+v, want quick-smart only", snap.ByModel)
	}
	days := srv.keys.UsageDays("sk-test")
	if len(days) != 1 {
		t.Fatalf("key usage days = %+v", days)
	}
	if _, ok := days[0].Models["claude-opus-zz-999"]; ok {
		t.Fatalf("the client's model name reached the key's usage: %+v", days[0].Models)
	}
	if use := days[0].Models["quick-smart"]; use == nil || use.Requests != 1 || use.Input == 0 {
		t.Fatalf("key usage = %+v, want one quick-smart row", days[0].Models)
	}
}
