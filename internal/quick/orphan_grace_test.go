package quick

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/chat"
)

// ageWaiting makes the waiting session of thread look as if it had waited d
// longer, so a test crosses the grace without sleeping through it.
func ageWaiting(t *testing.T, m *Manager, thread string, d time.Duration) {
	t.Helper()
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, entry := range m.sessions {
		if entry.conv.thread == thread && entry.waiting() {
			entry.lastUsed = entry.lastUsed.Add(-d)
			return
		}
	}
	t.Fatalf("no session of thread %s is waiting for tool results", thread)
}

// branchResult is one turn's route and what it replied.
type branchResult struct {
	route Route
	call  *ToolUse
	reply *chat.Message
	text  string
	err   error
}

// runBranch runs one turn to its end. It reports failures in its result, so
// goroutines may call it.
func runBranch(manager *Manager, gatewayURL string, messages []chat.Message) branchResult {
	events, route, err := manager.Turn(context.Background(), testAccount(gatewayURL), toolTurn(messages, readTools))
	res := branchResult{route: route, err: err}
	if err != nil {
		return res
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return res
			}
			switch event.Kind {
			case "text_delta":
				res.text += event.Text
			case "tool_use":
				res.call = event.Tool
			case "complete":
				res.reply = event.Reply
			case "error":
				res.err = fmt.Errorf("%s: %s", event.ErrorCode, event.ErrorMsg)
			}
		case <-timeout:
			res.err = errors.New("the turn did not end")
			return res
		}
	}
}

// runBranches runs one turn per history at once.
func runBranches(manager *Manager, gatewayURL string, histories [][]chat.Message) []branchResult {
	results := make([]branchResult, len(histories))
	var wg sync.WaitGroup
	for i, history := range histories {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = runBranch(manager, gatewayURL, history)
		}()
	}
	wg.Wait()
	return results
}

// syncBuffer is a log destination the test reads while goroutines write.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog collects what the package logs until the test ends.
func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	var out syncBuffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &out
}

// Sub-agents of one client run on one history and each ends its first step in
// a tool call. The request carrying one branch's result shows, to the others,
// a conversation that went on without their results (retireOrphans). Within
// the grace they stay: every branch's result finds its own session, and none
// imports the history again (production 2026-12-14: 534k tokens each time).
func TestParallelBranchesKeepEachOthersSessions(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	const branches = 5
	history := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}

	histories := make([][]chat.Message, branches)
	for i := range histories {
		histories[i] = history
	}
	first := runBranches(manager, gateway.srv.URL, histories)
	calls := make(map[string]bool)
	for i, res := range first {
		if res.err != nil || res.call == nil || res.reply == nil {
			t.Fatalf("branch %d: err %v, call %v, reply %v: want a reply that ends in a tool call", i, res.err, res.call, res.reply)
		}
		calls[res.call.ID] = true
	}
	if len(calls) != branches {
		t.Fatalf("%d distinct tool calls, want %d: every branch needs a session of its own", len(calls), branches)
	}
	gateway.mu.Lock()
	importsBefore, dialsBefore := len(gateway.imports), gateway.dials
	gateway.mu.Unlock()

	answers := make([][]chat.Message, branches)
	for i, res := range first {
		result := chat.Message{Role: "user", Blocks: []chat.Block{{
			Type: "tool_result", ToolUseID: res.call.ID,
			Content: []chat.Block{{Type: "text", Text: "package main"}},
		}}}
		answers[i] = append(slices.Clone(history), *res.reply, result)
	}
	second := runBranches(manager, gateway.srv.URL, answers)
	for i, res := range second {
		if res.err != nil {
			t.Fatalf("branch %d: %v", i, res.err)
		}
		if res.route.Path != "reuse" || res.route.Thread != first[i].route.Thread || res.text != "Done." {
			t.Errorf("branch %d: route %+v, reply %q: want its result on its own session %s", i, res.route, res.text, first[i].route.Thread)
		}
	}

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if len(gateway.imports) != importsBefore || gateway.dials != dialsBefore {
		t.Errorf("imports %d -> %d, dials %d -> %d: no branch may open a session or import history again",
			importsBefore, len(gateway.imports), dialsBefore, gateway.dials)
	}
	if len(gateway.stops) != 0 || len(gateway.deletes) != 0 {
		t.Errorf("stops %d, deletes %d: no branch may be retired", len(gateway.stops), len(gateway.deletes))
	}
	if len(gateway.toolResults) != branches {
		t.Fatalf("%d tool results reached Quick, want %d", len(gateway.toolResults), branches)
	}
	for _, payload := range gateway.toolResults {
		if id, _ := payload["tool_call_id"].(string); !calls[id] {
			t.Errorf("a result for call %q reached Quick, which no branch made", id)
		}
	}
}

// A session whose results never come is retired once it has waited longer
// than the grace, at the next request that repeats or replaces its message.
// Inside the grace it stays, the log says so once, and its late result still
// finds it.
func TestOrphanedSessionRetiredOnlyAfterTheGrace(t *testing.T) {
	logged := captureLog(t)
	gateway, manager := orphanGateway(t, oneAccount(t))
	if got := manager.OrphanGrace(); got != 90*time.Second {
		t.Fatalf("default grace %s, want 90s", got)
	}
	asked := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
	// A sibling of the conversation: the same earlier history, the message
	// that asked for the calls replaced.
	sibling := func(file string) []chat.Message {
		return []chat.Message{userText("hello"), assistantText("ok"), userText("please read " + file)}
	}

	for _, file := range []string{"b.go", "c.go"} {
		if route, _ := pendingTurn(t, manager, gateway, toolTurn(sibling(file), readTools)); route.Thread == waiting.Thread {
			t.Fatalf("route %+v: the request must not run on the waiting session", route)
		}
	}
	if !pooledThread(manager, waiting.Thread) || stoppedAndDeleted(gateway, waiting.Thread) {
		t.Fatal("a session inside the grace must stay pooled, neither stopped nor deleted")
	}
	// Each request of the loop above diverges from the sessions the earlier
	// ones made too, so only the first session's lines are counted: it was
	// deferred twice and logged once.
	deferred := 0
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "keeping ") && strings.Contains(line, waiting.Thread) {
			deferred++
			if !strings.Contains(line, "of the 1m30s grace") {
				t.Fatalf("deferral line lacks the grace: %s", line)
			}
		}
	}
	if deferred != 1 {
		t.Fatalf("deferral of the first session logged %d times, want once:\n%s", deferred, logged.String())
	}
	if strings.Contains(logged.String(), "(waited") {
		t.Fatalf("retirement logged inside the grace:\n%s", logged.String())
	}

	ageWaiting(t, manager, waiting.Thread, 91*time.Second)
	pendingTurn(t, manager, gateway, toolTurn(sibling("d.go"), readTools))
	waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
	if pooledThread(manager, waiting.Thread) {
		t.Fatal("the session is retired but still pooled")
	}
	if !strings.Contains(logged.String(), "went on without its tool results (waited 1m") {
		t.Fatalf("retirement must log how long the session waited:\n%s", logged.String())
	}
	if route, _ := pendingTurn(t, manager, gateway, toolTurn(append(slices.Clone(asked), called()...), readTools)); route.Path != "import" {
		t.Fatalf("route %+v: a late result of a retired session imports the history", route)
	}
}

// A grace of 0 is the old behavior: a session whose message was repeated or
// replaced goes at once, whatever its age.
func TestOrphanGraceZeroRetiresAtOnce(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	manager.SetOrphanGrace(0)
	asked := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
	pendingTurn(t, manager, gateway, toolTurn([]chat.Message{userText("hello"), assistantText("ok"), userText("please read b.go")}, readTools))
	waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
}

// A request that carries the calls' own reply and goes on past it has their
// results: the session goes at once, grace or not. Waiting would only hold
// a connection of the account for results that went elsewhere.
func TestAnsweredSessionRetiredInsideTheGrace(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	asked := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
	pendingTurn(t, manager, gateway, toolTurn(append(append(slices.Clone(asked), called()...), assistantText("Done."), userText("next")), readTools))
	waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
}
