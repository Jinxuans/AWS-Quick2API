package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/models"
	"quick2api/internal/prompt"
	"quick2api/internal/quick"
)

func priorityTestServer(t *testing.T, tenantURL string) *Server {
	return priorityTestServerWithIDs(t, tenantURL, "drain", "normal")
}

func priorityTestServerWithIDs(t *testing.T, tenantURL string, ids ...string) *Server {
	t.Helper()
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, `{"id":"`+id+`","tenant_url":"`+tenantURL+`","client_id":"cid","client_secret":"csec",`+
			`"access_token":"token-`+id+`","access_token_expiry":2000000000,"refresh_token":"refresh-`+id+`",
		 "runtime":{"usage_tracked":true,"first_used_at":100}}`)
	}
	dir := newAccountsDir(t, `{"accounts":[`+strings.Join(entries, ",")+`]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	manager.SetWarmSpare(0)
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	cfg.AccountPriorityMode = config.PriorityModeSoft
	cfg.DrainSimpleEnabled = true
	cfg.DrainMaxMonthlyLeft = 150
	cfg.DrainMinRemainingUnits = 10
	cfg.PriorityHysteresisSec = 0
	srv := New(cfg, store, manager)
	srv.keepAlive = 0
	now := time.Now()
	reset := now.Add(24 * time.Hour).Unix()
	for _, id := range ids {
		if strings.HasPrefix(id, "drain") {
			store.UpdateQuota(id, &auth.QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 500, MonthlyPercent: 83, MonthlyResetsAt: reset,
				SessionLimit: 100, SessionUsed: 50, SessionPercent: 50, UpdatedAt: now.Unix(),
			})
		} else {
			store.UpdateQuota(id, &auth.QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 100, MonthlyPercent: 16, MonthlyResetsAt: reset,
				SessionLimit: 100, SessionUsed: 10, SessionPercent: 10, UpdatedAt: now.Unix(),
			})
		}
	}
	return srv
}

// The classifier is a conservative white list: only a short single user
// message with a bounded client output limit, no tools, no continuation and
// no thinking/effort qualifies.
func TestClassifySimpleRequest(t *testing.T) {
	srv := &Server{}
	cfg := config.Default()
	cfg.DrainMaxInputTokens = 4096
	cfg.DrainMaxOutputTokens = 1024
	srv.cfg.Store(&cfg)
	target := models.ResolvedTarget{ThinkingEffort: "off"}
	user := func(text string) []chat.Message {
		return []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}}}
	}
	req := func(text string, maxTokens int) chat.Request {
		return chat.Request{Messages: user(text), MaxTokens: maxTokens}
	}

	if !srv.classifySimpleRequest(target, req("hi", 64)) {
		t.Fatal("short single user request must be simple")
	}
	withSystem := req("hi", 64)
	withSystem.System = "you are helpful"
	if !srv.classifySimpleRequest(target, withSystem) {
		t.Fatal("system prompt plus a single user message must be simple")
	}

	cases := []struct {
		name string
		req  chat.Request
	}{
		{"no output limit", req("hi", 0)},
		{"output limit above max", req("hi", 2048)},
		{"input above max", req(strings.Repeat("a", 4096*4+8), 64)},
		{"tool definitions", func() chat.Request {
			r := req("hi", 64)
			r.Tools = []chat.Tool{{Name: "t", Description: "d", Schema: []byte(`{}`)}}
			return r
		}()},
		{"tool call block", func() chat.Request {
			r := req("hi", 64)
			r.Messages[0].Blocks = append(r.Messages[0].Blocks, chat.Block{Type: "tool_use", Name: "t"})
			return r
		}()},
		{"tool result block", func() chat.Request {
			r := req("hi", 64)
			r.Messages[0].Blocks = append(r.Messages[0].Blocks, chat.Block{Type: "tool_result"})
			return r
		}()},
		{"continued conversation", func() chat.Request {
			r := req("hi", 64)
			r.Continued = true
			return r
		}()},
		{"thinking requested", func() chat.Request {
			r := req("hi", 64)
			r.ThinkingRequested = true
			return r
		}()},
		{"directive present", func() chat.Request {
			r := req("hi", 64)
			r.Directive = "respond in JSON"
			return r
		}()},
		{"multi-turn history", func() chat.Request {
			r := req("hi", 64)
			r.Messages = append([]chat.Message{{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "hello"}}}}, r.Messages...)
			return r
		}()},
		{"assistant only", func() chat.Request {
			r := req("hi", 64)
			r.Messages[0].Role = "assistant"
			return r
		}()},
		{"thinking effort", func() chat.Request { return req("hi", 64) }()},
		{"request effort high", func() chat.Request {
			r := req("hi", 64)
			r.Effort = "high"
			return r
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			effortTarget := target
			if tc.name == "thinking effort" {
				effortTarget.ThinkingEffort = "high"
			}
			if srv.classifySimpleRequest(effortTarget, tc.req) {
				t.Fatalf("%s classified simple", tc.name)
			}
		})
	}

	disabled := cfg
	disabled.DrainMaxInputTokens = 0
	srv.cfg.Store(&disabled)
	if srv.classifySimpleRequest(target, req("hi", 64)) {
		t.Fatal("zero drain_max_input_tokens must disable simple classification")
	}
}

func TestProtocolThinkingRequestedFields(t *testing.T) {
	anthropicParse := func(thinking string) chat.Request {
		raw := json.RawMessage(thinking)
		req, err := parseAnthropicRequest(anthropicRequest{
			Model:     "quick-fast",
			MaxTokens: 64,
			Thinking:  raw,
			Messages:  []anthropicMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	if req := anthropicParse(`{"type":"adaptive"}`); !req.ThinkingRequested {
		t.Fatal("Anthropic adaptive thinking without budget must set ThinkingRequested")
	}
	if req := anthropicParse(`{"type":"enabled"}`); !req.ThinkingRequested {
		t.Fatal("Anthropic enabled thinking without budget must set ThinkingRequested")
	}
	if req := anthropicParse(`{"type":"disabled"}`); req.ThinkingRequested {
		t.Fatal("Anthropic disabled thinking must not set ThinkingRequested")
	}

	responsesParse := func(body string) chat.Request {
		var request responsesRequest
		if err := json.Unmarshal([]byte(body), &request); err != nil {
			t.Fatal(err)
		}
		parsed, err := parseResponsesRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.request
	}
	if req := responsesParse(`{"model":"quick-fast","max_output_tokens":64,"input":"hi","reasoning":{"summary":"auto"}}`); !req.ThinkingRequested {
		t.Fatal("Responses reasoning with only a summary must set ThinkingRequested")
	}
	if req := responsesParse(`{"model":"quick-fast","max_output_tokens":64,"input":"hi","reasoning":{"effort":"low"}}`); !req.ThinkingRequested {
		t.Fatal("Responses explicit reasoning effort must set ThinkingRequested")
	}
	if req := responsesParse(`{"model":"quick-fast","max_output_tokens":64,"input":"hi","reasoning":{"effort":"off"}}`); req.ThinkingRequested {
		t.Fatal("Responses explicit effort off must not set ThinkingRequested")
	}
}

func TestOpenAIChatThinkingRequestedFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"reasoning_effort high", `{"reasoning_effort":"high"}`, true},
		{"reasoning_effort off", `{"reasoning_effort":"off"}`, false},
		{"reasoning enabled true max zero", `{"reasoning":{"enabled":true,"max_tokens":0}}`, true},
		{"reasoning enabled false", `{"reasoning":{"enabled":false}}`, false},
		{"reasoning effort off", `{"reasoning":{"effort":"off"}}`, false},
		{"thinking enabled zero budget", `{"thinking":{"type":"enabled","budget_tokens":0}}`, true},
		{"thinking adaptive", `{"thinking":{"type":"adaptive"}}`, true},
		{"thinking disabled", `{"thinking":{"type":"disabled"}}`, false},
		{"extra_body thinking enabled zero", `{"extra_body":{"thinking":{"type":"enabled","budget_tokens":0}}}`, true},
		{"extra_body reasoning_effort high", `{"extra_body":{"reasoning_effort":"high"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request prompt.ChatCompletionRequest
			if err := json.Unmarshal([]byte(tc.body), &request); err != nil {
				t.Fatal(err)
			}
			if got := openAIChatThinkingRequested(request); got != tc.want {
				t.Fatalf("%s: openAIChatThinkingRequested = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// A simple drain request goes to the low-balance account; a continuation does
// not stick to it and returns to the ordinary pool, and an agent/tool request
// is never sent to the drain account.
func TestPriorityDrainSimpleAndContinuation(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

	simple := `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	if w := postAPI(srv, "/v1/chat/completions", simple); w.Code != http.StatusOK {
		t.Fatalf("simple request = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	first := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(first) != 1 || first[0] != "token-drain" {
		t.Fatalf("simple request must use the drain account, dialed %v", first)
	}

	continuation := `{"model":"quick-fast","max_tokens":64,"messages":[
		{"role":"user","content":"hi"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"again"}]}`
	if w := postAPI(srv, "/v1/chat/completions", continuation); w.Code != http.StatusOK {
		t.Fatalf("continuation = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) < 2 || tokens[len(tokens)-1] != "token-normal" {
		t.Fatalf("continuation must not stick to the drain account: dialed %v", tokens)
	}

	// A tool request is ordinary even with a single user message and a small
	// max_tokens.
	agent := `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"do it"}],
		"tools":[{"type":"function","function":{"name":"read","description":"read","parameters":{"type":"object","properties":{}}}}]}`
	if w := postAPI(srv, "/v1/chat/completions", agent); w.Code != http.StatusOK {
		t.Fatalf("agent request = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens = append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) < 3 || tokens[len(tokens)-1] != "token-normal" {
		t.Fatalf("agent request must not use the drain account: dialed %v", tokens)
	}
}

// Existing sticky affinity takes precedence over soft priority: a continuing
// conversation stays on its account even after that account has become a
// low-balance drain candidate.
func TestPriorityStickyAffinityBeatsDrainPolicy(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

	firstBody := `{"model":"quick-fast","max_tokens":64,"messages":[
		{"role":"user","content":"one"},
		{"role":"assistant","content":"hello"},
		{"role":"user","content":"two"}]}`
	if w := postAPI(srv, "/v1/chat/completions", firstBody); w.Code != http.StatusOK {
		t.Fatalf("first = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	firstToken := stub.tokens[len(stub.tokens)-1]
	dialsAfterFirst := stub.dials
	stub.mu.Unlock()
	stickyID := map[string]string{"token-drain": "drain", "token-normal": "normal"}[firstToken]
	if stickyID == "" {
		t.Fatalf("unknown account token %q", firstToken)
	}
	// Make the sticky account a low-balance drain candidate; the other one is
	// ordinary. The continuing conversation must still go to its affinity
	// account rather than being moved by the policy.
	for _, id := range []string{"drain", "normal"} {
		if id == stickyID {
			srv.store.UpdateQuota(id, &auth.QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 500, MonthlyPercent: 83,
				MonthlyResetsAt: time.Now().Add(24 * time.Hour).Unix(),
				SessionLimit:    100, SessionUsed: 50, SessionPercent: 50, UpdatedAt: time.Now().Unix(),
			})
		} else {
			srv.store.UpdateQuota(id, &auth.QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 100, MonthlyPercent: 16,
				MonthlyResetsAt: time.Now().Add(24 * time.Hour).Unix(),
				SessionLimit:    100, SessionUsed: 10, SessionPercent: 10, UpdatedAt: time.Now().Unix(),
			})
		}
	}
	nextBody := `{"model":"quick-fast","max_tokens":64,"messages":[
		{"role":"user","content":"one"},
		{"role":"assistant","content":"hello"},
		{"role":"user","content":"two"},
		{"role":"assistant","content":"ok"},
		{"role":"user","content":"three"}]}`
	if w := postAPI(srv, "/v1/chat/completions", nextBody); w.Code != http.StatusOK {
		t.Fatalf("continuation = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	dials := stub.dials
	stub.mu.Unlock()
	if dials != dialsAfterFirst || tokens[len(tokens)-1] != firstToken {
		t.Fatalf("sticky conversation was moved: first=%s dials=%d->%d tokens=%v", firstToken, dialsAfterFirst, dials, tokens)
	}
	srv.prom.mu.Lock()
	for key := range srv.prom.priorityPicks {
		if key.tier == auth.PriorityTierDrain && key.fallback == "sticky" {
			srv.prom.mu.Unlock()
			t.Fatalf("sticky route was reported as drain: %+v", key)
		}
	}
	drainOutcomeEvents := srv.prom.priorityEvents["drain_usage_blocked"] +
		srv.prom.priorityEvents["drain_retry"] + srv.prom.priorityEvents["drain_failure"]
	srv.prom.mu.Unlock()
	if drainOutcomeEvents != 0 {
		t.Fatalf("sticky low-balance route polluted drain outcome metrics: %d", drainOutcomeEvents)
	}
}

// usage_blocked on a drain attempt is not charged as an account fault and the
// request retries on the ordinary pool, not on another drain account. The
// outcome observation must work with conversation logging off and on.
func TestPriorityDrainUsageBlockedRetriesOnNormalPool(t *testing.T) {
	if accountFault("usage_blocked") {
		t.Fatal("usage_blocked must not be an account fault")
	}
	for _, withLog := range []bool{false, true} {
		name := "convlog_off"
		if withLog {
			name = "convlog_on"
		}
		t.Run(name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := priorityTestServerWithIDs(t, stub.srv.URL, "drain-a", "drain-b", "normal")
			var logger *convlog.Logger
			var logDir string
			if withLog {
				var err error
				logDir = t.TempDir()
				logger, err = convlog.Open(logDir, 24*time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				defer logger.Close()
				srv.SetConversationLog(logger)
			}
			const notice = "You've reached your usage limit. Check your profile for details."
			var turns int
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				turns++
				if turns == 1 {
					complete(ws, notice)
					return
				}
				complete(ws, "healthy reply")
			}
			body := `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
			w := postAPI(srv, "/v1/chat/completions", body)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "healthy reply") {
				t.Fatalf("usage_blocked retry = %d %s", w.Code, w.Body.String())
			}
			stub.mu.Lock()
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			if len(tokens) < 2 || !strings.HasPrefix(tokens[0], "token-drain-") || tokens[1] != "token-normal" {
				t.Fatalf("expected drain then normal retry, dialed %v", tokens)
			}
			srv.prom.mu.Lock()
			events := map[string]int64{}
			for event, value := range srv.prom.priorityEvents {
				events[event] = value
			}
			srv.prom.mu.Unlock()
			if events["drain_usage_blocked"] < 1 || events["drain_retry"] < 1 {
				t.Fatalf("drain observations missing with %s: %v", name, events)
			}
			if withLog {
				logger.Flush()
				var sessions []string
				_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
					if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
						sessions = append(sessions, path)
					}
					return nil
				})
				if len(sessions) != 1 {
					t.Fatalf("expected one session log, got %v", sessions)
				}
				lines := readLogLines(t, sessions[0])
				var firstDiag map[string]any
				for _, line := range linesOfType(lines, "diag") {
					if line["event"] == "priority_select" && firstDiag == nil {
						firstDiag = line
					}
				}
				if firstDiag == nil || firstDiag["n"] != float64(1) {
					t.Fatalf("first priority_select diagnostic = %v, want n=1", firstDiag)
				}
			}
		})
	}
}

// A terminal drain failure still records usage_blocked and failure metrics
// with conversation logging off.
func TestPriorityDrainTerminalFailureMetrics(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServerWithIDs(t, stub.srv.URL, "drain")
	const notice = "You've reached your usage limit. Check your profile for details."
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, notice) }
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("terminal usage_blocked = %d %s, want 429", w.Code, w.Body.String())
	}
	srv.prom.mu.Lock()
	events := map[string]int64{}
	for event, value := range srv.prom.priorityEvents {
		events[event] = value
	}
	srv.prom.mu.Unlock()
	if events["drain_usage_blocked"] != 1 || events["drain_failure"] != 1 {
		t.Fatalf("terminal drain metrics = %v, want usage_blocked=1 failure=1", events)
	}
}

// Setup-stage usage_limit is exempt from same_error_stop_count: it can rotate
// through accounts to find one that is not over quota instead of stopping as
// a repeated request-level error.
func TestPrioritySetupUsageLimitNotSameErrorStop(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 4
	cfg.SameErrorStopCount = 2
	srv.cfg.Store(&cfg)
	stub.connectErrorCode = "usage_limit"
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("usage_limit setup failure = %d %s, want 429", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials != 3 {
		t.Fatalf("usage_limit on setup rotated through %d accounts, want all 3 (not same_error stop)", dials)
	}
	srv.prom.mu.Lock()
	sameErrors := srv.prom.rotationStops["same_error"]
	srv.prom.mu.Unlock()
	if sameErrors != 0 {
		t.Fatalf("usage_limit triggered same_error stop %d times", sameErrors)
	}
}

// A saturated non-drain stock pool must make an ordinary request queue
// (PoolSaturated) rather than falling back to an unsaturated drain account.
func TestPrioritySaturatedStockQueuesInsteadOfDrain(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServerWithIDs(t, stub.srv.URL, "normal-1", "normal-2", "drain-1")
	srv.manager.SetMaxConnectionsPerAccount(1)
	hold := make(chan struct{})
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		<-hold
		complete(ws, "ok")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		close(hold)
		cancel()
	}()
	target, ok := models.Resolve("quick-fast", "")
	if !ok {
		t.Fatal("cannot resolve quick-fast")
	}
	request := chat.Request{Messages: []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "hold"}}}}}
	var firstIDs []string
	for range 2 {
		acct, _, _, err := srv.startTurn(ctx, target, request, map[string]bool{}, nil, false, false, false, true, "", nil)
		if err != nil {
			t.Fatalf("holding turn failed: %v", err)
		}
		firstIDs = append(firstIDs, acct.ID)
	}
	for _, id := range firstIDs {
		if !strings.HasPrefix(id, "normal-") {
			t.Fatalf("holding turns should occupy normal accounts, got %v", firstIDs)
		}
	}
	acct, _, _, err := srv.startTurn(ctx, target, request, map[string]bool{}, nil, false, false, false, false, "", nil)
	if err == nil || !quick.IsConnectionLimit(err) {
		t.Fatalf("saturated ordinary pick = account %q err %v, want PoolSaturated", acct.ID, err)
	}
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials != 2 {
		t.Fatalf("saturated request dialed %d times, want 2 (no drain dial)", dials)
	}
}

// Responses previous_response_id and Anthropic thinking/continuation are not
// simple one-shot requests, while an Anthropic plain short single turn is.
func TestPriorityResponsesPreviousResponseAndAnthropicClassification(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

	first := postResponses(t, srv, "sk-test", `{"model":"quick-fast","max_output_tokens":64,"input":"hi"}`)
	if first.Code != http.StatusOK {
		t.Fatalf("responses simple = %d %s", first.Code, first.Body.String())
	}
	firstID := responseIDFrom(t, first)
	stub.mu.Lock()
	if len(stub.tokens) != 1 || stub.tokens[0] != "token-drain" {
		t.Fatalf("responses simple must use drain, dialed %v", stub.tokens)
	}
	stub.mu.Unlock()
	second := postResponses(t, srv, "sk-test", `{"model":"quick-fast","max_output_tokens":64,"previous_response_id":"`+firstID+`","input":"again"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("responses continuation = %d %s", second.Code, second.Body.String())
	}
	stub.mu.Lock()
	last := stub.tokens[len(stub.tokens)-1]
	stub.mu.Unlock()
	if last != "token-normal" {
		t.Fatalf("responses previous_response_id used %s, want normal", last)
	}

	anthropicSimple := `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"anthropic simple text"}]}`
	if w := postAPI(srv, "/v1/messages", anthropicSimple); w.Code != http.StatusOK {
		t.Fatalf("anthropic simple = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	last = stub.tokens[len(stub.tokens)-1]
	stub.mu.Unlock()
	if last != "token-drain" {
		t.Fatalf("anthropic simple turn used %s, want drain", last)
	}

	anthropicThinking := `{"model":"quick-fast","max_tokens":64,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"anthropic thinking text"}]}`
	if w := postAPI(srv, "/v1/messages", anthropicThinking); w.Code != http.StatusOK {
		t.Fatalf("anthropic thinking = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	last = stub.tokens[len(stub.tokens)-1]
	stub.mu.Unlock()
	if last != "token-normal" {
		t.Fatalf("anthropic explicit thinking used %s, want normal", last)
	}

	anthropicContinuation := `{"model":"quick-fast","max_tokens":64,"messages":[
		{"role":"user","content":"anthropic first"},{"role":"assistant","content":"ok"},{"role":"user","content":"anthropic again"}]}`
	if w := postAPI(srv, "/v1/messages", anthropicContinuation); w.Code != http.StatusOK {
		t.Fatalf("anthropic continuation = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	last = stub.tokens[len(stub.tokens)-1]
	stub.mu.Unlock()
	if last != "token-normal" {
		t.Fatalf("anthropic continuation used %s, want normal", last)
	}
}

// Observe must not treat a low-balance account as an actual drain selection:
// no drain_* outcome metrics, no avoidDrain side effect on retries, and the
// pick observation reports the lifecycle tier.
func TestPriorityObserveNoDrainMetricsOrAvoidDrain(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServerWithIDs(t, stub.srv.URL, "drain", "normal")
	cfg := *srv.conf()
	cfg.AccountPriorityMode = config.PriorityModeObserve
	srv.cfg.Store(&cfg)
	srv.setPriority(cfg)
	logDir := t.TempDir()
	logger, err := convlog.Open(logDir, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer logger.Close()
	srv.SetConversationLog(logger)
	const notice = "You've reached your usage limit. Check your profile for details."
	var turns int
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		turns++
		if turns == 1 {
			complete(ws, notice)
			return
		}
		complete(ws, "healthy reply")
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"observe drain retry"}]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "healthy reply") {
		t.Fatalf("observe retry = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) < 2 || tokens[0] == tokens[1] {
		t.Fatalf("observe retry should move off the cooled account as before: %v", tokens)
	}
	srv.prom.mu.Lock()
	drainEvents := int64(0)
	for event, value := range srv.prom.priorityEvents {
		if strings.HasPrefix(event, "drain_") {
			drainEvents += value
		}
	}
	drainPicks := 0
	for key, value := range srv.prom.priorityPicks {
		if key.tier == auth.PriorityTierDrain {
			drainPicks += int(value)
		}
	}
	srv.prom.mu.Unlock()
	if drainEvents != 0 || drainPicks != 0 {
		t.Fatalf("observe polluted drain observations: events=%d picks=%d", drainEvents, drainPicks)
	}
	logger.Flush()
	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	if len(sessions) != 1 {
		t.Fatalf("expected one session log, got %v", sessions)
	}
	lines := readLogLines(t, sessions[0])
	var selects []map[string]any
	for _, line := range linesOfType(lines, "diag") {
		if line["event"] == "priority_select" {
			selects = append(selects, line)
		}
	}
	if len(selects) < 2 {
		t.Fatalf("expected two priority_select diagnostics, got %v", selects)
	}
	for i, line := range selects {
		detail, _ := line["detail"].(map[string]any)
		if detail["simple"] != true || detail["tier"] == auth.PriorityTierDrain {
			t.Fatalf("observe select %d = %v, want simple=true and no drain tier", i, line)
		}
	}
}

// A simple request may use a drain account's warm spare; usage_blocked there
// must still activate avoidDrain and count drain outcomes, so the retry moves
// to the ordinary pool.
func TestPriorityWarmSpareDrainUsageBlockedRetriesNormal(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServerWithIDs(t, stub.srv.URL, "drain", "normal")
	srv.manager.SetWarmSpare(2 * time.Minute)
	const notice = "You've reached your usage limit. Check your profile for details."
	var turns int
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		turns++
		switch turns {
		case 1:
			complete(ws, "seed")
		case 2:
			complete(ws, notice)
		default:
			complete(ws, "healthy reply")
		}
	}
	// With normal disabled the warm-spare draw has only the drain account;
	// then re-enable normal so the usage_blocked retry can find it.
	if _, _, err := srv.store.SetAccountDisabled("normal", true); err != nil {
		t.Fatal(err)
	}
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"seed spare drain"}]}`); w.Code != http.StatusOK {
		t.Fatalf("seed request = %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		ready := false
		for _, id := range srv.manager.WarmSpareAccounts() {
			if id == "drain" {
				ready = true
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("warm spare was not placed on drain: %v", srv.manager.WarmSpareAccounts())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := srv.store.SetAccountDisabled("normal", false); err != nil {
		t.Fatal(err)
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"hit drain spare"}]}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "healthy reply") {
		t.Fatalf("warm spare usage_blocked retry = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) < 3 || tokens[len(tokens)-1] != "token-normal" {
		t.Fatalf("warm spare usage_blocked did not retry on normal: dialed %v", tokens)
	}
	srv.prom.mu.Lock()
	events := map[string]int64{}
	for event, value := range srv.prom.priorityEvents {
		events[event] = value
	}
	srv.prom.mu.Unlock()
	if events["drain_usage_blocked"] < 1 || events["drain_retry"] < 1 || events["drain_selected"] < 1 {
		t.Fatalf("warm spare drain observations = %v, want selected/usage_blocked/retry", events)
	}
	if events["drain_failure"] != 0 {
		t.Fatalf("warm spare drain failure = %v, want 0", events)
	}
}

// A drain attempt whose auth refresh fails at the rotation cap terminates
// instead of retrying: it counts one drain_failure and no drain_retry.
func TestPriorityDrainAuthRefreshCapCountsFailureNotRetry(t *testing.T) {
	stub := newGatewayStub(t)
	srv := priorityTestServerWithIDs(t, stub.srv.URL, "drain", "normal")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 1
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	srv.setPriority(cfg)
	logDir, logger := attachRotationLog(t, srv)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "auth_error", "message": "ExpiredToken"})
	}
	if _, err := srv.store.SetReadOnly(); err != nil {
		t.Fatal(err)
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
		t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
	}
	srv.prom.mu.Lock()
	events := map[string]int64{}
	for event, value := range srv.prom.priorityEvents {
		events[event] = value
	}
	srv.prom.mu.Unlock()
	if events["drain_selected"] != 1 {
		t.Fatalf("drain_selected = %d, want 1 (%v)", events["drain_selected"], events)
	}
	if events["drain_retry"] != 0 {
		t.Fatalf("capped drain auth_refresh counted drain_retry = %d, want 0 (%v)", events["drain_retry"], events)
	}
	if events["drain_failure"] != 1 {
		t.Fatalf("capped drain auth_refresh counted drain_failure = %d, want 1 (%v)", events["drain_failure"], events)
	}
	if stop, _ := rotationSummaryFor(t, logDir, logger, w.Header().Get("X-Request-Id")); stop != "rotation_cap" {
		t.Fatalf("rotation_summary stop_reason = %q, want rotation_cap", stop)
	}
}

// Auto mode is zero-configuration: it keeps the conservative simple-request
// bounds even when legacy drain bounds/switches are zero/false, and a simple
// request routed to the auto drain pool still must not create sticky state.
func TestPriorityAutoModeClassifierDefaultsAndNoSticky(t *testing.T) {
	srv := &Server{}
	cfg := config.Default()
	cfg.AccountPriorityMode = config.PriorityModeAuto
	cfg.DrainSimpleEnabled = false
	cfg.DrainMaxInputTokens = 0
	cfg.DrainMaxOutputTokens = 0
	srv.cfg.Store(&cfg)
	target := models.ResolvedTarget{ThinkingEffort: "off"}
	req := chat.Request{
		Messages:  []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "hi"}}}},
		MaxTokens: 64,
	}
	if !srv.classifySimpleRequest(target, req) {
		t.Fatal("auto mode must keep default simple-request bounds when legacy settings are zero")
	}
	if !srv.simpleOneShotNoSticky(true, true) {
		t.Fatal("auto drain simple request must avoid a new sticky binding")
	}
	if srv.simpleOneShotNoSticky(true, false) || srv.simpleOneShotNoSticky(false, true) {
		t.Fatal("auto mode must only disable sticky for simple requests actually using drain")
	}
}
