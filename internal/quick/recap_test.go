package quick

import (
	"context"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// recapTurn runs a recap request and returns its route and reply text.
func recapRequest(t *testing.T, manager *Manager, gatewayURL string, messages ...chat.Message) (Route, string) {
	t.Helper()
	req := toolTurn(messages, nil)
	req.Recap = true
	events, route, err := manager.Turn(context.Background(), testAccount(gatewayURL), req)
	if err != nil {
		t.Fatalf("recap failed: %v (route %+v)", err, route)
	}
	var text string
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "error":
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	return route, text
}

// A recap request is answered by Quick's recap of the session that holds the
// history, not by a turn: nothing lands on the session, so the user's next
// turn reuses it directly.
func TestRecapAnswersFromPooledSession(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)

	route, text := recapRequest(t, manager, gateway.srv.URL, append(append([]chat.Message{}, history...), userText("recap please"))...)
	if route.Path != "recap" || route.Reason != "hit" || text != "recap text" {
		t.Fatalf("expected Quick's recap from the pooled session, got %+v %q", route, text)
	}
	gateway.mu.Lock()
	recap, sent := gateway.recaps[0], len(gateway.userMessages)
	gateway.mu.Unlock()
	if recap["session_id"] != thread || sent != 2 {
		t.Fatalf("the recap must ask about the session and send no turn: recap=%+v user_messages=%d", recap, sent)
	}
	if next := routedTurn(t, manager, gateway.srv.URL, append(append([]chat.Message{}, history...), userText("three"))...); next.Path != "reuse" {
		t.Fatalf("the next turn reuses the untouched session, got %+v", next)
	}
}

// Without a session holding the history, the history is imported and Quick
// recaps the new session; the next turn then reuses it.
func TestRecapImportsWithoutSession(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	ok := assistantText("ok")
	history := []chat.Message{userText("one"), ok, userText("two"), ok}

	route, text := recapRequest(t, manager, gateway.srv.URL, append(append([]chat.Message{}, history...), userText("recap please"))...)
	if route.Path != "recap" || route.Imported != 4 || text != "recap text" {
		t.Fatalf("expected a recap of an imported session, got %+v %q", route, text)
	}
	if next := routedTurn(t, manager, gateway.srv.URL, append(append([]chat.Message{}, history...), userText("three"))...); next.Path != "reuse" {
		t.Fatalf("the next turn reuses the recapped session, got %+v", next)
	}
	gateway.mu.Lock()
	sent := len(gateway.userMessages)
	gateway.mu.Unlock()
	if sent != 1 {
		t.Fatalf("only the real turn is sent, got %d user messages", sent)
	}
}

// A recap Quick cannot produce falls back to running the request as a turn
// on the same session.
func TestRecapFailureRunsTurn(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	gateway.onRecap = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "recap_result", "payload": map[string]any{
			"error_code": "generation_failed", "request_id": payload["request_id"], "session_id": payload["session_id"],
		}})
	}
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)

	route, text := recapRequest(t, manager, gateway.srv.URL, append(append([]chat.Message{}, history...), userText("recap please"))...)
	if route.Path != "recap" || text != "ok" {
		t.Fatalf("expected the turn's reply after a failed recap, got %+v %q", route, text)
	}
	gateway.mu.Lock()
	last := gateway.userMessages[len(gateway.userMessages)-1]
	gateway.mu.Unlock()
	if last["text"] != "recap please" || last["thread_id"] != thread {
		t.Fatalf("the request runs as a turn on the session: %+v", last)
	}
}
