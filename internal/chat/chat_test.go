package chat

import (
	"encoding/json"
	"testing"
)

func text(s string) Block { return Block{Type: "text", Text: s} }

func toolUse(id string) Block {
	return Block{Type: "tool_use", ID: id, Name: "Read", Input: json.RawMessage(`{"path":"a.go"}`)}
}

// A reply Quick produced as one message must key the same when the Responses
// API returns it as separate text and tool-call items.
func TestNormalizeKeysSplitAssistantReplyLikeTheWholeReply(t *testing.T) {
	user := Message{Role: "user", Blocks: []Block{text("read a.go and b.go")}}
	whole := []Message{user, {Role: "assistant", Blocks: []Block{text("Reading both."), toolUse("c1"), toolUse("c2")}}}
	split := []Message{
		user,
		{Role: "assistant", Blocks: []Block{text("Reading both.")}},
		{Role: "assistant", Blocks: []Block{toolUse("c1")}},
		{Role: "assistant", Blocks: []Block{toolUse("c2")}},
	}
	if Key("acct", "smart", "sys", whole) != Key("acct", "smart", "sys", split) {
		t.Fatalf("split reply must key like the whole reply:\n%+v\n%+v", Normalize(whole), Normalize(split))
	}
}

// Text after a tool call cannot belong to the same Quick reply; merging it
// would build history Quick rejects.
func TestNormalizeKeepsTextAfterToolCallSeparate(t *testing.T) {
	messages := Normalize([]Message{
		{Role: "user", Blocks: []Block{text("go")}},
		{Role: "assistant", Blocks: []Block{toolUse("c1")}},
		{Role: "assistant", Blocks: []Block{text("done")}},
	})
	if len(messages) != 3 {
		t.Fatalf("text after a tool call must stay a separate message: %+v", messages)
	}
}
