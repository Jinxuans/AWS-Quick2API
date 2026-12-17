package server

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
	"quick2api/internal/config"
)

// failedAttemptUsageStub answers the first turn with Quick usage and a
// retryable failure before any reply output; the second turn replies with its
// own usage. first/second are (input, cache read, cache write, output).
func failedAttemptUsageStub(t *testing.T, first, second [4]int) *gatewayStub {
	t.Helper()
	stub := newGatewayStub(t)
	var turns atomic.Int32
	usageFrame := func(counts [4]int, cost float64) map[string]any {
		return map[string]any{
			"input_tokens": counts[0], "cache_read_tokens": counts[1],
			"cache_write_tokens": counts[2], "output_tokens": counts[3],
			"cost_usd": cost, "served_model_id": "us.anthropic.claude-opus-5-5",
		}
	}
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if turns.Add(1) == 1 {
			gatewayFrame(ws, "turn_usage", usageFrame(first, 0.01))
			deliveryFailure(ws)
			return
		}
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "ok"})
		gatewayFrame(ws, "turn_usage", usageFrame(second, 0.02))
		complete(ws, "ok")
	}
	return stub
}

// A retryable failure after Quick reported usage must not lose it: the client
// response, the key's charge, the metrics and the request log all count the
// failed attempt's usage plus the attempt that answered.
func TestFailedAttemptUsageIsAddedToRequestTotal(t *testing.T) {
	stub := failedAttemptUsageStub(t, [4]int{3, 5, 7, 11}, [4]int{2, 13, 17, 19})
	srv := newGatewayServer(t, stub.srv.URL)
	logLines := requestLogLines(t, srv)

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if got, want := clientUsage(t, "openai", false, w.Body.String()), [4]int{5, 18, 24, 30}; got != want {
		t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, want)
	}
	if _, usage := srv.keys.Lookup("sk-test"); usage.Tokens != 77 {
		t.Fatalf("key charge = %d tokens, want 77", usage.Tokens)
	}
	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 1 || recent[0].TotalTokens != 77 || recent[0].OutputTokens != 30 {
		t.Fatalf("recorded request = %+v, want the failed attempt's usage added", recent)
	}

	lines := logLines()
	ends := linesOfType(lines, "attempt_end")
	if len(ends) != 2 {
		t.Fatalf("attempt_end lines = %v, want 2", ends)
	}
	first, _ := ends[0]["usage"].(map[string]any)
	if ends[0]["ok"] != false || ends[0]["retry"] != "stale_conn" || first["input"] != float64(3) || first["output"] != float64(11) {
		t.Fatalf("failed attempt_end = %v, want its usage and stale_conn retry", ends[0])
	}
	turnEnds := linesOfType(lines, "turn_end")
	if len(turnEnds) != 1 {
		t.Fatalf("turn_end lines = %v", turnEnds)
	}
	usage, _ := turnEnds[0]["usage"].(map[string]any)
	if usage["input"] != float64(5) || usage["cache_read"] != float64(18) || usage["cache_write"] != float64(24) || usage["output"] != float64(30) {
		t.Fatalf("turn_end usage = %v, want the sum of failed and answered attempts", usage)
	}
}

// A locally billed key is charged the gateway's count of the client's one
// request: the failed attempt's upstream output does not inflate it, while
// the request log's upstream usage still sums both attempts.
func TestFailedAttemptUsageDoesNotInflateLocalBilling(t *testing.T) {
	stub := failedAttemptUsageStub(t, [4]int{30, 500, 700, 11}, [4]int{20, 1300, 1700, 19})
	srv := newGatewayServer(t, stub.srv.URL)
	logLines := requestLogLines(t, srv)
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	got := clientUsage(t, "openai", false, w.Body.String())
	if got[3] != 19 {
		t.Fatalf("locally billed output = %d, want the answered reply's 19 only", got[3])
	}
	localTotal := int64(got[0] + got[1] + got[2] + got[3])
	if _, usage := srv.keys.Lookup("sk-test"); usage.Tokens != localTotal {
		t.Fatalf("key charge = %d tokens, want the local count %d", usage.Tokens, localTotal)
	}
	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 1 || recent[0].TotalTokens != 50+1800+2400+30 || !recent[0].BilledLocal ||
		recent[0].Local == nil || recent[0].Local.OutputTokens != 19 {
		t.Fatalf("recorded request = %+v, want upstream total with the local count of the answered reply", recent)
	}
	turnEnds := linesOfType(logLines(), "turn_end")
	if len(turnEnds) != 1 {
		t.Fatalf("turn_end lines = %v", turnEnds)
	}
	local, _ := turnEnds[0]["local"].(map[string]any)
	usage, _ := turnEnds[0]["usage"].(map[string]any)
	if turnEnds[0]["billed_local"] != true || local["output"] != float64(19) || usage["output"] != float64(30) {
		t.Fatalf("turn_end = %v, want upstream output 30 and billed local output 19", turnEnds[0])
	}
}
