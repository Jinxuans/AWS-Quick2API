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

// Some clients put a "..." text block in front of a tool-only reply when they
// send it back (captured 2026-12-02: omp sent it, the pooled session was keyed
// without it, and every follow-up imported the history into a fresh session).
// The placeholder is not part of what Quick said.
func TestNormalizeDropsPlaceholderTextBeforeToolCalls(t *testing.T) {
	user := Message{Role: "user", Blocks: []Block{text("look")}}
	pooled := []Message{user, {Role: "assistant", Blocks: []Block{toolUse("c1")}}}

	inline := []Message{user, {Role: "assistant", Blocks: []Block{text("..."), toolUse("c1")}}}
	if Key("acct", "smart", "sys", pooled) != Key("acct", "smart", "sys", inline) {
		t.Fatalf("placeholder before a tool call must not change the key:\n%+v", Normalize(inline))
	}

	// The Responses API returns text and each tool call as separate items.
	split := []Message{
		user,
		{Role: "assistant", Blocks: []Block{text("...")}},
		{Role: "assistant", Blocks: []Block{toolUse("c1")}},
	}
	if Key("acct", "smart", "sys", pooled) != Key("acct", "smart", "sys", split) {
		t.Fatalf("a split placeholder must not change the key:\n%+v", Normalize(split))
	}
	if got := Normalize(inline)[1].Blocks; len(got) != 1 || got[0].Type != "tool_use" {
		t.Fatalf("the placeholder must not be replayed upstream: %+v", got)
	}
}

// Only the placeholder goes, and only next to a tool call: a reply that is
// really "...", and any other text before a tool call, is history.
func TestNormalizeKeepsRealText(t *testing.T) {
	user := Message{Role: "user", Blocks: []Block{text("hm")}}
	for name, assistant := range map[string][]Block{
		"dots alone":       {text("...")},
		"text then call":   {text("Reading."), toolUse("c1")},
		"longer ellipsis":  {text("....."), toolUse("c1")},
		"dots inside text": {text("wait..."), toolUse("c1")},
	} {
		got := Normalize([]Message{user, {Role: "assistant", Blocks: assistant}})
		if len(got) != 2 || len(got[1].Blocks) != len(assistant) {
			t.Fatalf("%s: text must be kept: %+v", name, got)
		}
	}
	if got := Normalize([]Message{{Role: "user", Blocks: []Block{text("..."), toolUse("c1")}}}); len(got[0].Blocks) != 2 {
		t.Fatalf("a user's \"...\" is the user's: %+v", got)
	}
}
