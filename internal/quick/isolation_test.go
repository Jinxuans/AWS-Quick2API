package quick

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// agentFileEntries builds Quick's nested agent files listing from paths;
// a path ending in "/" is a folder.
func agentFileEntries(paths []string) []map[string]any {
	root := []map[string]any{}
	folders := map[string]*[]map[string]any{"": &root}
	var folder func(path string) *[]map[string]any
	folder = func(path string) *[]map[string]any {
		if list, ok := folders[path]; ok {
			return list
		}
		parent, name := "", path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			parent, name = path[:i], path[i+1:]
		}
		children := []map[string]any{}
		folders[path] = &children
		up := folder(parent)
		*up = append(*up, map[string]any{"name": name, "path": path, "type": "folder", "children": &children})
		return &children
	}
	for _, path := range paths {
		if dir, ok := strings.CutSuffix(path, "/"); ok {
			folder(dir)
			continue
		}
		parent, name := "", path
		if i := strings.LastIndex(path, "/"); i >= 0 {
			parent, name = path[:i], path[i+1:]
		}
		list := folder(parent)
		*list = append(*list, map[string]any{"name": name, "path": path, "type": "file", "size": 12})
	}
	return root
}

func seedMemories(n int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = map[string]any{"type": "fact", "category": "feed-preference", "source": "label_bootstrap", "session_id": nil}
	}
	return out
}

// The check deletes every agent file, nested ones included, counts the
// folders Quick's API leaves, and resets memories only when one came from a
// conversation: the seed facts every account starts with are left alone.
func TestCheckIsolationDeletesAgentFilesAndConversationMemories(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.agentFiles = []string{"notes/", "notes/plan.md", "probe.txt"}
	gateway.memories = append(seedMemories(7), map[string]any{"type": "fact", "source": "conversation", "session_id": "s-1"})
	acct := testAccount(gateway.srv.URL)

	result, err := manager.CheckIsolation(context.Background(), acct, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed != 2 || result.Failed != 0 || result.EmptyFolders != 1 || result.Memories != 1 {
		t.Fatalf("result = %+v, want 2 removed, 1 folder left, 1 conversation memory", result)
	}
	if got := gateway.deletedFiles; !slices.Equal(got, []string{"notes/plan.md", "probe.txt"}) {
		t.Fatalf("deleted %v", got)
	}
	if gateway.memoryResets != 1 {
		t.Fatalf("memory resets = %d, want 1", gateway.memoryResets)
	}

	gateway.memories = seedMemories(7)
	result, err = manager.CheckIsolation(context.Background(), acct, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.Removed != 0 || result.Memories != 0 || gateway.memoryResets != 1 {
		t.Fatalf("second check: %+v, resets %d; want nothing to do with seed facts only", result, gateway.memoryResets)
	}
}

// A turn in which one of Quick's own tools ran gets its account's agent
// files checked shortly after, and the result shows in the account's status;
// a turn without Quick's tools leaves them alone.
func TestQuickToolTurnClearsAgentFiles(t *testing.T) {
	saved := isolationAfterTurn
	isolationAfterTurn = 20 * time.Millisecond
	t.Cleanup(func() { isolationAfterTurn = saved })
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetIsolationInterval(time.Hour)
	gateway.agentFiles = []string{"saved.txt"}
	usedTool := true
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if usedTool {
			_ = emitInnerFrame(ws, map[string]any{"type": "tool_start", "payload": map[string]any{"tool_id": "tooluse_w", "tool_name": "file_write"}})
			_ = emitInnerFrame(ws, map[string]any{"type": "tool_result", "payload": map[string]any{"tool_id": "tooluse_w", "status": "complete"}})
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Saved."}})
	}

	usedTool = false
	pendingTurn(t, manager, gateway, TurnRequest{AgentMode: "fast", Messages: []chat.Message{userText("hello")}})
	time.Sleep(200 * time.Millisecond)
	gateway.mu.Lock()
	lists := gateway.agentFileLists
	gateway.mu.Unlock()
	if lists != 0 {
		t.Fatalf("a turn without Quick's tools listed agent files %d times", lists)
	}

	usedTool = true
	pendingTurn(t, manager, gateway, TurnRequest{AgentMode: "fast", Messages: []chat.Message{userText("save it")}})
	deadline := time.Now().Add(3 * time.Second)
	for {
		gateway.mu.Lock()
		deleted := slices.Clone(gateway.deletedFiles)
		gateway.mu.Unlock()
		if slices.Equal(deleted, []string{"saved.txt"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent files deleted after the turn: %v", deleted)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for time.Now().Before(deadline) {
		for _, st := range manager.store.Statuses() {
			if st.ID == "a1" && st.Isolation != nil && st.Isolation.FilesRemoved == 1 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the account's status does not show the removed file")
}

// With the sweep switched off (isolation_sweep_sec < 0), turns with Quick's
// tools do not check either.
func TestIsolationOffSkipsTheCheckAfterTurns(t *testing.T) {
	saved := isolationAfterTurn
	isolationAfterTurn = 10 * time.Millisecond
	t.Cleanup(func() { isolationAfterTurn = saved })
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.agentFiles = []string{"saved.txt"}
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_start", "payload": map[string]any{"tool_id": "tooluse_w", "tool_name": "file_write"}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Saved."}})
	}
	pendingTurn(t, manager, gateway, TurnRequest{AgentMode: "fast", Messages: []chat.Message{userText("save it")}})
	time.Sleep(200 * time.Millisecond)
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.agentFileLists != 0 || len(gateway.agentFiles) != 1 {
		t.Fatalf("isolation off: %d listings, files %v", gateway.agentFileLists, gateway.agentFiles)
	}
}
