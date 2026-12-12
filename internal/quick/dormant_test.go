package quick

import (
	"context"
	"slices"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

func replyOK(ws *websocket.Conn, payload map[string]any) {
	_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
}

// routedTurn runs one turn and returns its route; the turn must succeed.
func routedTurn(t *testing.T, manager *Manager, gatewayURL string, messages ...chat.Message) Route {
	t.Helper()
	events, route, err := manager.Turn(context.Background(), testAccount(gatewayURL), toolTurn(messages, nil))
	if err != nil {
		t.Fatalf("turn failed: %v (route %+v)", err, route)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	return route
}

// twoTurnConversation leaves a pooled, resumable conversation behind and
// returns its history and thread.
func twoTurnConversation(t *testing.T, manager *Manager, gatewayURL string) ([]chat.Message, string) {
	t.Helper()
	ok := assistantText("ok")
	first := routedTurn(t, manager, gatewayURL, userText("one"))
	routedTurn(t, manager, gatewayURL, userText("one"), ok, userText("two"))
	return []chat.Message{userText("one"), ok, userText("two"), ok}, first.Thread
}

func (g *mockGateway) dropSocket(t *testing.T, outpost string) {
	t.Helper()
	g.mu.Lock()
	ws := g.sockets[outpost]
	g.mu.Unlock()
	if ws == nil {
		t.Fatalf("no socket for outpost %s", outpost)
	}
	_ = ws.Close()
}

// Quick dropping an idle pooled socket (instance drain) must not cost the
// conversation a history import: the next turn reattaches a new socket to the
// same cloud session and device and sends only the new turn.
func TestDroppedIdleSessionReattaches(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)

	gateway.mu.Lock()
	outpost := gateway.outposts[0]
	imports, users := len(gateway.imports), len(gateway.userMessages)
	gateway.mu.Unlock()
	gateway.dropSocket(t, outpost)
	waitFor(t, "the dropped session to go dormant", func() bool {
		return manager.DormantSessions() == 1 && manager.ActiveConnections() == 0
	})

	route := routedTurn(t, manager, gateway.srv.URL, append(history, userText("three"))...)
	if route.Path != "reattach" || route.Reason != "dormant" || route.Thread != thread {
		t.Fatalf("route = %+v, want a reattach to thread %s", route, thread)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if last := gateway.outposts[len(gateway.outposts)-1]; last != outpost {
		t.Fatalf("reattach dialed outpost %s, want the session's own %s (the id is part of the cached prompt)", last, outpost)
	}
	if !slices.Contains(gateway.attached, thread) {
		t.Fatalf("the new socket never attached to %s: %v", thread, gateway.attached)
	}
	if len(gateway.imports) != imports {
		t.Fatalf("a reattach must not import history: %d new store calls", len(gateway.imports)-imports)
	}
	if sent := gateway.userMessages[users:]; len(sent) != 1 || sent[0]["text"] != "three" {
		t.Fatalf("only the new turn should be sent, got %v", sent)
	}
	if slices.Contains(gateway.deletes, thread) {
		t.Fatalf("the dormant session %s was deleted", thread)
	}
}

// Quick's session_connect silently creates an empty session for a thread it no
// longer holds, so a reattach must verify the session first and import the
// history when it is gone.
func TestReattachFallsBackToImportWhenSessionIsGone(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)

	if !manager.retireIdle("a1", "capacity") {
		t.Fatal("the idle conversation should be retired")
	}
	waitFor(t, "the retired socket to close", func() bool { return manager.ActiveConnections() == 0 })
	gateway.mu.Lock()
	delete(gateway.sessions, thread)
	attachedBefore := len(gateway.attached)
	gateway.mu.Unlock()

	route := routedTurn(t, manager, gateway.srv.URL, append(history, userText("three"))...)
	if route.Path != "import" || route.Reason != "reattach_failed" || route.Imported != len(history) || route.Thread == thread {
		t.Fatalf("route = %+v, want an import of %d messages into a new thread", route, len(history))
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if slices.Contains(gateway.attached[attachedBefore:], thread) {
		t.Fatalf("a socket attached to the missing session %s, recreating it empty", thread)
	}
}

// A full account must never retire a session waiting for tool results: Quick
// cannot route those results through another socket. The new conversation
// fails fast instead of dialing past the limit.
func TestFullAccountKeepsPendingToolSession(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(1)
	gateway.onUserMessage = replyOK

	pending, err := manager.dialConversation(context.Background(), testAccount(gateway.srv.URL), TurnRequest{}, dialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pending.pending = []string{"call-1"}
	pending.publishSession("pending-key", &toolWait{calls: "calls", asked: 1}, false)

	_, _, err = manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("new")}, nil))
	if !IsConnectionLimit(err) {
		t.Fatalf("err = %v, want a connection limit", err)
	}
	gateway.mu.Lock()
	dials := gateway.dials
	gateway.mu.Unlock()
	if dials != 1 || pending.closed.Load() || manager.Sessions() != 1 {
		t.Fatalf("the pending session must stay pooled and nothing else dialed: dials=%d closed=%v sessions=%d", dials, pending.closed.Load(), manager.Sessions())
	}
}

// When Quick refuses a connection because other clients hold the rest, the
// account is capped at the sockets the gateway holds and an idle session is
// retired, dormant, to make room; that session later reattaches.
func TestQuickConnectionLimitRetiresIdleSession(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)

	gateway.mu.Lock()
	gateway.rejectDials = 1
	gateway.mu.Unlock()
	if route := routedTurn(t, manager, gateway.srv.URL, userText("other")); route.Path != "new" {
		t.Fatalf("route = %+v, want the new conversation to start after one refusal", route)
	}
	if manager.DormantSessions() != 1 {
		t.Fatalf("the idle conversation should have gone dormant for the slot, dormant=%d", manager.DormantSessions())
	}
	route := routedTurn(t, manager, gateway.srv.URL, append(history, userText("three"))...)
	if route.Path != "reattach" || route.Thread != thread {
		t.Fatalf("route = %+v, want the dormant conversation to reattach", route)
	}
}

// Under slot pressure a one-shot session (one turn, no tools) is retired
// before a real conversation, and it is closed with a close frame and deleted
// rather than kept dormant.
func TestHeadroomRetiresOneShotSessionFirst(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(2)
	gateway.onUserMessage = replyOK
	history, _ := twoTurnConversation(t, manager, gateway.srv.URL)

	oneShot := routedTurn(t, manager, gateway.srv.URL, userText("title please"))
	waitFor(t, "the one-shot session to close", func() bool { return manager.ActiveConnections() == 1 })
	gateway.mu.Lock()
	deleted, closeFrames := slices.Contains(gateway.deletes, oneShot.Thread), gateway.closeFrames
	gateway.mu.Unlock()
	if !deleted || manager.DormantSessions() != 0 {
		t.Fatalf("the one-shot session must be deleted, not kept: deleted=%v dormant=%d", deleted, manager.DormantSessions())
	}
	if closeFrames == 0 {
		t.Fatal("the socket closed without a WebSocket close frame")
	}
	if route := routedTurn(t, manager, gateway.srv.URL, append(history, userText("three"))...); route.Path != "reuse" {
		t.Fatalf("route = %+v, the conversation should still be hot", route)
	}
}

// A socket that dies under a turn cannot send its own session_delete; the
// delete goes out over another socket of the account instead of leaving an
// orphan session in the user's Quick history.
func TestDeleteForDeadSocketGoesOutOnAnotherSocket(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] == "die" {
			_ = ws.Close()
			return
		}
		replyOK(ws, payload)
	}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("die")}, nil))
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	for _, event := range collectEvents(t, events) {
		failed = failed || event.Kind == "error"
	}
	if !failed {
		t.Fatal("the turn on a dropped socket should fail")
	}
	routedTurn(t, manager, gateway.srv.URL, userText("alive"))
	manager.flushDeletes(context.Background(), -1)
	waitFor(t, "the dead session's delete", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return slices.Contains(gateway.deletes, route.Thread)
	})
}

// Without a session state file nothing can be resumed after a restart;
// shutdown deletes dormant sessions even when no pooled socket is left to
// carry the delete.
func TestShutdownDeletesDormantSessions(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	_, thread := twoTurnConversation(t, manager, gateway.srv.URL)
	if !manager.retireIdle("a1", "capacity") {
		t.Fatal("the idle conversation should be retired")
	}
	waitFor(t, "the retired socket to close", func() bool { return manager.ActiveConnections() == 0 })

	manager.Close()
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if !slices.Contains(gateway.deletes, thread) {
		t.Fatalf("shutdown left dormant session %s behind; deletes=%v", thread, gateway.deletes)
	}
}
