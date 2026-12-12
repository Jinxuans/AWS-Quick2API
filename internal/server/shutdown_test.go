package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A streaming turn already admitted finishes during the drain, while a new
// request that reaches the server gets the restarting 503.
func TestShutdownDrainsInflightAndRejectsNew(t *testing.T) {
	stub := newGatewayStub(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		once.Do(func() { close(entered) })
		<-release
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "pong"}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 5, "output_tokens": 1}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "pong"}})
	}
	srv := newGatewayServer(t, stub.srv.URL)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	type result struct {
		status int
		body   string
		err    error
	}
	streamRes := make(chan result, 1)
	go func() {
		resp, err := postChat(ts.Client(), ts.URL, `{"model":"quick-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if err != nil {
			streamRes <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		streamRes <- result{status: resp.StatusCode, body: string(body)}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the streaming turn never started")
	}

	srv.BeginShutdown()
	resp, err := postChat(ts.Client(), ts.URL, `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	newBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(newBody), "server_restarting") {
		t.Fatalf("new request during drain = %d %s", resp.StatusCode, newBody)
	}
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Fatal("the draining 503 carries no Retry-After")
	}

	close(release)
	select {
	case got := <-streamRes:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusOK || !strings.Contains(got.body, "[DONE]") {
			t.Fatalf("in-flight stream did not finish: %d %s", got.status, got.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the in-flight stream did not finish during the drain")
	}
	if !srv.WaitInflight(5 * time.Second) {
		t.Fatal("requests were still in flight after the stream finished")
	}
}

// Requests still running when the grace ends are canceled and end with the
// protocol's error frame, not a dropped connection.
func TestShutdownCancelEndsStreamWithError(t *testing.T) {
	stub := newGatewayStub(t)
	entered := make(chan struct{})
	block := make(chan struct{})
	var once sync.Once
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		once.Do(func() { close(entered) })
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "par"}})
		<-block
	}
	t.Cleanup(func() { close(block) })
	srv := newGatewayServer(t, stub.srv.URL)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	type result struct {
		body string
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := postChat(ts.Client(), ts.URL, `{"model":"quick-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		res <- result{body: string(body)}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the streaming turn never started")
	}
	srv.BeginShutdown()
	if srv.WaitInflight(100 * time.Millisecond) {
		t.Fatal("the stream was expected to outlive a short grace")
	}
	srv.CancelInflight()
	select {
	case got := <-res:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if !strings.Contains(got.body, "server_restarting") || !strings.Contains(got.body, "[DONE]") {
			t.Fatalf("canceled stream did not end with an error frame: %s", got.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the canceled request did not return")
	}
}

// FlushState runs after the drain and writes the statistics the turn changed.
func TestFlushStateWritesUsageAfterDrain(t *testing.T) {
	stub := newGatewayStub(t)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "pong"}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 5, "output_tokens": 1}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "pong"}})
	}
	srv := newGatewayServer(t, stub.srv.URL)
	usagePath := filepath.Join(t.TempDir(), "usage.json")
	if _, err := srv.EnableUsageState(usagePath); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	resp, err := postChat(ts.Client(), ts.URL, `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	srv.BeginShutdown()
	if !srv.WaitInflight(5 * time.Second) {
		t.Fatal("the request did not finish")
	}
	if err := srv.FlushState(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(usagePath)
	if err != nil {
		t.Fatalf("usage state was not written: %v", err)
	}
	if len(data) == 0 || !strings.Contains(string(data), "requests") {
		t.Fatalf("usage state looks empty: %s", data)
	}
}

// postChat sends a chat request with the account key the stub server expects.
func postChat(client *http.Client, base, body string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-test")
	return client.Do(req)
}

// REVIEW: the signal path must turn new requests away while an admitted stream
// finishes. It did not call BeginShutdown, so a request that reached the
// process over a kept-alive connection during the grace was served and then
// killed by CancelInflight.
func TestReviewSignalDrainAdmitsNewRequests(t *testing.T) {
	stub := newGatewayStub(t)
	release := make(chan struct{})
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] == "long" {
			<-release
		}
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "ok"})
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 5, "output_tokens": 1})
		gatewayFrame(ws, "message_complete", map[string]any{"text": "ok"})
	}
	srv := newGatewayServer(t, stub.srv.URL)

	admitted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		admitted <- postJSONTo(t, srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"long"}]}`)
	}()
	for srv.WaitInflight(0) {
		time.Sleep(10 * time.Millisecond)
	}

	// What main does on a signal: new requests are turned away while the ones
	// already admitted may finish.
	srv.BeginShutdown()
	drained := make(chan bool, 1)
	go func() { drained <- srv.WaitInflight(3 * time.Second) }()
	during := postJSONTo(t, srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"new during drain"}]}`)
	if during.Code != http.StatusServiceUnavailable || !strings.Contains(during.Body.String(), "server_restarting") {
		t.Fatalf("a request sent during the signal drain got HTTP %d %s, want 503 server_restarting", during.Code, during.Body.String())
	}
	if got := during.Header().Get("Retry-After"); got == "" {
		t.Fatal("the draining 503 carries no Retry-After")
	}

	close(release)
	got := <-admitted
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"content":"ok"`) {
		t.Fatalf("the admitted stream did not finish during the drain: %d %s", got.Code, got.Body.String())
	}
	if !<-drained {
		t.Fatal("the drain did not end with the admitted stream")
	}
}
