package server

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/cli"
)

// smokeStubHooks answers every turn: a get_time prompt makes the stub ask for
// the tool (the gateway renames it to the Quick alias and back), every other
// prompt answers pong. Tool results get the final text.
func smokeStubHooks(stub *gatewayStub) {
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		text, _ := payload["text"].(string)
		if strings.Contains(text, "time") {
			stub.mu.Lock()
			alias := stub.toolAlias
			stub.mu.Unlock()
			_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
				"tool_call_id": "tc-smoke",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"timezone": "UTC"}},
			}})
			return
		}
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "pong"}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 10, "output_tokens": 2}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "pong"}})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "12:00 UTC"}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 12, "output_tokens": 3}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "12:00 UTC"}})
	}
}

// The smoke command drives a real gateway over HTTP; the gateway talks to the
// in-process Quick stub. Nothing leaves the test binary.
func TestSmokeAgainstGatewayStub(t *testing.T) {
	stub := newGatewayStub(t)
	smokeStubHooks(stub)
	srv := httptest.NewServer(newGatewayServer(t, stub.srv.URL))
	defer srv.Close()

	var out bytes.Buffer
	err := cli.RunSmokeTo([]string{"-base", srv.URL, "-key", "sk-test", "-model", "quick-fast"}, &out)
	if err != nil {
		t.Fatalf("smoke failed: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"WARNING: every check sends real requests",
		"PASS models",
		"PASS key",
		"PASS chat non-stream",
		"PASS chat stream",
		"PASS messages non-stream",
		"PASS messages stream",
		"PASS count tokens",
		"PASS responses",
		"PASS tool round trip (chat)",
		"PASS tool round trip (messages)",
		"PASS bad key",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in smoke output:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "FAIL") {
		t.Fatalf("a check failed while the stub was healthy:\n%s", out.String())
	}
}

// A stream that stops before its completion events must make the run fail, not
// pass with a truncated answer.
func TestSmokeFailsOnBrokenStream(t *testing.T) {
	stub := newGatewayStub(t)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "par"}})
		_ = ws.Close()
	}
	srv := httptest.NewServer(newGatewayServer(t, stub.srv.URL))
	defer srv.Close()

	var out bytes.Buffer
	err := cli.RunSmokeTo([]string{"-base", srv.URL, "-key", "sk-test", "-model", "quick-fast", "-timeout", "30s"}, &out)
	if err == nil {
		t.Fatalf("smoke passed a broken stream:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("no FAIL line for a broken stream:\n%s", out.String())
	}
}

// Each check gets its own -timeout: a slow check does not eat the budget the
// later checks need. Two turns sleep longer than the whole timeout in sum, so
// a single shared deadline would fail the tail of the run.
func TestSmokePerCheckTimeout(t *testing.T) {
	stub := newGatewayStub(t)
	smokeStubHooks(stub)
	fast := stub.onUser
	var mu sync.Mutex
	remainingSlow := 2
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		mu.Lock()
		slow := remainingSlow > 0
		if slow {
			remainingSlow--
		}
		mu.Unlock()
		if slow {
			time.Sleep(1600 * time.Millisecond)
		}
		fast(ws, payload)
	}
	srv := httptest.NewServer(newGatewayServer(t, stub.srv.URL))
	defer srv.Close()

	var out bytes.Buffer
	start := time.Now()
	err := cli.RunSmokeTo([]string{"-base", srv.URL, "-key", "sk-test", "-model", "quick-fast", "-timeout", "2500ms"}, &out)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("smoke failed: %v\n%s", err, out.String())
	}
	if elapsed <= 2500*time.Millisecond {
		t.Fatalf("run took %s; the test needs the total to exceed one -timeout", elapsed)
	}
	if strings.Contains(out.String(), "FAIL") {
		t.Fatalf("a check failed:\n%s", out.String())
	}
}
