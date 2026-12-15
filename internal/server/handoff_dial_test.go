package server

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"strings"
	"testing"
)

// Once the manager hands over, a request is turned away at its first
// account: the account is not at fault, so it is neither rotated away from
// nor sent a dial, and the client is told to retry on the successor.
func TestTurnAfterManagerHandoffIsTurnedAwayWithoutRotating(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	srv.manager.BeginHandoff(func(string, any) {})

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, route := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		w := postAPI(srv, route.path, route.body)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
			t.Fatalf("%s: %d retry=%q %s", route.path, w.Code, w.Header().Get("Retry-After"), w.Body.String())
		}
		if route.path == "/v1/chat/completions" && errorCode(w.Body.String()) != "server_restarting" {
			t.Fatalf("%s: code %q in %s", route.path, errorCode(w.Body.String()), w.Body.String())
		}
	}
	if strings.Contains(logged.String(), "rotating away") {
		t.Fatalf("a hand-over must not rotate accounts:\n%s", logged.String())
	}
	if got := strings.Count(logged.String(), "request turned away"); got != 2 {
		t.Fatalf("each request is turned away once, got %d:\n%s", got, logged.String())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 0 {
		t.Fatalf("no session may be dialed after the hand-over: %d dials", stub.dials)
	}
}
