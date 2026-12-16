package server

import (
	"bytes"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
)

// A request that reaches this process after it handed over (on a connection
// accepted before its listeners closed) is served, not turned away: it dials
// its own session, the successor hears of the connection, and the response
// closes the connection so the client's next request goes to the successor.
func TestRequestAfterHandoffIsServedAndClosesItsConnection(t *testing.T) {
	stub := newGatewayStub(t)
	stub.onUser = quickReportsItsOwnPrompt
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	var mu sync.Mutex
	kinds := map[string]int{}
	send := func(kind string, _ any) {
		mu.Lock()
		kinds[kind]++
		mu.Unlock()
	}
	if err := srv.BeginHandoff(send); err != nil {
		t.Fatal(err)
	}
	srv.manager.BeginHandoff(send)

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, route := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		w := postAPI(srv, route.path, route.body)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ok") {
			t.Fatalf("%s after the handoff: %d %s", route.path, w.Code, w.Body.String())
		}
		if w.Header().Get("Connection") != "close" {
			t.Fatalf("%s: Connection %q, want close so the next request reaches the successor", route.path, w.Header().Get("Connection"))
		}
	}
	if strings.Contains(logged.String(), "rotating away") {
		t.Fatalf("the requests rotated accounts:\n%s", logged.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if kinds["quick.acquire"] != 2 {
		t.Fatalf("connections reported opened = %d, want one per request: %v", kinds["quick.acquire"], kinds)
	}
	if kinds[requestTailKind] < 2 {
		t.Fatalf("the requests' books did not go to the successor: %v", kinds)
	}
}
