package quick

import (
	"context"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"quick2api/internal/chat"
)

// Quick keeps sending status frames on an idle pooled session. With no turn to
// read them the queue fills; a reader blocked on a full queue stops reading
// the socket, no pong arrives, and the heartbeat closes the session as
// pong_timeout minutes before its idle TTL, so the next turn imports the whole
// history again. Status-only batches are dropped instead, and the session
// stays reusable.
func TestIdlePooledSessionSurvivesStatusFrames(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.heartbeat = 100 * time.Millisecond // the silent limit is 2*heartbeat + 1s

	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		switch payload["text"] {
		case "first":
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "message_id": "m1", "payload": map[string]any{"delta": "hi"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m1", "payload": map[string]any{"text": "hi"}})
			// The turn is over; the session idles while Quick's status
			// frames keep coming, for longer than the silent limit.
			deadline := time.Now().Add(2500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if emitInnerFrame(ws, map[string]any{"type": "keepalive", "payload": map[string]any{}}) != nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		case "second":
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m2", "payload": map[string]any{"role": "assistant"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m2", "payload": map[string]any{"text": "again"}})
		}
	}

	history := []chat.Message{userText("first")}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if err != nil {
		t.Fatalf("first turn failed to start: %v", err)
	}
	var reply *chat.Message
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("first turn failed: %+v", event)
		}
		if event.Kind == "complete" {
			reply = event.Reply
		}
	}
	if reply == nil || route.Path != "new" {
		t.Fatalf("first turn: reply %v on path %q, want a reply on a new session", reply, route.Path)
	}

	// Wait out the flood, then the session must still be pooled and open.
	time.Sleep(3 * time.Second)
	manager.sessionsMu.Lock()
	var pooled *conversation
	for _, entry := range manager.sessions {
		pooled = entry.conv
	}
	manager.sessionsMu.Unlock()
	if pooled == nil || pooled.closed.Load() {
		t.Fatalf("the idle session was closed while Quick kept sending status frames (pooled=%v)", pooled != nil)
	}
	if pooled.noiseDropped.Load() == 0 {
		t.Fatal("no status batch was dropped, so the queue was never at risk of blocking the reader")
	}

	history = append(history, *reply, userText("second"))
	events, route, err = manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if err != nil {
		t.Fatalf("second turn failed to start: %v", err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("second turn failed: %+v", event)
		}
	}
	if route.Path != "reuse" {
		t.Fatalf("second turn took path %q (%s), want reuse of the pooled session", route.Path, route.Reason)
	}
}

// A batch holding any frame beyond status noise is never dropped, whatever the
// queue depth: losing one would truncate a reply.
func TestAllIdleNoiseSpareRealFrames(t *testing.T) {
	noise := inbound{kind: "keepalive"}
	if !allIdleNoise([]inbound{noise, {kind: "runs_updated"}}) {
		t.Fatal("a batch of status frames must count as noise")
	}
	for _, kind := range []string{"text_delta", "tool_call", "message_complete", "permission_request", "error", "tree_delta"} {
		if allIdleNoise([]inbound{noise, {kind: kind}}) {
			t.Errorf("a batch with %s must not count as noise", kind)
		}
	}
}
