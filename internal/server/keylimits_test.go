package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
)

// One HTTP request holds one concurrency slot: a second request over the limit
// gets a 429 in its protocol's shape with Retry-After, and the slot comes back
// when the first turn finishes.
func TestKeyConcurrencyLimitAnswers429AndReleases(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = -1
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{MaxConcurrent: 1}); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-gate
		complete(ws, "ok")
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		first <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`)
	}()
	<-entered

	chat := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"two"}]}`)
	if chat.Code != http.StatusTooManyRequests || !strings.Contains(chat.Body.String(), `"code":"rate_limit_exceeded"`) ||
		!strings.Contains(chat.Body.String(), `"type":"rate_limit_error"`) || chat.Header().Get("Retry-After") == "" {
		t.Fatalf("chat over the concurrency limit: %d %s retry=%q", chat.Code, chat.Body.String(), chat.Header().Get("Retry-After"))
	}
	messages := postAPI(srv, "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"two"}]}`)
	if messages.Code != http.StatusTooManyRequests || !strings.Contains(messages.Body.String(), `"type":"rate_limit_error"`) ||
		messages.Header().Get("Retry-After") == "" || strings.Contains(messages.Body.String(), `"code"`) {
		t.Fatalf("Anthropic over the concurrency limit: %d %s retry=%q", messages.Code, messages.Body.String(), messages.Header().Get("Retry-After"))
	}
	close(gate)
	if got := <-first; got.Code != http.StatusOK {
		t.Fatalf("the first request failed: %d %s", got.Code, got.Body.String())
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	if next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"three"}]}`); next.Code != http.StatusOK {
		t.Fatalf("the slot did not come back: %d %s", next.Code, next.Body.String())
	}
}

// The slot is released by a failed turn and by a departed client, not only by
// a successful one.
func TestKeySlotReturnsAfterErrorAndCancel(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = -1
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{MaxConcurrent: 1}); err != nil {
		t.Fatal(err)
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { emitUpstreamError(ws) }
	if failed := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`); failed.Code != http.StatusBadGateway {
		t.Fatalf("expected the turn to fail, got %d %s", failed.Code, failed.Body.String())
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	if next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"after error"}]}`); next.Code != http.StatusOK {
		t.Fatalf("the slot leaked after a failed turn: %d %s", next.Code, next.Body.String())
	}

	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		entered <- struct{}{}
		<-gate
		complete(ws, "ok")
	}
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"cancel me"}]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer sk-test")
	done := make(chan struct{})
	go func() {
		srv.ServeHTTP(httptest.NewRecorder(), req)
		close(done)
	}()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled request did not return")
	}
	close(gate)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	if next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"after cancel"}]}`); next.Code != http.StatusOK {
		t.Fatalf("the slot leaked after a client cancel: %d %s", next.Code, next.Body.String())
	}
}

// RPM limits the rolling minute and says how long to wait.
func TestKeyRPMCarriesRetryAfter(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = -1
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{RPM: 1}); err != nil {
		t.Fatal(err)
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`); w.Code != http.StatusOK {
		t.Fatalf("first request: %d %s", w.Code, w.Body.String())
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":"rate_limit_exceeded"`) {
		t.Fatalf("over RPM: %d %s", w.Code, w.Body.String())
	}
	secs, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || secs < 1 || secs > 60 {
		t.Fatalf("Retry-After = %q, want 1..60 seconds", w.Header().Get("Retry-After"))
	}
}
