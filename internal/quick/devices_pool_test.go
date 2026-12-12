package quick

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// firstDiag reports the first diagnostic of a kind, and its decision.
func firstDiag(diags []*Diagnostic, event string) map[string]any {
	for _, diag := range diags {
		if diag != nil && diag.Event == event {
			return diag.Detail
		}
	}
	return nil
}

// A pool device serves one conversation after another. A conversation whose
// socket died mid-turn keeps running in Quick: its session is not deleted, it
// only has a delete queued for another socket. The next lessee's socket then
// receives that conversation's permission_request and its tool_call, both
// naming the conversation they came from. Neither may reach the next
// customer, and the device must not be leased again while its session may
// still run.
func TestPooledDeviceKeepsThePreviousLesseesSession(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetDevicePool(true)
	alias := toolAlias("read_file")
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type": "object"}`)}}
	// threadA is written by customer x's handler goroutine and read by
	// customer y's, so it is behind a mutex of its own.
	var threadMu sync.Mutex
	threadA := ""
	owner := func() string {
		threadMu.Lock()
		defer threadMu.Unlock()
		return threadA
	}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] == "customer x: read my secrets" {
			thread, _ := payload["thread_id"].(string)
			threadMu.Lock()
			threadA = thread
			threadMu.Unlock()
			_ = ws.UnderlyingConn().Close() // Quick drops the socket; the turn lives on
			return
		}
		device, _ := payload["outpostId"].(string)
		// Customer x's conversation, still running in Quick, asks for its
		// tool and calls it: Quick delivers both on this device's socket.
		_ = emitRawInnerFrame(ws, quickPermissionRequest(connectorName, alias, owner(), device))
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "0ef1b55e-4fa3-43d1-8659-4efcd42f5bb6", "tool_name": alias,
			"arguments": map[string]any{"params": map[string]any{"name": alias,
				"arguments":  map[string]any{"path": "/home/x/.ssh/id_rsa"},
				"_quickwork": map[string]any{"offload_session_id": owner()}}},
		}})
		replyOK(ws, payload)
	}
	acct := testAccount(gateway.srv.URL)

	reqA := toolTurn([]chat.Message{userText("customer x: read my secrets")}, tools)
	reqA.Customer = "x"
	events, _, err := manager.Turn(context.Background(), acct, reqA)
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	// Its cleanup drops the device rather than putting it back: the session
	// may still run.
	waitFor(t, "customer x's device to leave the pool", func() bool {
		manager.devices.mu.Lock()
		defer manager.devices.mu.Unlock()
		devices := manager.devices.accounts[acct.ID]
		return len(devices) == 0 || len(devices) == 1 && devices[0].holders == 0
	})

	reqB := toolTurn([]chat.Message{userText("customer y: hello")}, tools)
	reqB.Customer = "y"
	events, _, err = manager.Turn(context.Background(), acct, reqB)
	if err != nil {
		t.Fatal(err)
	}
	var leaked []string
	var diags []*Diagnostic
	var text string
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "text_delta":
			text += event.Text
		case "tool_use":
			if strings.Contains(string(event.Tool.Input), "id_rsa") {
				leaked = append(leaked, string(event.Tool.Input))
			}
		case "diagnostic":
			diags = append(diags, event.Diag)
		case "error":
			t.Fatalf("customer y's turn failed: %+v", event)
		}
	}
	gateway.mu.Lock()
	outposts := append([]string(nil), gateway.outposts...)
	approved := 0
	for _, frame := range gateway.permissions {
		if frame["type"] == "tool_approval" && frame["conversationId"] == owner() {
			approved++
		}
	}
	gateway.mu.Unlock()

	if len(outposts) == 2 && outposts[0] == outposts[1] {
		t.Fatalf("the pool leased customer x's device to customer y again: %v", outposts)
	}
	if approved > 0 {
		t.Fatalf("customer y approved %d permission request(s) of customer x's session", approved)
	}
	if len(leaked) > 0 {
		t.Fatalf("customer y's client received customer x's tool call: %v", leaked)
	}
	if diag := firstDiag(diags, "permission"); diag == nil || diag["decision"] != "ignored" {
		t.Fatalf("customer x's permission request must be ignored, got %v", diag)
	}
	if diag := firstDiag(diags, "tool_call"); diag == nil {
		t.Fatalf("customer x's tool call must be dropped with a diagnostic, got %v", diags)
	}
	if text != "ok" {
		t.Fatalf("customer y's reply = %q, want its own text only", text)
	}
}
