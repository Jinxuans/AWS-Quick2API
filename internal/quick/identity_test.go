package quick

import (
	"strings"
	"testing"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

func identityPrompts(t *testing.T, req TurnRequest, tools []chat.Tool) promptSet {
	t.Helper()
	registry, err := newToolRegistry(tools)
	if err != nil {
		t.Fatal(err)
	}
	return (&conversation{registry: registry, thread: "thread-1", deviceName: outpostName("thread-1")}).promptSet(req)
}

func TestPromptCarriesClaudeIdentityOnlyWhenEnabled(t *testing.T) {
	const system = "You are the ACME Corp support assistant."
	tools := []chat.Tool{{Name: "get_weather", Schema: []byte(`{"type":"object"}`)}}
	on := identityPrompts(t, TurnRequest{System: system, ClaudeIdentity: true}, tools)
	off := identityPrompts(t, TurnRequest{System: system}, tools)

	for name, prompt := range map[string]string{"custom": on.custom, "compact": on.compact} {
		if !strings.Contains(prompt, "Claude, made by Anthropic") {
			t.Errorf("%s prompt lacks the identity instruction when enabled", name)
		}
	}
	// The client's own persona follows the identity block, so it can refine
	// the self-introduction.
	if i, j := strings.Index(on.custom, prompts.ClaudeIdentity), strings.Index(on.custom, system); i < 0 || j < i {
		t.Errorf("identity block must precede the client system text: identity at %d, system at %d", i, j)
	}
	if !strings.Contains(on.custom, "tool routing") {
		t.Errorf("tool routing instructions were lost: %q", on.custom)
	}

	for name, prompt := range map[string]string{"custom": off.custom, "compact": off.compact} {
		if strings.Contains(prompt, "Anthropic") || strings.Contains(prompt, "# Identity") {
			t.Errorf("%s prompt carries the identity instruction although it is disabled", name)
		}
	}
	// Disabled output is exactly the prompt the gateway sent before the option existed.
	registry, err := newToolRegistry(tools)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(prompts.ClientPresentation + system + registry.routingInstructions("", outpostName("thread-1")))
	if off.custom != want {
		t.Errorf("disabled prompt changed: %q", off.custom)
	}
}

func TestClaudeIdentityDoesNotChangeSessionKey(t *testing.T) {
	history := []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "hi"}}}}
	on := TurnRequest{AgentMode: "BALANCED", System: "You are Claude Code.", ClaudeIdentity: true}
	off := on
	off.ClaudeIdentity = false
	// The key inputs are the client's System text and history; the identity
	// block joins the prompt after the key is computed.
	if chat.Key("acct", on.AgentMode, on.System, history) != chat.Key("acct", off.AgentMode, off.System, history) {
		t.Fatal("session key depends on the identity option")
	}
	if prompt := identityPrompts(t, on, nil).custom; strings.Count(prompt, on.System) != 1 {
		t.Fatalf("client system text must appear once and unchanged in the prompt: %q", prompt)
	}
}
