package quick

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

func toolUse(id, name string) chat.Block {
	return chat.Block{Type: "tool_use", ID: id, Name: name, Input: json.RawMessage(`{"path":"a.go"}`)}
}

func toolResult(id, text string) chat.Block {
	return chat.Block{Type: "tool_result", ToolUseID: id, Content: []chat.Block{{Type: "text", Text: text}}}
}

func eventKinds(events []map[string]any) string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event["type"].(string))
	}
	return strings.Join(kinds, ",")
}

// Each shape Quick's stored history cannot hold must be refused as a caller
// error, both before dialing and at import, never imported in a distorted form.
func TestHistoryRejectsUnrepresentableShapes(t *testing.T) {
	user := func(blocks ...chat.Block) chat.Message { return chat.Message{Role: "user", Blocks: blocks} }
	assistant := func(blocks ...chat.Block) chat.Message { return chat.Message{Role: "assistant", Blocks: blocks} }
	text := func(value string) chat.Block { return chat.Block{Type: "text", Text: value} }
	cases := []struct {
		name     string
		messages []chat.Message
		want     string
	}{
		{
			name:     "tool_use without tool_result",
			messages: []chat.Message{user(text("go")), assistant(text("reading"), toolUse("t1", "read"))},
			want:     `tool_use "t1" has no tool_result`,
		},
		{
			name:     "user text instead of tool_result",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read")), user(text("never mind"))},
			want:     `tool_use "t1" has no tool_result in the following user turn`,
		},
		{
			name:     "assistant text after tool_use",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read"), text("done")), user(toolResult("t1", "ok"))},
			want:     "assistant text follows a tool_use",
		},
		{
			name:     "assistant turn before tool_result",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read")), assistant(text("done")), user(toolResult("t1", "ok"))},
			want:     `tool_use "t1" is followed by another assistant turn`,
		},
		{
			name:     "user text before tool results",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read"), toolUse("t2", "read")), user(toolResult("t1", "ok"), text("also"), toolResult("t2", "ok"))},
			want:     `user text precedes tool_result "t2"`,
		},
		{
			name: "non-text tool output",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read")), user(chat.Block{
				Type: "tool_result", ToolUseID: "t1", Content: []chat.Block{{Type: "document"}},
			})},
			want: `tool_result "t1" contains a "document" block`,
		},
		{
			name:     "duplicate tool_use id in one turn",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read"), toolUse("t1", "write")), user(toolResult("t1", "ok"))},
			want:     `tool_use id "t1" appears more than once`,
		},
		{
			name:     "tool_result without tool_use",
			messages: []chat.Message{user(text("go")), assistant(toolUse("t1", "read")), user(toolResult("t1", "ok"), toolResult("t9", "ok"))},
			want:     `tool_result "t9" does not answer a tool_use`,
		},
		{
			name: "tool_use input not an object",
			messages: []chat.Message{user(text("go")), assistant(chat.Block{
				Type: "tool_use", ID: "t1", Name: "read", Input: json.RawMessage(`["a.go"]`),
			}), user(toolResult("t1", "ok"))},
			want: `tool_use "t1" input is not a JSON object`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, imported := historyEvents(tc.messages, "thread-1", outpostName("thread-1"))
			for stage, err := range map[string]error{"import": imported, "validate": validateHistory(tc.messages)} {
				var invalid *InvalidRequestError
				if !errors.As(err, &invalid) {
					t.Fatalf("%s: error = %v, want InvalidRequestError", stage, err)
				}
				if !strings.Contains(invalid.Msg, tc.want) {
					t.Fatalf("%s: error = %q, want it to mention %q", stage, invalid.Msg, tc.want)
				}
			}
		})
	}
}

// Claude Code replays signed and redacted thinking on every cold start;
// Quick cannot use the signatures, so they are dropped rather than refused.
func TestHistoryDropsThinkingBlocks(t *testing.T) {
	messages := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "go"}}},
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "thinking", Text: "plan"},
			{Type: "text", Text: "reading"},
			{Type: "redacted_thinking"},
			toolUse("t1", "read"),
		}},
		{Role: "user", Blocks: []chat.Block{toolResult("t1", "ok")}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "thinking", Text: "only reasoning"}}},
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "next"}}},
	}
	events, err := historyEvents(messages, "thread-1", outpostName("thread-1"))
	if err != nil {
		t.Fatalf("history with thinking blocks failed to import: %v", err)
	}
	want := "message_user,message_assistant_start,tool_start,tool_arguments,message_assistant_complete," +
		"tool_result,tool_result_projection,message_user"
	if got := eventKinds(events); got != want {
		t.Fatalf("events = %s, want %s", got, want)
	}
	if content := events[4]["data"].(map[string]any)["full_content"]; content != "reading" {
		t.Fatalf("assistant content = %q, want only the visible text", content)
	}
}

// omp 19.2 replays reasoning as a leading <thinking> text block; Quick's
// content filter stops replies to histories that carry it, so import drops
// it. Tags elsewhere in the text are kept, and a turn that was only replayed
// reasoning imports like a reasoning-only turn.
func TestHistoryDropsReplayedThinkingText(t *testing.T) {
	messages := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "go"}}},
		{Role: "assistant", Blocks: []chat.Block{
			{Type: "text", Text: "<thinking>\nplan the read\n</thinking>\n\nreading"},
			toolUse("t1", "read"),
		}},
		{Role: "user", Blocks: []chat.Block{toolResult("t1", "ok")}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "<thinking>only reasoning</thinking>"}}},
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "explain the tag"}}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "Wrap it as <thinking>x</thinking>."}}},
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "next"}}},
	}
	events, err := historyEvents(messages, "thread-1", outpostName("thread-1"))
	if err != nil {
		t.Fatalf("history with replayed thinking failed to import: %v", err)
	}
	var contents []any
	for _, event := range events {
		if event["type"] == "message_assistant_complete" {
			contents = append(contents, event["data"].(map[string]any)["full_content"])
		}
	}
	want := []any{"reading", "Wrap it as <thinking>x</thinking>."}
	if len(contents) != len(want) || contents[0] != want[0] || contents[1] != want[1] {
		t.Fatalf("assistant contents = %q, want %q", contents, want)
	}
}

// Conversation markers a client got before the filter knew them are not
// replayed: the model would learn to repeat them. Quoted ones stay.
func TestHistoryDropsLeakedConversationMarkers(t *testing.T) {
	marker := "⟨assistant msg-4a8fdcc9-c3 | Thu. 12 Nov 2026, 2:10 PM CST⟩"
	quoted := "Hello\n```\n" + marker + "\n```"
	messages := []chat.Message{
		userText("hi"), assistantText(marker + marker + quoted),
		userText("again"), assistantText(marker),
		userText("next"),
	}
	events, err := historyEvents(messages, "thread-1", outpostName("thread-1"))
	if err != nil {
		t.Fatalf("history with leaked markers failed to import: %v", err)
	}
	var contents []any
	for _, event := range events {
		if event["type"] == "message_assistant_complete" {
			contents = append(contents, event["data"].(map[string]any)["full_content"])
		}
	}
	if len(contents) != 2 || contents[0] != quoted || contents[1] != "" {
		t.Fatalf("assistant contents = %q, want %q and an empty one", contents, quoted)
	}
}

// An image-only user turn has no replayable bytes; it keeps a marker instead
// of being refused or vanishing from the transcript.
func TestHistoryMarksImageOnlyUserTurn(t *testing.T) {
	messages := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "image", Digest: "d1"}}},
		{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "a cat"}}},
	}
	events, err := historyEvents(messages, "thread-1", outpostName("thread-1"))
	if err != nil {
		t.Fatalf("image-only user turn failed to import: %v", err)
	}
	if content := events[0]["data"].(map[string]any)["content"]; content != prompts.ImageEarlier {
		t.Fatalf("user content = %q, want the image placeholder", content)
	}
}

// Clients that number tool calls per turn reuse ids across turns; each pair
// stays bound to its own assistant message.
func TestHistoryAllowsToolIDReuseAcrossTurns(t *testing.T) {
	messages := []chat.Message{
		{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "go"}}},
		{Role: "assistant", Blocks: []chat.Block{toolUse("call_0", "read")}},
		{Role: "user", Blocks: []chat.Block{toolResult("call_0", "one")}},
		{Role: "assistant", Blocks: []chat.Block{toolUse("call_0", "read")}},
		{Role: "user", Blocks: []chat.Block{toolResult("call_0", "two")}},
	}
	if _, err := historyEvents(messages, "thread-1", outpostName("thread-1")); err != nil {
		t.Fatalf("tool id reused across turns failed to import: %v", err)
	}
}
