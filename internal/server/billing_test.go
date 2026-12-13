package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/tokens"
)

// quickReportsItsOwnPrompt answers a turn the way Quick reports one: its own
// system prompt and tools read from the cache, a write, and the output.
func quickReportsItsOwnPrompt(ws *websocket.Conn, payload map[string]any) {
	gatewayFrame(ws, "text_delta", map[string]any{"delta": "ok"})
	gatewayFrame(ws, "turn_usage", map[string]any{
		"input_tokens": 4, "cache_read_tokens": 58000, "cache_write_tokens": 1200, "output_tokens": 7,
		"served_model_id": "us.anthropic.claude-opus-5-5",
	})
	gatewayFrame(ws, "message_complete", map[string]any{"text": "ok"})
}

func parseMessages(t *testing.T, body string) chat.Request {
	t.Helper()
	var request anthropicRequest
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	return converted
}

func jsonString(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

// A key billed locally is told, and charged, the client's own prompt as the
// gateway counts it: the system prompt its breakpoint marks is written on
// the first turn and read on the next, the rest is input, and the output is
// Quick's. Cleared, the key is billed what Quick reports again.
func TestLocalBillingBillsTheClientsPrompt(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	if err := srv.keys.SetPolicy("sk-test", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	system := `[{"type":"text","text":` + jsonString(strings.Repeat("You are a careful assistant who reads every file before changing it. ", 80)) + `,"cache_control":{"type":"ephemeral"}}]`
	first := `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[{"role":"user","content":"read main.go"}]}`
	second := `{"model":"quick-opus-5.5","max_tokens":64,"system":` + system + `,"messages":[
		{"role":"user","content":"read main.go"},{"role":"assistant","content":"ok"},{"role":"user","content":"now rename the handler"}]}`
	systemTokens := srv.counter.Request(chat.Request{System: parseMessages(t, first).System}).Total()
	if systemTokens < minCacheTokens {
		t.Fatalf("the system prompt is %d tokens, too short to cache", systemTokens)
	}
	firstTokens := srv.counter.Request(parseMessages(t, first)).Total()
	secondTokens := srv.counter.Request(parseMessages(t, second)).Total()

	for _, tc := range []struct {
		body string
		want [4]int // input, cache read, cache write, output
	}{
		{first, [4]int{firstTokens - systemTokens, 0, systemTokens, 7}},
		{second, [4]int{secondTokens - systemTokens, systemTokens, 0, 7}},
	} {
		w := postAPI(srv, "/v1/messages", tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		if got := clientUsage(t, "anthropic", false, w.Body.String()); got != tc.want {
			t.Fatalf("usage (input, cache read, cache write, output) = %v, want %v", got, tc.want)
		}
	}
	view := srv.keyLimits("sk-test")
	today := view.Today
	if today.InputTokens != int64(firstTokens+secondTokens-2*systemTokens) || today.CacheReadTokens != int64(systemTokens) ||
		today.CacheWriteTokens != int64(systemTokens) || today.OutputTokens != 14 {
		t.Fatalf("the key's usage today = %+v", today)
	}
	if view.Usage.Tokens != int64(firstTokens+secondTokens+14) {
		t.Fatalf("the key was charged %d tokens, want %d", view.Usage.Tokens, firstTokens+secondTokens+14)
	}

	if err := srv.keys.SetPolicy("sk-test", nil); err != nil {
		t.Fatal(err)
	}
	// Not the first request again: the reply cache would answer it.
	w := postAPI(srv, "/v1/messages", second)
	if got, want := clientUsage(t, "anthropic", false, w.Body.String()), [4]int{4, 58000, 1200, 7}; got != want {
		t.Fatalf("billed upstream: usage = %v, want Quick's %v", got, want)
	}
}

// With billing_mode local, a Chat Completions conversation is billed as
// OpenAI caches: nothing on the first turn, and the next one reads the
// prefix it shares with the first in steps of 128 tokens.
func TestGatewayLocalBillingCachesOpenAIPrefixes(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = quickReportsItsOwnPrompt
	cfg := *srv.conf()
	cfg.BillingMode = config.BillingLocal
	srv.cfg.Store(&cfg)
	system := jsonString(strings.Repeat("Answer in English and cite the file you read. ", 120))
	first := `{"model":"quick-opus-5.5","messages":[{"role":"system","content":` + system + `},{"role":"user","content":"read main.go"}]}`
	second := `{"model":"quick-opus-5.5","messages":[{"role":"system","content":` + system + `},{"role":"user","content":"read main.go"},
		{"role":"assistant","content":"ok"},{"role":"user","content":"now rename the handler"}]}`
	w := postAPI(srv, "/v1/chat/completions", first)
	one := clientUsage(t, "openai", false, w.Body.String())
	if one[0] < minCacheTokens || one[1] != 0 || one[2] != 0 || one[3] != 7 {
		t.Fatalf("first turn usage = %v, want only input and Quick's output", one)
	}
	w = postAPI(srv, "/v1/chat/completions", second)
	two := clientUsage(t, "openai", false, w.Body.String())
	if read := two[1]; read == 0 || read%128 != 0 || read > one[0] || read <= one[0]-128 || two[2] != 0 {
		t.Fatalf("second turn usage = %v after a first turn of %d tokens, want the shared prefix read in steps of 128", two, one[0])
	}
}

// count_tokens counts as the key is billed: the gateway's counter for a key
// billed locally, the byte estimate for any other.
func TestCountTokensFollowsTheKeysBillingMode(t *testing.T) {
	srv := newTestServer(t)
	code := "func (s *Server) handleKeyInfo(w http.ResponseWriter, r *http.Request) {\n\tif r.Method != http.MethodGet {\n\t\tw.Header().Set(\"Allow\", \"GET\")\n\t\treturn\n\t}\n\tkey := requestKey(r.Context())\n\tpolicy, usage := s.keys.Lookup(key)\n}\n"
	body := `{"model":"quick-smart","max_tokens":10,"system":"Review this code.","messages":[{"role":"user","content":` + jsonString(code) + `}]}`
	estimate := estimateInputTokens([]byte(body))
	if got := countTokens(t, srv, body); got != estimate {
		t.Fatalf("billed upstream: %d tokens, want the estimate %d", got, estimate)
	}
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{BillingMode: config.BillingLocal}); err != nil {
		t.Fatal(err)
	}
	counted := srv.counter.Request(parseMessages(t, body)).Total()
	if counted == estimate {
		t.Fatalf("the counter and the estimate agree (%d): the test cannot tell them apart", counted)
	}
	if got := countTokens(t, srv, body); got != counted {
		t.Fatalf("billed locally: %d tokens, want the counter's %d", got, counted)
	}
}

// A local bill leaves out what Quick answered the staged parts of a prompt
// with, and reports an hour's cache write in Anthropic's split.
func TestLocalBillLeavesOutStagedAcknowledgements(t *testing.T) {
	b := &billing{bill: tokens.Bill{Input: 10, CacheRead: 20, CacheWrite: 30, CacheWrite1h: 5}, commit: func() {}}
	got := b.usage(&quick.TurnUsage{InputTokens: 4, CacheReadTokens: 58000, OutputTokens: 50, StagedOutputTokens: 8, ServedModelID: "m"})
	want := quick.TurnUsage{InputTokens: 10, CacheReadTokens: 20, CacheWriteTokens: 35, CacheWrite1hTokens: 5, OutputTokens: 42, TotalTokens: 107, ServedModelID: "m"}
	if *got != want {
		t.Fatalf("billed %+v, want %+v", *got, want)
	}
	split, _ := anthropicUsage(got)["cache_creation"].(map[string]any)
	if split["ephemeral_5m_input_tokens"] != 30 || split["ephemeral_1h_input_tokens"] != 5 {
		t.Fatalf("cache_creation = %v", split)
	}
}
