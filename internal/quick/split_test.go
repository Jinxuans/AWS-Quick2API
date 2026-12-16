package quick

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// bigMessage is about size bytes of numbered lines mixing English and
// Chinese, so cuts land inside multi-byte characters unless aligned.
func bigMessage(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "line %d: the quick brown fox 跳过了懒狗，第%d行。\n", i, i)
	}
	return b.String()
}

// A message staging would cut into parts is cut into history parts and a
// tail instead: nothing is lost or reordered, no cut splits a character, no
// part exceeds HistoryPartBytes, and the tail goes out without staging any
// of the text.
func TestSplitTurnTextImportsWhatStagingWouldStage(t *testing.T) {
	text := bigMessage(2_500_000)
	req := TurnRequest{Text: text, CustomPrompt: strings.Repeat("Follow the client's rules. ", 800), AgentMode: "balanced", ThinkingEffort: "high", UserLocale: "en-US"}
	parts, tail, err := splitTurnText(req, surfaceType, MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 || tail == "" || strings.Join(parts, "")+tail != text {
		t.Fatalf("got %d parts and a %d-byte tail that rebuild the message: %v", len(parts), len(tail), strings.Join(parts, "")+tail == text)
	}
	for i, part := range parts {
		if len(part) > HistoryPartBytes || !utf8.ValidString(part) {
			t.Fatalf("part %d: %d bytes, valid UTF-8 %v", i+1, len(part), utf8.ValidString(part))
		}
	}
	live := req
	live.Text = prompts.FinalPartHeader(len(parts)+1, len(parts)+1) + tail
	turns, _, err := PlanTurnFrames(live, surfaceType, MaxInnerUserMessageBytes)
	if err != nil || stagesText(turns) {
		t.Fatalf("the tail must go out unstaged: %d turns, err %v", len(turns), err)
	}
}

// A message that fits its frame stays one message.
func TestSplitTurnTextKeepsAMessageThatFits(t *testing.T) {
	req := TurnRequest{Text: bigMessage(20_000), CustomPrompt: "You are helpful.", AgentMode: "balanced", ThinkingEffort: "high", UserLocale: "en-US"}
	parts, tail, err := splitTurnText(req, surfaceType, MaxInnerUserMessageBytes)
	if err != nil || parts != nil || tail != req.Text {
		t.Fatalf("parts %d, tail kept %v, err %v", len(parts), tail == req.Text, err)
	}
}

// splitGateway answers every user message with "Done." and records them.
func splitGateway(t *testing.T) (*mockGateway, *[]map[string]any) {
	gateway := newMockGateway(t)
	var sent []map[string]any
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		gateway.mu.Lock()
		sent = append(sent, payload)
		gateway.mu.Unlock()
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Done."}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Done."}})
	}
	return gateway, &sent
}

// importedUserTexts is the content of every message_user event imported.
func importedUserTexts(gateway *mockGateway) []string {
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	var texts []string
	for _, invoke := range gateway.imports {
		body, _ := invoke["body"].(map[string]any)
		events, _ := body["events"].([]any)
		for _, raw := range events {
			if event, _ := raw.(map[string]any); event["type"] == "message_user" {
				data, _ := event["data"].(map[string]any)
				content, _ := data["content"].(string)
				texts = append(texts, content)
			}
		}
	}
	return texts
}

// A fresh session takes an oversized message (1.5 MB, which staging refused)
// as history parts and sends only its tail: one model call, no staged part.
func TestFreshSessionImportsAnOversizedMessageAsHistory(t *testing.T) {
	gateway, sent := splitGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	text := bigMessage(1_500_000)
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText(text)}, nil))
	if err != nil {
		t.Fatal(err)
	}
	reply := ""
	for _, event := range collectEvents(t, events) {
		if event.Kind == "text_delta" {
			reply += event.Text
		}
	}
	gateway.mu.Lock()
	frames := append([]map[string]any(nil), *sent...)
	gateway.mu.Unlock()
	if reply != "Done." || len(frames) != 1 || frames[0]["custom_prompt"] == prompts.StagingDirective {
		t.Fatalf("reply %q after %d user messages, want one unstaged", reply, len(frames))
	}
	imported := importedUserTexts(gateway)
	if route.HistoryParts != 2 || len(imported) != 2 {
		t.Fatalf("route reports %d history parts, %d imported user messages; want 2", route.HistoryParts, len(imported))
	}
	rebuilt := ""
	for i, part := range imported {
		header := prompts.StagedPartHeader(i+1, 3, prompts.PartLabel("conversation"))
		if !strings.HasPrefix(part, header) {
			t.Fatalf("part %d lacks its header: %.80q", i+1, part)
		}
		rebuilt += strings.TrimPrefix(part, header)
	}
	tail, _ := frames[0]["text"].(string)
	if !strings.HasPrefix(tail, prompts.FinalPartHeader(3, 3)) || rebuilt+strings.TrimPrefix(tail, prompts.FinalPartHeader(3, 3)) != text {
		t.Fatalf("history parts and the sent tail do not rebuild the message (tail %.80q)", tail)
	}
}

// A pooled session cannot take history, so a message too large to stage on it
// moves the conversation to a fresh session that imports it.
func TestOversizedMessageLeavesThePooledSession(t *testing.T) {
	gateway, sent := splitGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	first := []chat.Message{userText("hi")}
	if reply := runTextTurn(t, manager, gateway.srv.URL, toolTurn(first, nil)); reply != "Done." {
		t.Fatalf("first reply %q", reply)
	}
	big := bigMessage(1_500_000)
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL),
		toolTurn([]chat.Message{userText("hi"), assistantText("Done."), userText(big)}, nil))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	imported := importedUserTexts(gateway)
	gateway.mu.Lock()
	frames := len(*sent)
	gateway.mu.Unlock()
	if route.Reason != "oversized_turn" || route.Imported != 2 || route.HistoryParts != 2 || frames != 2 {
		t.Fatalf("route %+v after %d user messages", route, frames)
	}
	if len(imported) != 3 || imported[0] != "hi" {
		t.Fatalf("the fresh session must hold the history and the message's parts: %d user messages imported", len(imported))
	}
}
