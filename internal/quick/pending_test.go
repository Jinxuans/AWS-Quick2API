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

// The results of the calls a session waits for go on in that session only
// with the history the calls were made for. A client that compacted it, with
// fewer messages (pi keeps a summary and the latest messages, the calls among
// them) or as many with old ones changed (Kilo clears old tool results in
// place between two tool calls), would leave what it dropped in Quick's
// context and in the usage Quick reports, and compact again on every reply:
// its history imports into a fresh session, and the old one never gets the
// results. A reply echoed differently (claude-cli drops the `cd <dir> && ` its
// Bash commands start with) is no compaction.
func TestPendingToolIDsNeedTheHistoryTheCallsWereMadeFor(t *testing.T) {
	old := func(output string) []chat.Message {
		return []chat.Message{
			userText("which module is this?"),
			{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: "old-call", Name: "read_file", Input: json.RawMessage(`{"path":"go.mod"}`)}}},
			{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: "old-call", Content: []chat.Block{{Type: "text", Text: output}}}}},
			assistantText("It is module example."),
		}
	}
	const full = "module example\n\ngo 1.27\n"
	for name, tc := range map[string]struct {
		history      []chat.Message
		path, reason string
	}{
		"reply echoed differently": {append(old(full), answered("Reading it now.", pendingCall)...), "reuse", "tool_ids"},
		"old result cleared":       {append(old("[Old tool result content cleared]"), answered("Reading it.", pendingCall)...), "import", "compacted"},
		"summarized":               {append([]chat.Message{userText("Summary: the module is example.")}, answered("Reading it.", pendingCall)[1:]...), "import", "compacted"},
	} {
		t.Run(name, func(t *testing.T) {
			gateway, manager, tools := pendingGateway(t)
			if route, _ := pendingTurn(t, manager, gateway, toolTurn(append(old(full), userText("please read a.go")), tools)); route.Path != "import" {
				t.Fatalf("route %+v: the first turn imports its history", route)
			}
			route, text := pendingTurn(t, manager, gateway, toolTurn(tc.history, tools))
			if route.Path != tc.path || route.Reason != tc.reason {
				t.Fatalf("route %+v, reply %q: want %s (%s)", route, text, tc.path, tc.reason)
			}
			gateway.mu.Lock()
			defer gateway.mu.Unlock()
			if tc.path == "reuse" {
				if text != "Done." || gateway.dials != 1 || len(gateway.toolResults) != 1 {
					t.Fatalf("reply %q, dials %d, results %d: want the results sent to the waiting session", text, gateway.dials, len(gateway.toolResults))
				}
				return
			}
			if route.Imported != len(tc.history) || text != "Imported." || gateway.dials != 2 || len(gateway.toolResults) != 0 {
				t.Fatalf("route %+v, reply %q, dials %d, results %d: want the history imported into a new session, not the results sent to the old one",
					route, text, gateway.dials, len(gateway.toolResults))
			}
		})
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
