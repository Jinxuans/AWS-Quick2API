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
)

// A client that leaves while a session is being set up is not an account
// failure: the request ends as client_gone instead of cycling through every
// account and ending as an upstream error.
func TestClientLeavingDuringSetupEndsAsClientGone(t *testing.T) {
	stub := newGatewayStub(t)
	stub.userInfoDelay = 2 * time.Second
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hello"}]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer sk-test")
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ServeHTTP(httptest.NewRecorder(), req)
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the request outlived its client")
	}

	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 1 || recent[0].Status != "client_gone" || recent[0].HTTPStatus != 499 {
		t.Fatalf("a departed client must be recorded as client_gone, got %+v", recent)
	}
}

// With every connection of every account in use, a new request waits for one
// to free up without dialing the saturated accounts, and still succeeds.
func TestSaturatedPoolQueuesWithoutDialing(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	srv.manager.SetMaxConnectionsPerAccount(1)
	busy, release := make(chan struct{}, 2), make(chan struct{})
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if text, _ := payload["text"].(string); strings.Contains(text, "slow") {
			busy <- struct{}{}
			<-release
		}
		complete(ws, "ok")
	}

	results := make(chan *httptest.ResponseRecorder, 3)
	for _, text := range []string{"slow one", "slow two"} {
		go func() {
			results <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"`+text+`"}]}`)
		}()
	}
	for range 2 {
		select {
		case <-busy:
		case <-time.After(5 * time.Second):
			t.Fatal("both accounts must be busy before the queued request starts")
		}
	}
	stub.mu.Lock()
	before := stub.userInfoCalls
	stub.mu.Unlock()

	go func() {
		results <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"quick"}]}`)
	}()
	select {
	case early := <-results:
		t.Fatalf("the queued request must wait for a connection, got %d %s", early.Code, early.Body.String())
	case <-time.After(500 * time.Millisecond):
	}
	stub.mu.Lock()
	during := stub.userInfoCalls
	stub.mu.Unlock()
	if during != before {
		t.Fatalf("waiting for a connection must not dial saturated accounts: %d user-info calls while queued", during-before)
	}

	close(release)
	for range 3 {
		select {
		case response := <-results:
			if response.Code != http.StatusOK {
				t.Fatalf("every request must succeed: %d %s", response.Code, response.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request never finished")
		}
	}
}

// REVIEW: a streaming client that has the whole reply and closes the
// connection before Quick's turn_usage frame is charged nothing: neither its
// input nor the output it received.
func TestReviewStreamingClientThatLeavesIsChargedNothing(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	answer := strings.Repeat("Here is the whole answer you asked for. ", 200)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": answer})
		time.Sleep(300 * time.Millisecond)
		leave() // the client read everything it wanted
		time.Sleep(300 * time.Millisecond)
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 4000, "output_tokens": 2000, "cost_usd": 0.05})
		gatewayFrame(ws, "message_complete", map[string]any{"text": answer})
	}
	body := `{"model":"quick-opus-5.5","max_tokens":4096,"stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("long prompt ", 500) + `"}]}`
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, request)
	received := strings.Count(recorder.Body.String(), "whole answer")
	_, usage := srv.keys.Lookup("sk-test")
	status := ""
	if recent := srv.metrics.Snapshot().Recent; len(recent) > 0 {
		status = recent[len(recent)-1].Status + " " + strconv.Itoa(recent[len(recent)-1].HTTPStatus)
	}
	t.Logf("client received %d copies of the sentence (%d bytes of answer); key charged %d tokens, %d requests; recorded as %q", received, len(answer), usage.Tokens, usage.Requests, status)
	if received > 0 && usage.Tokens == 0 {
		t.Fatalf("the client received %d bytes of reply and the key was charged 0 tokens", len(answer))
	}
	if received > 0 && !strings.HasPrefix(status, "client_gone 499") {
		t.Fatalf("a request the client cancelled was recorded as %q, want client_gone 499", status)
	}
}
