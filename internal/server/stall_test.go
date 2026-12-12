package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// A reply that stalls before any output is stopped in Quick and moves to
// another account while the request has at least minStallRetry left;
// otherwise, and with no other account, it stays a 504.
func TestStallBeforeOutputRetriedOnAnotherAccount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		accounts   []string
		timeoutSec int
		retried    bool
	}{
		{"another account", []string{"a1", "a2"}, 600, true},
		{"one account", []string{"a1"}, 600, false},
		{"under a minute left", []string{"a1", "a2"}, 30, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, tc.accounts...)
			srv.requestTimeout = time.Duration(tc.timeoutSec) * time.Second
			srv.manager.SetStreamIdleTimeout(300 * time.Millisecond)
			var users atomic.Int32
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				if users.Add(1) > 1 {
					complete(ws, "done")
				}
				// The first reply never comes.
			}
			response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
			body := response.Body.String()
			deadline := time.Now().Add(3 * time.Second)
			for {
				stub.mu.Lock()
				stops := stub.stops
				stub.mu.Unlock()
				if stops > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the stalled turn was not stopped in Quick")
				}
				time.Sleep(10 * time.Millisecond)
			}
			stub.mu.Lock()
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			if !tc.retried {
				if response.Code != http.StatusGatewayTimeout || !strings.Contains(body, "stream_idle_timeout") || len(tokens) != 1 {
					t.Fatalf("the stall must stay a 504 without a retry: %d dials=%v %s", response.Code, tokens, body)
				}
				return
			}
			if response.Code != http.StatusOK || !strings.Contains(body, "done") || strings.Contains(body, "stream_idle_timeout") {
				t.Fatalf("the retry's reply must be all the client sees: %d %s", response.Code, body)
			}
			if len(tokens) != 2 || tokens[0] == tokens[1] {
				t.Fatalf("the retry must run on another account, dials=%v", tokens)
			}
		})
	}
}
