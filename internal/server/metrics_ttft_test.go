package server

import (
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
)

// A streamed request records when its first reply output reached the client
// and which conversation log session it joined; its follow-up turn reuses the
// session without starting it.
func TestMetricsRecordTTFTAndSession(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	requestLog, err := convlog.Open(t.TempDir(), 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		// Delays on both sides of the first delta keep ttft clearly above zero
		// and clearly below the total latency.
		time.Sleep(30 * time.Millisecond)
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hello"}})
		time.Sleep(60 * time.Millisecond)
		_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 10, "output_tokens": 4}})
		complete(ws, "Hello there")
	}

	first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,
		"messages":[{"role":"user","content":"hi"}]}`)
	if first.Code != 200 || !strings.Contains(first.Body.String(), "Hello") {
		t.Fatalf("first request failed: %d %s", first.Code, first.Body.String())
	}
	second := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,
		"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"Hello there"},{"role":"user","content":"again"}]}`)
	if second.Code != 200 {
		t.Fatalf("follow-up request failed: %d %s", second.Code, second.Body.String())
	}

	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 2 {
		t.Fatalf("expected 2 recorded requests, got %+v", recent)
	}
	turn, followUp := recent[1], recent[0]
	if turn.TTFTMs < 25 || turn.TTFTMs > turn.LatencyMs || turn.LatencyMs-turn.TTFTMs < 50 {
		t.Fatalf("ttft must cover the wait for the first delta only: ttft=%d latency=%d", turn.TTFTMs, turn.LatencyMs)
	}
	if !strings.HasPrefix(turn.SessionID, "s_") || !turn.SessionNew {
		t.Fatalf("first turn must start a session: %+v", turn)
	}
	if followUp.SessionID != turn.SessionID || followUp.SessionNew {
		t.Fatalf("follow-up must continue the session without starting it: %+v", followUp)
	}
	if followUp.TTFTMs <= 0 || followUp.TTFTMs > followUp.LatencyMs {
		t.Fatalf("follow-up ttft out of range: ttft=%d latency=%d", followUp.TTFTMs, followUp.LatencyMs)
	}
}
