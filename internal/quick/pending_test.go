package quick

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// pendingCall is the UUID Quick gives the call pendingGateway makes.
const pendingCall = "0ef1b55e-4fa3-43d1-8659-4efcd42f5bb6"

// pendingGateway answers a user message with text and a read_file call, the
// call's result with "Done.", and a continuation after an import with
// "Imported.".
func pendingGateway(t *testing.T) (*mockGateway, *Manager, []chat.Tool) {
	t.Helper()
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "please read a.go" {
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Imported."}})
			return
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Reading it."}})
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": pendingCall, "tool_name": toolAlias("read_file"),
			"arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
		}})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Done."}})
	}
	return gateway, manager, []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
}

// answered is a conversation in which the assistant said text, called
// read_file with id and got its result.
func answered(text, id string) []chat.Message {
	return []chat.Message{
		userText("please read a.go"),
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "text", Text: text},
			{Type: "tool_use", ID: id, Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)},
		}},
		{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: id, Content: []chat.Block{{Type: "text", Text: "package main"}}}}},
	}
}

// pendingTurn runs a turn and returns its route and reply text.
func pendingTurn(t *testing.T, manager *Manager, gateway *mockGateway, req TurnRequest) (Route, string) {
	t.Helper()
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
	if err != nil {
		t.Fatalf("turn failed: %v (route %+v)", err, route)
	}
	var text strings.Builder
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "text_delta":
			text.WriteString(event.Text)
		case "error":
			t.Fatalf("unexpected error: %+v", event)
		}
	}
	return route, text.String()
}

// A client that sends the results of the calls a session waits for, with a
// history that no longer hashes as the session's (here its copy of the
// reply's text changed, and the id came back with a prefix and without its
// hyphens), goes on in that session instead of importing it. From then on
// the session is keyed by the client's history: the next turn finds it
// normally, and an edit of that turn's message branches it.
func TestPendingToolIDsFindTheSessionWhenHistoryDiffers(t *testing.T) {
	gateway, manager, tools := pendingGateway(t)
	pendingTurn(t, manager, gateway, toolTurn([]chat.Message{userText("please read a.go")}, tools))

	drifted := answered("Reading it now.", "toolu_"+strings.ReplaceAll(pendingCall, "-", ""))
	route, text := pendingTurn(t, manager, gateway, toolTurn(drifted, tools))
	if route.Path != "reuse" || route.Reason != "tool_ids" || text != "Done." {
		t.Fatalf("route %+v, reply %q: want the pending session found by its tool calls", route, text)
	}
	next := append(append([]chat.Message(nil), drifted...), assistantText("Done."), userText("thanks"))
	if route, _ := pendingTurn(t, manager, gateway, toolTurn(next, tools)); route.Path != "reuse" || route.Reason != "hit" {
		t.Fatalf("route %+v: the session must be keyed by the client's history after the match", route)
	}
	edited := append(append([]chat.Message(nil), next[:len(next)-1]...), userText("thank you"))
	if route, _ := pendingTurn(t, manager, gateway, toolTurn(edited, tools)); route.Path != "branch" {
		t.Fatalf("route %+v: an edit of that message must branch the session", route)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 1 || len(gateway.imports) != 0 || len(gateway.toolResults) != 1 || gateway.toolResults[0]["tool_call_id"] != pendingCall {
		t.Fatalf("dials %d, imports %d, results %v: want one session that got the result under Quick's id",
			gateway.dials, len(gateway.imports), gateway.toolResults)
	}
}

// The same calls answered under another system prompt, or with other tools,
// are another conversation's: no session is found, and the history imports.
func TestPendingToolIDsNeedTheSameConversation(t *testing.T) {
	for name, change := range map[string]func(req *TurnRequest){
		"system": func(req *TurnRequest) { req.System = "You are a reviewer." },
		"tools":  func(req *TurnRequest) { req.Tools = append(req.Tools, chat.Tool{Name: "write_file"}) },
	} {
		t.Run(name, func(t *testing.T) {
			gateway, manager, tools := pendingGateway(t)
			pendingTurn(t, manager, gateway, toolTurn([]chat.Message{userText("please read a.go")}, tools))
			req := toolTurn(answered("Reading it now.", pendingCall), tools)
			change(&req)
			if route, text := pendingTurn(t, manager, gateway, req); route.Path != "import" || text != "Imported." {
				t.Fatalf("route %+v, reply %q: want an import", route, text)
			}
		})
	}
}
