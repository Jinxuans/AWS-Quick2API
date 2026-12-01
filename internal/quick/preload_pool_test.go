package quick

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// Once the preload check stands down (preloadGiveUp misses in a row, as with a
// Quick that stopped sending the confirmation), a first turn it lets through
// without confirmed tools must not be pooled: reusing it would answer every
// later turn without the client tools.
func TestUnconfirmedToolSessionIsNotReused(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	var unconfirmed atomic.Bool
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if !unconfirmed.Load() {
			_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "quick2api", "success": true}})
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	tools := []chat.Tool{{Name: "read_file"}}
	run := func(messages ...chat.Message) (Route, string) {
		t.Helper()
		events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(messages, tools))
		if err != nil {
			t.Fatal(err)
		}
		code := ""
		for _, event := range collectEvents(t, events) {
			if event.Kind == "error" {
				code = event.ErrorCode
			}
		}
		return route, code
	}

	if _, code := run(userText("seen")); code != "" {
		t.Fatalf("a confirmed preload must succeed: %s", code)
	}
	unconfirmed.Store(true)
	for i := range preloadGiveUp {
		if _, code := run(userText("miss")); code != "skill_preload_missing" {
			t.Fatalf("miss %d = %q, want skill_preload_missing", i+1, code)
		}
	}
	if _, code := run(userText("miss")); code != "" {
		t.Fatalf("after %d misses in a row the check stands down: %s", preloadGiveUp, code)
	}
	if route, _ := run(userText("miss"), assistantText("ok"), userText("next")); route.Path == "reuse" {
		t.Fatalf("a session without a confirmed preload was reused: %+v", route)
	}
}
