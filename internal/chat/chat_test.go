package chat

import (
	"encoding/json"
	"slices"
	"strings"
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

// toolTurn is a reply calling a tool with id and the client's result for it.
func toolTurn(id string) []Message {
	return []Message{
		{Role: "assistant", Blocks: []Block{toolUse(id)}},
		{Role: "user", Blocks: []Block{{Type: "tool_result", ToolUseID: id, Content: []Block{text("package a")}}}},
	}
}

// A layer in front of the gateway puts an API's prefix in front of the ids
// Quick gave its calls (production 2026-12-10..12: "toolu_" and the UUID), and
// some clients drop the hyphens or change the case. The history must key as
// the session that made the calls, or every turn imports it again; an id that
// is not a UUID in one of those forms keeps its own identity.
func TestKeyKnowsAPrefixedQuickToolID(t *testing.T) {
	const quickID = "0ef1b55e-4fa3-43d1-8659-4efcd42f5bb6"
	user := Message{Role: "user", Blocks: []Block{text("read a.go")}}
	pooled := append([]Message{user}, toolTurn(quickID)...)
	chain := Chain("acct", "smart", "sys", pooled)
	plain := strings.ReplaceAll(quickID, "-", "")
	for _, id := range []string{"toolu_" + quickID, "call_" + quickID, "fc_" + quickID, plain, "toolu_" + plain, strings.ToUpper(quickID), "toolu_" + strings.ToUpper(plain)} {
		sent := append([]Message{user}, toolTurn(id)...)
		if Key("acct", "smart", "sys", sent) != Key("acct", "smart", "sys", pooled) {
			t.Fatalf("%s must key as %s", id, quickID)
		}
		if !slices.Equal(Chain("acct", "smart", "sys", sent), chain) {
			t.Fatalf("%s must chain as %s", id, quickID)
		}
	}
	for id, bare := range map[string]string{
		"toolu_01A09q90qw90lq917835lq9":                  "01A09q90qw90lq917835lq9",
		"call_abc123":                                    "abc123",
		"tooluse_" + quickID:                             quickID,
		"toolu_" + quickID[:35]:                          quickID[:35],
		"toolu_" + strings.Replace(quickID, "-", "", 1):  strings.Replace(quickID, "-", "", 1),
		"toolu_" + strings.ReplaceAll(quickID, "-", "x"): strings.ReplaceAll(quickID, "-", "x"),
	} {
		if ToolID(id) != id {
			t.Fatalf("ToolID(%q) = %q, want it unchanged", id, ToolID(id))
		}
		sent := append([]Message{user}, toolTurn(id)...)
		other := append([]Message{user}, toolTurn(bare)...)
		if Key("acct", "smart", "sys", sent) == Key("acct", "smart", "sys", other) {
			t.Fatalf("%s must not key as %s", id, bare)
		}
	}
}
