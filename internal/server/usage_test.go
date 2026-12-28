package server

import (
	"encoding/json"
	"io/fs"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
	"quick2api/internal/prompts"
)

// twoModelCalls answers with the usage of two model calls, the second sent
// twice, as frames.log:78 and :115 of livetest T show them: the first wrote
// the prompt, the second read it.
func twoModelCalls(ws *websocket.Conn) {
	gatewayFrame(ws, "text_delta", map[string]any{"delta": "Hello."})
	for _, frame := range []map[string]any{
		{"cache_write_tokens": 60954, "output_tokens": 243, "cost_usd": 0.1703, "served_model_id": "us.anthropic.claude-opus-5-5"},
		{"input_tokens": 4, "cache_read_tokens": 60954, "cache_write_tokens": 435, "output_tokens": 50, "cost_usd": 0.0146},
		{"input_tokens": 4, "cache_read_tokens": 60954, "cache_write_tokens": 435, "output_tokens": 50, "cost_usd": 0.0146},
	} {
		gatewayFrame(ws, "turn_usage", frame)
	}
	gatewayFrame(ws, "message_complete", map[string]any{"text": "Hello."})
}

// The sum of twoModelCalls, the repeat left out.
const (
	callsInput  = 4
	callsRead   = 60954
	callsWrite  = 60954 + 435
	callsOutput = 243 + 50
	callsTotal  = callsInput + callsRead + callsWrite + callsOutput
	callsCost   = 0.1703 + 0.0146
)

// clientUsage reads the usage a response reports as uncached input, cache
// read, cache write and output, in the protocol's own fields.
func clientUsage(t *testing.T, protocol string, stream bool, body string) [4]int {
	t.Helper()
	var usage map[string]any
	if stream {
		for _, frame := range namedFrames(body) {
			if u, ok := frame.data["usage"].(map[string]any); ok {
				usage = u
			}
			if response, ok := frame.data["response"].(map[string]any); ok {
				if u, ok := response["usage"].(map[string]any); ok {
					usage = u
				}
			}
		}
	} else {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		usage, _ = decoded["usage"].(map[string]any)
	}
	if usage == nil {
		t.Fatalf("no usage in %s", body)
	}
	n := func(m map[string]any, key string) int { v, _ := m[key].(float64); return int(v) }
	switch protocol {
	case "anthropic":
		return [4]int{n(usage, "input_tokens"), n(usage, "cache_read_input_tokens"), n(usage, "cache_creation_input_tokens"), n(usage, "output_tokens")}
	case "responses":
		details, _ := usage["input_tokens_details"].(map[string]any)
		read, write := n(details, "cached_tokens"), n(details, "cache_write_tokens")
		return [4]int{n(usage, "input_tokens") - read - write, read, write, n(usage, "output_tokens")}
	}
	details, _ := usage["prompt_tokens_details"].(map[string]any)
	read, write := n(details, "cached_tokens"), n(details, "cache_creation_input_tokens")
	return [4]int{n(usage, "prompt_tokens") - read - write, read, write, n(usage, "completion_tokens")}
}

// Every model call of an attempt reaches the client: Quick reports each on
// its own, and the reply counts their sum in all three protocols, streamed
// or not. A repeated frame is counted once.
func TestEveryModelCallsUsageReachesTheClient(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, path, body string
		stream                     bool
	}{
		{"chat", "openai", "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`, false},
		{"chat stream", "openai", "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, true},
		{"responses", "responses", "/v1/responses", `{"model":"quick-opus-5.5","input":"hi"}`, false},
		{"responses stream", "responses", "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":"hi"}`, true},
		{"messages", "anthropic", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, false},
		{"messages stream", "anthropic", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newGatewayServer(t, stub.srv.URL)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) { twoModelCalls(ws) }
			response := postJSONTo(t, srv, tc.path, tc.body)
			if response.Code != http.StatusOK {
				t.Fatalf("%d %s", response.Code, response.Body.String())
			}
			if got, want := clientUsage(t, tc.protocol, tc.stream, response.Body.String()), [4]int{callsInput, callsRead, callsWrite, callsOutput}; got != want {
				t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, want)
			}
		})
	}
}

// requestLogLines gives srv a request log and returns a function reading the
// lines of its only session.
func requestLogLines(t *testing.T, srv *Server) func() []map[string]any {
	t.Helper()
	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { requestLog.Close() })
	srv.SetConversationLog(requestLog)
	return func() []map[string]any {
		t.Helper()
		requestLog.Flush()
		var sessions []string
		_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
				sessions = append(sessions, path)
			}
			return nil
		})
		if len(sessions) != 1 {
			t.Fatalf("expected one session file, got %v", sessions)
		}
		return readLogLines(t, sessions[0])
	}
}

// The key's charge, its usage buckets, the console's statistics and the
// request log all count the sum; the log says how many frames it came from
// and that they were summed.
func TestSummedUsageIsChargedRecordedAndLogged(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	logLines := requestLogLines(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { twoModelCalls(ws) }
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}

	if _, usage := srv.keys.Lookup("sk-test"); usage.Tokens != callsTotal {
		t.Errorf("key charge = %d tokens, want %d", usage.Tokens, callsTotal)
	}
	if today := srv.keyLimits("sk-test").Today; today.TotalTokens != callsTotal || today.CacheWriteTokens != callsWrite {
		t.Errorf("key usage today = %+v", today)
	}
	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 1 {
		t.Fatalf("expected one recorded request, got %d", len(recent))
	}
	if rec := recent[0]; rec.TotalTokens != callsTotal || rec.CacheReadTokens != callsRead || rec.CacheWriteTokens != callsWrite ||
		rec.OutputTokens != callsOutput || math.Abs(rec.CostUSD-callsCost) > 1e-9 || !strings.Contains(rec.ServedModel, "opus") {
		t.Errorf("recorded request = %+v", rec)
	}

	lines := logLines()
	ends := linesOfType(lines, "attempt_end")
	if len(ends) != 1 || ends[0]["usage_frames"] != float64(3) || ends[0]["usage_repeats"] != float64(1) || ends[0]["usage_mode"] != "summed" {
		t.Errorf("attempt_end = %v, want 3 summed usage frames with 1 repeat", ends)
	}
	turnEnds := linesOfType(lines, "turn_end")
	usage, _ := turnEnds[0]["usage"].(map[string]any)
	if usage["cache_write"] != float64(callsWrite) || usage["output"] != float64(callsOutput) {
		t.Errorf("turn_end usage = %v", usage)
	}
}

// Should Quick report a reply's model calls as a running total, the frame
// that covers the calls before it replaces them: the client is billed for
// each call once, and the log says the frames were taken as cumulative.
func TestRunningTotalUsageIsBilledOnce(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	logLines := requestLogLines(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Hello."})
		gatewayFrame(ws, "turn_usage", map[string]any{"cache_write_tokens": 60954, "output_tokens": 243, "cost_usd": 0.1703})
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": callsInput, "cache_read_tokens": callsRead, "cache_write_tokens": callsWrite,
			"output_tokens": callsOutput, "cost_usd": callsCost})
		gatewayFrame(ws, "message_complete", map[string]any{"text": "Hello."})
	}
	response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	if got, want := clientUsage(t, "openai", false, response.Body.String()), [4]int{callsInput, callsRead, callsWrite, callsOutput}; got != want {
		t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, want)
	}
	if _, usage := srv.keys.Lookup("sk-test"); usage.Tokens != callsTotal {
		t.Errorf("key charge = %d tokens, want %d", usage.Tokens, callsTotal)
	}
	if ends := linesOfType(logLines(), "attempt_end"); len(ends) != 1 || ends[0]["usage_frames"] != float64(2) || ends[0]["usage_mode"] != "cumulative" {
		t.Errorf("attempt_end = %v, want 2 usage frames taken as cumulative", ends)
	}
}

// A stop sequence cuts the reply before Quick reports its last model call:
// the usage Quick did report for a staged prompt's parts stays, only the
// cut call's output is estimated, and input never is.
func TestStopSequenceKeepsStagedUsage(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	const reply = "1, 2, 3, 4, 5, 6"
	const delivered = "1, 2, 3, 4, "
	parts := 0
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if payload["custom_prompt"] != prompts.StagingDirective {
			gatewayFrame(ws, "text_delta", map[string]any{"delta": reply})
			return
		}
		stub.mu.Lock()
		parts++
		part := parts
		stub.mu.Unlock()
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 2, "cache_read_tokens": 100 * part, "cache_write_tokens": 40, "output_tokens": 3})
		gatewayFrame(ws, "message_complete", map[string]any{"text": "OK"})
	}
	system, _ := json.Marshal(strings.Repeat("Reference note line for the staging test.\n", 4000))
	response := postJSONTo(t, srv, "/v1/messages", `{"model":"quick-fast","max_tokens":100,"stop_sequences":["5"],"system":`+string(system)+`,
		"messages":[{"role":"user","content":"count to six"}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("%d %s", response.Code, response.Body.String())
	}
	stub.mu.Lock()
	n := parts
	stub.mu.Unlock()
	if n < 1 || !strings.Contains(response.Body.String(), `"stop_reason":"stop_sequence"`) {
		t.Fatalf("expected a staged prompt ended by the stop sequence: parts=%d %s", n, response.Body.String())
	}
	got := clientUsage(t, "anthropic", false, response.Body.String())
	if want := [4]int{2 * n, 100 * n * (n + 1) / 2, 40 * n, 3*n + estimateOutputTokens(len(delivered))}; got != want {
		t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, want)
	}
}
