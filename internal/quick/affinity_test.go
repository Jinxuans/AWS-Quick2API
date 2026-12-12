package quick

import (
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// With prompt affinity on, a tool-less turn makes its account the one to
// send new conversations of that system prompt and mode to, until the
// window passes; a turn with client tools does not, and turning affinity
// off forgets every prompt.
func TestPromptAffinityRemembersTheServingAccount(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) { warmReply(ws, "ok") }
	manager.SetPromptAffinity(time.Minute)

	plain := toolTurn([]chat.Message{userText("hi")}, nil)
	runWarmTurn(t, manager, gateway.srv.URL, plain)
	if got := manager.PromptAccount(plain.AgentMode, plain.System); got != "a1" {
		t.Fatalf("PromptAccount = %q after a tool-less turn on a1", got)
	}
	if got := manager.PromptAccount("smart", plain.System); got != "" {
		t.Fatalf("another mode is another prompt, got %q", got)
	}
	tooled := toolTurn([]chat.Message{userText("read")}, []chat.Tool{{Name: "read_file"}})
	tooled.System = "You are a tool user."
	runWarmTurn(t, manager, gateway.srv.URL, tooled)
	if got := manager.PromptAccount(tooled.AgentMode, tooled.System); got != "" {
		t.Fatalf("a turn with client tools must not be remembered, got %q", got)
	}

	manager.SetPromptAffinity(time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if got := manager.PromptAccount(plain.AgentMode, plain.System); got != "" {
		t.Fatalf("the window has passed, got %q", got)
	}
	manager.SetPromptAffinity(time.Minute)
	manager.notePromptServed(plain.AgentMode, plain.System, "a1")
	manager.SetPromptAffinity(0)
	manager.SetPromptAffinity(time.Minute)
	if got := manager.PromptAccount(plain.AgentMode, plain.System); got != "" {
		t.Fatalf("turning affinity off must forget the prompts, got %q", got)
	}
}

// A spare goes to the account prompt affinity points new conversations at.
func TestWarmSpareGoesWhereAffinityPoints(t *testing.T) {
	_, manager := newMultiWarmSetup(t, "a1", "a2", "a3")
	manager.SetPromptAffinity(time.Minute)
	manager.notePromptServed("balanced", "You are a coding assistant.", "a2")
	seedArrivals(manager, 1)
	manager.topUpSpares()
	waitUntil(t, "the spare", func() bool { return manager.WarmSpares() == 1 })
	if got := manager.WarmSpareAccounts(); len(got) != 1 || got[0] != "a2" {
		t.Fatalf("spare accounts %v, want the spare on a2", got)
	}
}
