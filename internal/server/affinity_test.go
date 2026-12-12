package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
)

// With prompt affinity on, new conversations of one system prompt stay on the
// account that served it, whose prompt cache holds it; when that account
// cools down, the next one goes elsewhere.
func TestPromptAffinityKeepsNewConversationsOnOneAccount(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
	srv.manager.SetPromptAffinity(time.Minute)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	ask := func(i int) string {
		t.Helper()
		w := postAPI(srv, "/v1/chat/completions", fmt.Sprintf(`{"model":"quick-opus-5.5","messages":[
			{"role":"system","content":"You are terse."},{"role":"user","content":"question %d"}]}`, i))
		if w.Code != http.StatusOK {
			t.Fatalf("conversation %d: %d %s", i, w.Code, w.Body.String())
		}
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return strings.TrimPrefix(stub.tokens[len(stub.tokens)-1], "token-")
	}
	first := ask(0)
	for i := 1; i < 8; i++ {
		if got := ask(i); got != first {
			t.Fatalf("conversation %d went to %s, want %s, which served the prompt", i, got, first)
		}
	}
	srv.store.MarkCooldownWithKind(first, auth.CooldownRateLimited, time.Minute, "throttled")
	if got := ask(8); got == first {
		t.Fatalf("a cooling account must not get the conversation")
	}
}
