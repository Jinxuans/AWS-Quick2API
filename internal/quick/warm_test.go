package quick

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"quick2api/internal/chat"
)

func warmReply(ws *websocket.Conn, text string) {
	_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
	_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "message_id": "m1", "payload": map[string]any{"delta": text}})
	_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "message_id": "m1", "payload": map[string]any{"text": text}})
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spareOf returns the account's spare conversation, nil when there is none.
func spareOf(m *Manager, id string) *conversation {
	m.warm.mu.Lock()
	defer m.warm.mu.Unlock()
	if s := m.warm.spares[id]; s != nil {
		return s.conv
	}
	return nil
}

func dialCount(g *mockGateway) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials
}

// runWarmTurn runs one turn and returns its route and events, failing on an
// error event.
func runWarmTurn(t *testing.T, m *Manager, url string, req TurnRequest) (Route, []StreamEvent) {
	t.Helper()
	events, route, err := m.Turn(context.Background(), testAccount(url), req)
	if err != nil {
		t.Fatalf("turn failed to start: %v", err)
	}
	collected := collectEvents(t, events)
	for _, event := range collected {
		if event.Kind == "error" {
			t.Fatalf("turn failed: %+v", event)
		}
	}
	return route, collected
}

func newWarmSetup(t *testing.T) (*mockGateway, *Manager) {
	t.Helper()
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetWarmSpare(time.Minute)
	return gateway, manager
}

// The first conversation of an account dials; it leaves a spare socket behind,
// and the next new conversation runs on that socket instead of dialing.
func TestWarmSpareServesTheNextNewConversation(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	var mu sync.Mutex
	var messageOutposts []string
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		mu.Lock()
		messageOutposts = append(messageOutposts, payload["outpostId"].(string))
		mu.Unlock()
		warmReply(ws, "ok")
	}

	route, _ := runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	if route.Path != "new" || strings.Contains(route.Detail, "warm_spare") {
		t.Fatalf("first turn: path %q detail %q, want a cold new conversation", route.Path, route.Detail)
	}
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")

	route, _ = runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("second")}, nil))
	if route.Path != "new" || !strings.Contains(route.Detail, "warm_spare") {
		t.Fatalf("second turn: path %q detail %q, want the spare to serve it", route.Path, route.Detail)
	}
	mu.Lock()
	got := messageOutposts[len(messageOutposts)-1]
	mu.Unlock()
	if got != spare.outpost {
		t.Fatalf("second turn's message went out on device %s, want the spare's %s", got, spare.outpost)
	}
	if route.Thread != spare.thread {
		t.Fatalf("second turn's thread %s is not the spare's %s", route.Thread, spare.thread)
	}

	// The spare is replaced for the conversation after that.
	waitUntil(t, "a replacement spare", func() bool {
		s := spareOf(manager, "a1")
		return s != nil && s != spare
	})
}

// A conversation with client tools registers them on the spare's device at
// the time it takes the spare, and the tool call comes back through it.
func TestWarmSpareRegistersToolsWhenTaken(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	alias := toolAlias("read_file")
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "please read a.go" {
			warmReply(ws, "ok")
			return
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "tc1", "tool_name": alias,
			"arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
		}})
	}

	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")
	gateway.mu.Lock()
	putsBefore := len(gateway.puts)
	gateway.mu.Unlock()
	if putsBefore != 0 {
		t.Fatalf("a toolless conversation and its spare registered %d devices, want none", putsBefore)
	}

	tools := []chat.Tool{{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	route, events := runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("please read a.go")}, tools))
	if !strings.Contains(route.Detail, "warm_spare") {
		t.Fatalf("detail %q, want the spare to serve the tool turn", route.Detail)
	}
	called := false
	for _, event := range events {
		if event.Kind == "tool_use" && event.Tool != nil && event.Tool.Name == "read_file" {
			called = true
		}
	}
	if !called {
		t.Fatalf("no read_file call came back through the spare: %+v", events)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.puts) != 1 || gateway.puts[0]["outpostId"] != spare.outpost {
		t.Fatalf("registrations %v, want one on the spare's device %s", gateway.puts, spare.outpost)
	}
}

// A spare whose socket died is not used: the conversation dials as usual.
func TestWarmSpareThatDiedFallsBackToADial(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")

	gateway.mu.Lock()
	_ = gateway.sockets[spare.outpost].Close()
	gateway.mu.Unlock()
	waitUntil(t, "the spare to notice", func() bool { return spare.closed.Load() })

	route, _ := runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("second")}, nil))
	if route.Path != "new" || strings.Contains(route.Detail, "warm_spare") || route.Thread == spare.thread {
		t.Fatalf("route %+v, want a fresh dial, not the dead spare", route)
	}
}

// A spare dialed for one surface does not serve a request for another.
func TestWarmSpareIsNotUsedForAnotherSurface(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")

	other := toolTurn([]chat.Message{userText("second")}, nil)
	other.SurfaceType = "QUICK_WORK_DESKTOP_MAC"
	route, _ := runWarmTurn(t, manager, gateway.srv.URL, other)
	if strings.Contains(route.Detail, "warm_spare") || route.Thread == spare.thread {
		t.Fatalf("route %+v, want a dial for the other surface", route)
	}
	if !spare.closed.Load() {
		t.Fatal("the spare that did not fit must be closed, not kept holding a connection")
	}
}

// A frame other than status noise on a spare (here an error) makes it unfit.
func TestWarmSpareWithAStrayFrameIsNotUsed(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")

	gateway.mu.Lock()
	ws := gateway.sockets[spare.outpost]
	gateway.mu.Unlock()
	_ = emitInnerFrame(ws, map[string]any{"type": "keepalive", "payload": map[string]any{}})
	_ = emitInnerFrame(ws, map[string]any{"type": "turn_failed", "payload": map[string]any{"message": "boom"}})
	waitUntil(t, "the frames to arrive", func() bool { return len(spare.batches) >= 2 })

	route, _ := runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("second")}, nil))
	if strings.Contains(route.Detail, "warm_spare") || route.Thread == spare.thread {
		t.Fatalf("route %+v, want a dial instead of the spare that saw a stray frame", route)
	}
}

// With the pool off nothing is dialed ahead.
func TestWarmSpareOffDialsNothingAhead(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	manager.SetWarmSpare(0)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	time.Sleep(300 * time.Millisecond)
	if n := dialCount(gateway); n != 1 || spareOf(manager, "a1") != nil {
		t.Fatalf("dials %d, spare %v: with the pool off the account dials once and keeps no spare", n, spareOf(manager, "a1") != nil)
	}
}

// An unused spare is closed after its time, and switching the pool off closes
// the ones held.
func TestWarmSpareExpiresAndCanBeSwitchedOff(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	manager.SetWarmSpare(150 * time.Millisecond)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")
	time.Sleep(250 * time.Millisecond)
	manager.expireSpares()
	if !spare.closed.Load() || spareOf(manager, "a1") != nil {
		t.Fatal("an unused spare must be closed once its time is up")
	}

	manager.SetWarmSpare(time.Minute)
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("again")}, nil))
	waitUntil(t, "a new spare", func() bool { return spareOf(manager, "a1") != nil })
	held := spareOf(manager, "a1")
	manager.SetWarmSpare(0)
	if !held.closed.Load() || spareOf(manager, "a1") != nil {
		t.Fatal("switching the pool off must close the spares held")
	}
}

// The spare is the account's free connection: it counts as free, and a dial
// that finds the account full takes the spare's place before it retires a
// pooled session.
func TestWarmSpareGivesWayBeforeAPooledSession(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	manager.SetMaxConnectionsPerAccount(2)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")

	if free, capacity := manager.ConnectionLoad("a1"); free != 1 || capacity != 2 {
		t.Fatalf("free %d of %d: one pooled session and a spare must leave the spare's connection free", free, capacity)
	}
	manager.sessionsMu.Lock()
	pooled := len(manager.sessions)
	manager.sessionsMu.Unlock()
	if pooled != 1 {
		t.Fatalf("%d pooled sessions, want 1", pooled)
	}

	slot, err := manager.reserveSlot(context.Background(), "a1", true, nil)
	if err != nil {
		t.Fatalf("a dial on a full account failed: %v", err)
	}
	defer slot.release()
	if !spare.closed.Load() {
		t.Fatal("the spare must be released for the dial")
	}
	manager.sessionsMu.Lock()
	left := len(manager.sessions)
	manager.sessionsMu.Unlock()
	if left != 1 {
		t.Fatalf("%d pooled sessions after the dial, want the pooled session kept", left)
	}
}

// Invalidating an account (a refused token, a changed proxy) closes its spare.
func TestWarmSpareIsClosedWhenTheAccountIsInvalidated(t *testing.T) {
	gateway, manager := newWarmSetup(t)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	runWarmTurn(t, manager, gateway.srv.URL, toolTurn([]chat.Message{userText("first")}, nil))
	waitUntil(t, "the spare", func() bool { return spareOf(manager, "a1") != nil })
	spare := spareOf(manager, "a1")
	manager.InvalidateConn("a1")
	if !spare.closed.Load() || spareOf(manager, "a1") != nil {
		t.Fatal("InvalidateConn must close the account's spare")
	}
}

// The spare never starves a request: while every connection of the account is
// taken by real work no spare is dialed, and a refill starts once one frees.
func TestWarmSpareWaitsForAFreeConnection(t *testing.T) {
	_, manager := newWarmSetup(t)
	manager.SetMaxConnectionsPerAccount(1)
	busy, err := manager.reserveSlot(context.Background(), "a1", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if manager.waitFreeSlot(context.Background(), "a1", 100*time.Millisecond) {
		t.Fatal("a refill must not go ahead while real work holds the account's only connection")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		busy.release()
	}()
	if !manager.waitFreeSlot(context.Background(), "a1", 2*time.Second) {
		t.Fatal("the refill must proceed once a connection frees")
	}
}
