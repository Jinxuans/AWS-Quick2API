package quick

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// deviceName is the name of the device the conversation registered last.
func (g *mockGateway) deviceName() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := len(g.puts) - 1; i >= 0; i-- {
		if name, _ := g.puts[i]["name"].(string); name != "" {
			return name
		}
	}
	return ""
}

// announce sends the frames Quick streams while the model writes a client
// tool_use: tool_start, then tool_arguments, both naming the tool the way
// the model sees it.
func (g *mockGateway) announce(ws *websocket.Conn, toolID, tool string) {
	name := modelToolName(g.deviceName(), tool)
	_ = emitInnerFrame(ws, map[string]any{"type": "tool_start", "payload": map[string]any{"tool_id": toolID, "tool_name": name}})
	_ = emitInnerFrame(ws, map[string]any{"type": "tool_arguments", "payload": map[string]any{"tool_id": toolID, "tool_name": name, "arguments": map[string]any{}}})
}

// dispatch sends the tool_call Quick sends the client for one call.
func dispatch(ws *websocket.Conn, callID, tool, path string) {
	_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
		"tool_call_id": callID, "tool_name": toolAlias(tool),
		"arguments": map[string]any{"params": map[string]any{"path": path}},
	}})
}

func stepUsage(ws *websocket.Conn) {
	_ = emitInnerFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 1, "output_tokens": 1}})
}

// stepTurn runs one turn and returns the tool calls of its reply, the
// tool_step diagnostics, the error events and how long the reply took.
func stepTurn(t *testing.T, manager *Manager, gateway *mockGateway, messages []chat.Message) (calls []string, diags []*Diagnostic, errs []StreamEvent, took time.Duration) {
	t.Helper()
	return stepTurnRequest(t, manager, gateway, TurnRequest{AgentMode: "fast", Messages: messages, Tools: readTools})
}

// stepTurnRequest is stepTurn for a request of the test's own.
func stepTurnRequest(t *testing.T, manager *Manager, gateway *mockGateway, req TurnRequest) (calls []string, diags []*Diagnostic, errs []StreamEvent, took time.Duration) {
	t.Helper()
	started := time.Now()
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
	if err != nil {
		t.Fatalf("turn failed: %v (route %+v)", err, route)
	}
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "tool_use":
			calls = append(calls, event.Tool.ID)
		case "diagnostic":
			if event.Diag != nil && event.Diag.Event == "tool_step" {
				diags = append(diags, event.Diag)
			}
		case "error":
			errs = append(errs, event)
		}
	}
	return calls, diags, errs, time.Since(started)
}

func shortSettle(t *testing.T, d time.Duration) {
	t.Helper()
	saved := toolSettle
	toolSettle = d
	t.Cleanup(func() { toolSettle = saved })
}

// The calls of one step come one per WebSocket message, after the step's
// turn_usage and up to about half a second apart: the reply carries all of
// them, and ends with the last instead of waiting out the settle bound.
func TestToolStepRepliesWithEveryAnnouncedCall(t *testing.T) {
	shortSettle(t, 5*time.Second)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	ids := []string{"11111111-0000-4000-8000-000000000001", "11111111-0000-4000-8000-000000000002", "11111111-0000-4000-8000-000000000003"}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		for i := range ids {
			gateway.announce(ws, fmt.Sprintf("tooluse_%d", i), "read_file")
		}
		stepUsage(ws)
		for i, id := range ids {
			if i > 0 {
				time.Sleep(60 * time.Millisecond)
			}
			dispatch(ws, id, "read_file", fmt.Sprintf("%c.go", 'a'+i))
		}
	}

	calls, diags, errs, took := stepTurn(t, manager, gateway, []chat.Message{userText("read three files")})
	if len(errs) > 0 {
		t.Fatalf("errors: %+v", errs)
	}
	if fmt.Sprint(calls) != fmt.Sprint(ids) {
		t.Fatalf("calls = %v, want all three in one reply %v", calls, ids)
	}
	if took >= toolSettle {
		t.Fatalf("reply took %s: it waited for the settle bound instead of ending with the last call", took)
	}
	if len(diags) != 1 || diags[0].Detail["calls"] != 3 || diags[0].Detail["missing"] != 0 {
		t.Fatalf("tool_step diagnostics = %+v, want one with calls=3 missing=0", diags)
	}
}

// A call the step announced but Quick never dispatched ends the reply
// toolSettle after the last call, with the calls that came.
func TestToolStepSettlesWithoutAMissingCall(t *testing.T) {
	shortSettle(t, 150*time.Millisecond)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		gateway.announce(ws, "tooluse_a", "read_file")
		gateway.announce(ws, "tooluse_b", "read_file")
		stepUsage(ws)
		dispatch(ws, "22222222-0000-4000-8000-000000000001", "read_file", "a.go")
	}

	calls, diags, errs, took := stepTurn(t, manager, gateway, []chat.Message{userText("read two files")})
	if len(errs) > 0 {
		t.Fatalf("errors: %+v", errs)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want the one that came", calls)
	}
	if took < toolSettle {
		t.Fatalf("reply took %s, ended before the settle bound %s", took, toolSettle)
	}
	if len(diags) != 1 || diags[0].Detail["missing"] != 1 {
		t.Fatalf("tool_step diagnostics = %+v, want one with missing=1", diags)
	}
}

// Without announcements (and for Quick's own tools, which are not the
// client's) the reply ends with the first call's message, as before.
func TestToolStepWithoutAnnouncementEndsAtOnce(t *testing.T) {
	shortSettle(t, 5*time.Second)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_start", "payload": map[string]any{"tool_id": "tooluse_q", "tool_name": "file_write"}})
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_arguments", "payload": map[string]any{"tool_id": "tooluse_q", "tool_name": "file_write"}})
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_result", "payload": map[string]any{"tool_id": "tooluse_q", "status": "complete"}})
		stepUsage(ws)
		dispatch(ws, "33333333-0000-4000-8000-000000000001", "read_file", "a.go")
	}

	calls, diags, errs, took := stepTurn(t, manager, gateway, []chat.Message{userText("read a file")})
	if len(errs) > 0 {
		t.Fatalf("errors: %+v", errs)
	}
	if len(calls) != 1 || len(diags) != 0 {
		t.Fatalf("calls = %v, diagnostics = %+v; want one call and no tool_step diagnostic", calls, diags)
	}
	if took >= toolSettle {
		t.Fatalf("reply took %s: an unannounced call must end the reply at once", took)
	}
}

// The step's count outlasts a reply that settled: the call Quick dispatches
// late comes with the next request, and the request after the late call's
// result counts a new step.
func TestToolStepLateCallComesWithTheNextRequest(t *testing.T) {
	shortSettle(t, 100*time.Millisecond)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	first, late := "44444444-0000-4000-8000-000000000001", "44444444-0000-4000-8000-000000000002"
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		gateway.announce(ws, "tooluse_a", "read_file")
		gateway.announce(ws, "tooluse_b", "read_file")
		stepUsage(ws)
		dispatch(ws, first, "read_file", "a.go")
		time.Sleep(300 * time.Millisecond)
		dispatch(ws, late, "read_file", "b.go")
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		if payload["tool_call_id"] == late {
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Both read."}})
		}
	}

	calls, _, errs, _ := stepTurn(t, manager, gateway, []chat.Message{userText("read two files")})
	if len(errs) > 0 || len(calls) != 1 || calls[0] != first {
		t.Fatalf("first reply: calls %v errors %+v, want only %s", calls, errs, first)
	}
	time.Sleep(400 * time.Millisecond)
	history := []chat.Message{
		userText("read two files"),
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: first, Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: first, Content: []chat.Block{{Type: "text", Text: "package a"}}}}},
	}
	calls, _, errs, took := stepTurn(t, manager, gateway, history)
	if len(errs) > 0 || len(calls) != 1 || calls[0] != late {
		t.Fatalf("second reply: calls %v errors %+v, want the late %s", calls, errs, late)
	}
	if took >= time.Second {
		t.Fatalf("second reply took %s; the queued late call should end it at once", took)
	}
}

// A client that asked for one tool call per reply gets the step's calls one
// reply at a time: the first reply ends at the first call without waiting
// for the second, which comes with the next request.
func TestToolStepOneCallPerReplyWhenParallelIsOff(t *testing.T) {
	shortSettle(t, 5*time.Second)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	first, second := "55555555-0000-4000-8000-000000000001", "55555555-0000-4000-8000-000000000002"
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		gateway.announce(ws, "tooluse_a", "read_file")
		gateway.announce(ws, "tooluse_b", "read_file")
		stepUsage(ws)
		dispatch(ws, first, "read_file", "a.go")
		time.Sleep(60 * time.Millisecond)
		dispatch(ws, second, "read_file", "b.go")
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		if payload["tool_call_id"] == second {
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Both read."}})
		}
	}
	turn := func(messages []chat.Message) ([]string, time.Duration) {
		t.Helper()
		calls, _, errs, took := stepTurnRequest(t, manager, gateway, TurnRequest{
			AgentMode: "fast", Messages: messages, Tools: readTools, NoParallelTools: true,
		})
		if len(errs) > 0 {
			t.Fatalf("errors: %+v", errs)
		}
		return calls, took
	}

	calls, took := turn([]chat.Message{userText("read two files")})
	if len(calls) != 1 || calls[0] != first {
		t.Fatalf("first reply: calls %v, want only %s", calls, first)
	}
	if took >= toolSettle {
		t.Fatalf("first reply took %s: it waited for the step instead of ending at the first call", took)
	}
	history := []chat.Message{
		userText("read two files"),
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: first, Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: first, Content: []chat.Block{{Type: "text", Text: "package a"}}}}},
	}
	calls, took = turn(history)
	if len(calls) != 1 || calls[0] != second {
		t.Fatalf("second reply: calls %v, want the step's second call %s", calls, second)
	}
	if took >= time.Second {
		t.Fatalf("second reply took %s; the queued call should end it at once", took)
	}
}

// A client tool's tool_start does not pause the idle watchdog the way one of
// Quick's own tools does: a step that announces a call and then goes silent
// fails as a stall instead of running to the request deadline.
func TestClientToolStartKeepsTheIdleWatchdog(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetStreamIdleTimeout(200 * time.Millisecond)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		gateway.announce(ws, "tooluse_a", "read_file")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, route, err := manager.Turn(ctx, testAccount(gateway.srv.URL), TurnRequest{
		AgentMode: "fast", Messages: []chat.Message{userText("read a file")}, Tools: readTools,
	})
	if err != nil {
		t.Fatalf("turn failed: %v (route %+v)", err, route)
	}
	started := time.Now()
	code := ""
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			code = event.ErrorCode
		}
	}
	if code != "stream_idle_timeout" {
		t.Fatalf("failure code = %q, want the idle watchdog's stream_idle_timeout", code)
	}
	if took := time.Since(started); took >= 3*time.Second {
		t.Fatalf("stall took %s to fail", took)
	}
}
