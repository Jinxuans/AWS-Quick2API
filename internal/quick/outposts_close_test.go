package quick

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// Quick creates a device record when a toolless conversation connects, even
// though the gateway never calls putOutpost for it. Closing the conversation
// must remove that record too.
func TestToollessConversationRemovesItsDeviceOnClose(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK

	routedTurn(t, manager, gateway.srv.URL, userText("hello"))

	gateway.mu.Lock()
	if len(gateway.puts) != 0 {
		gateway.mu.Unlock()
		t.Fatalf("a toolless conversation called putOutpost %d times, want none", len(gateway.puts))
	}
	if len(gateway.outposts) == 0 {
		gateway.mu.Unlock()
		t.Fatal("the conversation dialed without an outpost id")
	}
	outpost := gateway.outposts[len(gateway.outposts)-1]
	// The mock gateway does not create the record on connect like Quick
	// does, so put the empty record the connection leaves behind there.
	gateway.devices = append(gateway.devices, map[string]any{
		"id": outpost, "name": outpost, "status": "ONLINE",
	})
	gateway.mu.Unlock()

	manager.Close()
	waitFor(t, "the toolless conversation's device removal", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return slices.Contains(gateway.removedDevices, outpost)
	})
}

// A connected conversation that fails to register its tools also removes the
// device record Quick created when the socket came up.
func TestRegisterFailureRemovesConnectedDevice(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.mu.Lock()
	gateway.putStatus = 400
	gateway.mu.Unlock()

	tools := []chat.Tool{{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{}}`)}}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hi")}, tools))
	if err == nil {
		for range events {
		}
		t.Fatal("turn started although putOutpost failed")
	}
	waitFor(t, "the connected device removal", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return gateway.unregisters == 1
	})
}

// unregisterOutpost answering 404 means the record is already gone; the
// gateway treats it as success instead of retrying and logging a failure.
func TestUnregisterOutpostNotFoundIsSuccess(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": preloadedSkills[0], "success": true}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}

	tools := []chat.Tool{{Name: "read_file", Description: "Read a file", Schema: json.RawMessage(`{"type":"object","properties":{}}`)}}
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hi")}, tools))
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("unexpected error event: %+v", event)
		}
	}
	gateway.mu.Lock()
	gateway.unregisterStatus = 404
	gateway.mu.Unlock()

	manager.Close()
	waitFor(t, "the first device removal", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return gateway.unregisters == 1
	})
	time.Sleep(unregisterRetryDelay + 100*time.Millisecond)
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.unregisters != 1 {
		t.Fatalf("unregisterOutpost called %d times after a 404, want once (no retry)", gateway.unregisters)
	}
}
