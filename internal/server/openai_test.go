package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/models"
	"quick2api/internal/quick"
	"quick2api/internal/telemetry"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	dir := newAccountsDir(t, `{"accounts":[{"id":"t1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c","client_secret":"s","access_token":"at","access_token_expiry":2000000000,"refresh_token":"rt"}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test-secret"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	return New(cfg, store, mgr)
}

// writeAccountFiles stores each account of an {"accounts":[...]} literal as
// its own file (01.json, 02.json, ...) in dir, created if missing.
func writeAccountFiles(t *testing.T, dir, envelope string) {
	t.Helper()
	var doc struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(envelope), &doc); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, raw := range doc.Accounts {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i+1)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// newAccountsDir is writeAccountFiles into a new directory.
func newAccountsDir(t *testing.T, envelope string) string {
	t.Helper()
	dir := t.TempDir()
	writeAccountFiles(t, dir, envelope)
	return dir
}

func TestServerAuthModelsAndHealth(t *testing.T) {
	srv := newTestServer(t)

	// /healthz requires no auth; a remote anonymous caller learns only the status.
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK || w.Header().Get("X-Service") != "quick2api" || w.Body.String() != `{"service":"quick2api","status":"ok"}`+"\n" {
		t.Fatalf("unexpected anonymous /healthz: %d hdr=%q %s", w.Code, w.Header().Get("X-Service"), w.Body.String())
	}
	// A health check on this machine gets the detail; one a local proxy forwarded does not.
	local := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	local.RemoteAddr = "127.0.0.1:40000"
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, local)
	if !strings.Contains(w.Body.String(), `"enabled_accounts":1`) {
		t.Fatalf("loopback /healthz lacks detail: %s", w.Body.String())
	}
	local.Header.Set("X-Forwarded-For", "203.0.113.9")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, local)
	if strings.Contains(w.Body.String(), "enabled_accounts") || strings.Contains(w.Body.String(), "version") {
		t.Fatalf("forwarded /healthz leaks detail: %s", w.Body.String())
	}

	// /v1/models without key -> 401.
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", w.Code)
	}

	// /v1/models with valid Bearer key -> 200 with canonical catalog.
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-test-secret")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with key, got %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Data []struct {
			ID               string `json:"id"`
			ContextLength    int    `json:"context_length"`
			MaxOutputTokens  int    `json:"max_output_tokens"`
			SupportsToolCall bool   `json:"supports_tool_call"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 3+len(models.DefaultRoutes()) || list.Data[0].ID != "quick-fast" || list.Data[1].ID != "quick-balanced" || list.Data[2].ID != "quick-smart" {
		t.Fatalf("expected the 3 tier IDs plus the built-in routes, got %+v", list.Data)
	}
	if list.Data[0].ContextLength != models.Catalog[0].ContextWindow || list.Data[0].MaxOutputTokens != models.SafeMaxOutputTokens || !list.Data[0].SupportsToolCall {
		t.Fatalf("expected rich model metadata, got %+v", list.Data[0])
	}
	// /v1/chat/completions with unsupported model -> 400.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"nope-1","messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Authorization", "Bearer sk-test-secret")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req2)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unsupported model, got %d %s", w.Code, w.Body.String())
	}
}

func TestToOpenAIUsageIncludesCacheDetails(t *testing.T) {
	u := toOpenAIUsage(&quick.TurnUsage{
		InputTokens:      10,
		CacheReadTokens:  66000,
		CacheWriteTokens: 1400,
		OutputTokens:     25,
	})
	if u.PromptTokens != 67410 || u.CompletionTokens != 25 || u.TotalTokens != 67435 {
		t.Fatalf("unexpected usage totals: %+v", u)
	}
	if u.PromptTokensDetails == nil || u.PromptTokensDetails.CachedTokens != 66000 || u.PromptTokensDetails.CacheCreationInputTokens != 1400 {
		t.Fatalf("expected cached_tokens=66000 and cache_creation_input_tokens=1400 in the details, got %+v", u.PromptTokensDetails)
	}
	if u.CacheReadInputTokens != 66000 || u.PromptCacheHitTokens != 66000 || u.CacheCreationInputTokens != 1400 {
		t.Fatalf("expected cache aliases populated, got %+v", u)
	}
}

// A reply that only wrote the cache still reports its details: that is where
// OpenAI-format billing looks for the write.
func TestToOpenAIUsageDetailsForCacheWriteOnly(t *testing.T) {
	u := toOpenAIUsage(&quick.TurnUsage{InputTokens: 4, CacheWriteTokens: 34798, OutputTokens: 9})
	if u.PromptTokens != 34802 || u.PromptTokensDetails == nil ||
		u.PromptTokensDetails.CachedTokens != 0 || u.PromptTokensDetails.CacheCreationInputTokens != 34798 {
		t.Fatalf("cache-write-only usage: %+v details=%+v", u, u.PromptTokensDetails)
	}
	if plain := toOpenAIUsage(&quick.TurnUsage{InputTokens: 4, OutputTokens: 9}); plain.PromptTokensDetails != nil {
		t.Fatalf("no cache, no details: %+v", plain.PromptTokensDetails)
	}
}

func TestServeSSEFormatIncludeUsageAndMidStreamError(t *testing.T) {
	srv := newTestServer(t)
	srv.keepAlive = 0

	// 1. Normal SSE stream with include_usage=true
	evCh := make(chan quick.StreamEvent, 8)
	evCh <- quick.StreamEvent{Kind: "thinking_delta", Text: "plan"}
	evCh <- quick.StreamEvent{Kind: "text_delta", Text: "Hello!"}
	evCh <- quick.StreamEvent{Kind: "turn_usage", Usage: &quick.TurnUsage{InputTokens: 5, CacheReadTokens: 100, OutputTokens: 3}}
	evCh <- quick.StreamEvent{Kind: "complete"}
	close(evCh)

	w := httptest.NewRecorder()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.serveSSE(w, cancel, auth.Account{ID: "t1"}, "chatcmpl-1", 1700000000, "quick-opus-5.5", nil, true, evCh, false, false, false)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
	if len(lines) != 5 || lines[len(lines)-1] != "data: [DONE]" {
		t.Fatalf("expected 4 chunks + [DONE], got %d frames:\n%s", len(lines), w.Body.String())
	}
	// First chunk must have role=assistant, reasoning_content, logprobs=null, usage=null.
	var first map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[0], "data: ")), &first); err != nil {
		t.Fatal(err)
	}
	if _, hasUsage := first["usage"]; !hasUsage || first["usage"] != nil {
		t.Fatalf("expected usage:null on intermediate chunk when include_usage=true: %s", lines[0])
	}
	ch0 := first["choices"].([]any)[0].(map[string]any)
	if _, hasLP := ch0["logprobs"]; !hasLP || ch0["logprobs"] != nil {
		t.Fatalf("expected logprobs:null in choice: %s", lines[0])
	}
	// Final usage chunk must have empty choices and populated usage.
	var usageChunk map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lines[3], "data: ")), &usageChunk); err != nil {
		t.Fatal(err)
	}
	if len(usageChunk["choices"].([]any)) != 0 || usageChunk["usage"] == nil {
		t.Fatalf("unexpected final usage chunk: %s", lines[3])
	}

	// 2. Mid-stream error after output started must emit SSE error frame + [DONE], NOT finish_reason=stop.
	errCh := make(chan quick.StreamEvent, 4)
	errCh <- quick.StreamEvent{Kind: "text_delta", Text: "partial"}
	errCh <- quick.StreamEvent{Kind: "error", ErrorCode: "stream_idle_timeout", ErrorMsg: "stalled"}
	close(errCh)

	w2 := httptest.NewRecorder()
	srv.serveSSE(w2, cancel, auth.Account{ID: "t1"}, "chatcmpl-2", 1700000000, "quick-opus-5.5", nil, false, errCh, false, false, false)
	body2 := w2.Body.String()
	if !strings.Contains(body2, `"code":"stream_idle_timeout"`) || !strings.Contains(body2, "data: [DONE]") {
		t.Fatalf("expected SSE error frame + [DONE], got:\n%s", body2)
	}
	if strings.Contains(body2, `"finish_reason":"stop"`) {
		t.Fatalf("mid-stream error must not emit fake finish_reason=stop:\n%s", body2)
	}

	// 3. Empty upstream stream before headers must return HTTP 502 empty_stream.
	emptyCh := make(chan quick.StreamEvent, 1)
	emptyCh <- quick.StreamEvent{Kind: "complete"}
	close(emptyCh)

	w3 := httptest.NewRecorder()
	srv.serveSSE(w3, cancel, auth.Account{ID: "t1"}, "chatcmpl-3", 1700000000, "quick-opus-5.5", nil, false, emptyCh, false, false, false)
	if w3.Code != http.StatusBadGateway || !strings.Contains(w3.Body.String(), `"empty_stream"`) {
		t.Fatalf("expected 502 empty_stream, got %d %s", w3.Code, w3.Body.String())
	}

	// 4. Stale WS close before output triggers stale_conn retry without writing response.
	staleCh := make(chan quick.StreamEvent, 1)
	staleCh <- quick.StreamEvent{Kind: "error", ErrorCode: "stream_closed", ErrorMsg: "eof", Retryable: true}
	close(staleCh)

	w4 := httptest.NewRecorder()
	dir := srv.serveSSE(w4, cancel, auth.Account{ID: "t1"}, "chatcmpl-4", 1700000000, "quick-opus-5.5", nil, false, staleCh, true, false, false)
	if dir.kind != "stale_conn" || w4.Body.Len() != 0 {
		t.Fatalf("expected stale_conn retry with empty body, got dir=%+v body=%q", dir, w4.Body.String())
	}
}

func TestServeNonStreamingEmptyAndToolOnlyFormat(t *testing.T) {
	srv := newTestServer(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Empty stream -> HTTP 502 empty_stream.
	emptyCh := make(chan quick.StreamEvent, 1)
	emptyCh <- quick.StreamEvent{Kind: "complete"}
	close(emptyCh)
	w := httptest.NewRecorder()
	srv.serveNonStreaming(w, cancel, auth.Account{ID: "t1"}, "chatcmpl-ns1", 1700000000, "quick-opus-5.5", nil, emptyCh, false, false, false)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"empty_stream"`) {
		t.Fatalf("expected 502 empty_stream, got %d %s", w.Code, w.Body.String())
	}

	// 2. Structured tool call -> content=null, refusal=null, logprobs=null,
	//    finish_reason=tool_calls, no index in tool_calls.
	tcCh := make(chan quick.StreamEvent, 3)
	tcCh <- quick.StreamEvent{Kind: "tool_use", Tool: &quick.ToolUse{
		ID: "toolu_1", Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`),
	}}
	tcCh <- quick.StreamEvent{Kind: "complete"}
	close(tcCh)
	w2 := httptest.NewRecorder()
	srv.serveNonStreaming(w2, cancel, auth.Account{ID: "t1"}, "chatcmpl-ns2", 1700000000, "quick-opus-5.5", nil, tcCh, false, false, false)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d %s", w2.Code, w2.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(w2.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	choice := resp["choices"].([]any)[0].(map[string]any)
	if choice["finish_reason"] != "tool_calls" || choice["logprobs"] != nil {
		t.Fatalf("unexpected choice: %+v", choice)
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != nil || msg["refusal"] != nil {
		t.Fatalf("expected content:null and refusal:null, got %+v", msg)
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 1 {
		t.Fatalf("expected 1 tool call, got %+v", tcs)
	}
	call := tcs[0].(map[string]any)
	if call["id"] != "toolu_1" || call["type"] != "function" {
		t.Fatalf("unexpected tool call: %+v", call)
	}
	function := call["function"].(map[string]any)
	if function["name"] != "read_file" || function["arguments"] != `{"path":"a.go"}` {
		t.Fatalf("unexpected tool function: %+v", function)
	}
	if _, hasIndex := call["index"]; hasIndex {
		t.Fatalf("non-streaming message.tool_calls should not include index: %+v", call)
	}
}

func TestServeSSEKeepAliveAndPostHeaderEmptyStream(t *testing.T) {
	srv := newTestServer(t)
	srv.keepAlive = time.Second // 1s keepalive
	evCh := make(chan quick.StreamEvent, 2)
	go func() {
		time.Sleep(1150 * time.Millisecond)
		evCh <- quick.StreamEvent{Kind: "complete"}
		close(evCh)
	}()
	w := httptest.NewRecorder()
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.serveSSE(w, cancel, auth.Account{ID: "t1"}, "chatcmpl-ka", 1700000000, "quick-opus-5.5", nil, false, evCh, false, false, false)
	body := w.Body.String()
	if !strings.Contains(body, ": keep-alive\n\n") {
		t.Fatalf("expected SSE keep-alive comment, got:\n%s", body)
	}
	if !strings.Contains(body, `"empty_stream"`) || !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("expected post-header SSE empty_stream error + [DONE], got:\n%s", body)
	}
}

// A turn whose client left closes its events without a word, as its sends
// race the cancelled context: that is the client going, not an empty reply
// to blame on the account.
func TestPumpTurnReportsDepartedClientNotEmptyStream(t *testing.T) {
	srv := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	events := make(chan quick.StreamEvent)
	close(events)
	w := httptest.NewRecorder()
	dir := srv.pumpTurn(ctx, cancel, "openai_chat", "chatcmpl-gone", auth.Account{ID: "t1"}, chat.Request{}, nil, 0, events, true, true, true, false,
		newChatJSONSink(w, "chatcmpl-gone", 1700000000, "quick-opus-5.5"), nil, nil)
	if dir.status != "client_gone" || dir.httpStatus != 499 || w.Body.Len() != 0 {
		t.Fatalf("directive = %+v body=%q, want client_gone 499 and no response", dir, w.Body.String())
	}
}

func TestAdminReloadProxyProbeAndResetCooldown(t *testing.T) {
	srv := newTestServer(t)

	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"198.51.100.9"}`))
	}))
	defer echoSrv.Close()
	srv.probeURL = echoSrv.URL

	authReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-test-admin")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// 1. Update proxy with strict JSON check & redacted status response.
	w := authReq(http.MethodPost, "/admin/accounts/proxy", `{"id":"t1","proxy_url":"socks5h://u:secretpw@127.0.0.1:1080","unknown":1}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d %s", w.Code, w.Body.String())
	}
	w = authReq(http.MethodPost, "/admin/accounts/proxy", `{"id":"t1","proxy_url":"socks5h://u:secretpw@127.0.0.1:1080"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 setting proxy, got %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "secretpw") || !strings.Contains(w.Body.String(), "socks5h://127.0.0.1:1080") {
		t.Fatalf("expected redacted proxy in response: %s", w.Body.String())
	}

	// Reset back to direct so probe-proxy reaches local echoSrv.
	w = authReq(http.MethodPost, "/admin/accounts/proxy", `{"id":"t1","proxy_url":"direct"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 clearing proxy to direct, got %d %s", w.Code, w.Body.String())
	}
	w = authReq(http.MethodPost, "/admin/accounts/probe-proxy", `{"id":"t1"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"egress_ip":"198.51.100.9"`) {
		t.Fatalf("expected 200 probe-proxy with egress_ip, got %d %s", w.Code, w.Body.String())
	}

	// 2. Hot reload: add t2 on disk, POST /admin/reload picks it up cleanly.
	writeAccountFiles(t, srv.conf().AccountsDir, `{"accounts":[
		{"id":"t1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at","access_token_expiry":2000000000},
		{"id":"t2","tenant_url":"https://cell2.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at2","access_token_expiry":2000000000}
	]}`)
	w = authReq(http.MethodPost, "/admin/reload", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"t2"`) || srv.store.AccountCount() != 2 {
		t.Fatalf("expected reload to add t2, got %d count=%d body=%s", w.Code, srv.store.AccountCount(), w.Body.String())
	}

	// t2's file breaks: the reload reports it and keeps t2.
	_ = os.WriteFile(filepath.Join(srv.conf().AccountsDir, "02.json"), []byte(`{invalid`), 0o600)
	w = authReq(http.MethodPost, "/admin/reload", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"skipped":["02.json: `) || srv.store.AccountCount() != 2 {
		t.Fatalf("expected the broken file reported with the pool intact, got %d count=%d %s", w.Code, srv.store.AccountCount(), w.Body.String())
	}

	// 3. Reset cooldown clears active cooldown.
	srv.store.MarkRateLimited("t1", "rate limit test")
	w = authReq(http.MethodPost, "/admin/accounts/reset-cooldown", `{"id":"t1"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"cleared":1`) {
		t.Fatalf("expected cleared:1, got %d %s", w.Code, w.Body.String())
	}
}

func TestServeDifferentiatedCooldownRateLimitVsUsageBlocked(t *testing.T) {
	// Mock Quick tenant server serving profile/usage with exhausted monthly quota.
	usageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner, _ := json.Marshal(map[string]any{
			"monthly": map[string]any{"used": 600, "limit": 600, "percent": 100, "resets_at": time.Now().Add(4 * time.Hour).Unix()},
			"session": map[string]any{"used": 5, "limit": 100, "percent": 5},
		})
		apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "body": string(inner)})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)},
		})
	}))
	defer usageSrv.Close()

	srv := newTestServer(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. rate_limited with !canRotate -> HTTP 429 and short rate_limited cooldown (~1m).
	rlCh := make(chan quick.StreamEvent, 1)
	rlCh <- quick.StreamEvent{Kind: "rate_limited", ErrorMsg: "slow down"}
	close(rlCh)
	w1 := httptest.NewRecorder()
	srv.serveNonStreaming(w1, cancel, auth.Account{ID: "t1"}, "chatcmpl-rl", 1700000000, "quick-opus-5.5", nil, rlCh, false, false, false)
	if w1.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on non-streaming rate_limited without rotation, got %d %s", w1.Code, w1.Body.String())
	}
	st := srv.store.Statuses()[0]
	if st.CooldownKind != auth.CooldownRateLimited || st.CooldownRemainingSec > 70 {
		t.Fatalf("expected short rate_limited cooldown, got %+v", st)
	}

	// 2. usage_blocked queries profile/usage -> classifies monthly_quota (~4h) and rotates when canRotate=true.
	ubCh := make(chan quick.StreamEvent, 1)
	ubCh <- quick.StreamEvent{Kind: "usage_blocked", ErrorMsg: "limit reached"}
	close(ubCh)
	w2 := httptest.NewRecorder()
	dir := srv.serveNonStreaming(w2, cancel, auth.Account{ID: "t1", TenantURL: usageSrv.URL, AccessToken: "at"}, "chatcmpl-ub", 1700000000, "quick-opus-5.5", nil, ubCh, false, false, true)
	if dir.kind != "rotate_account" {
		t.Fatalf("expected rotate_account directive, got %+v", dir)
	}
	st = srv.store.Statuses()[0]
	if st.CooldownKind != auth.CooldownMonthlyQuota || st.CooldownRemainingSec < 3*3600 {
		t.Fatalf("expected monthly_quota cooldown >=3h, got %+v", st)
	}
}

func TestWebUIRoutesAndTelemetryEndpoints(t *testing.T) {
	srv := newTestServer(t)
	buf := telemetry.NewLogBuffer(100)
	_, _ = buf.Write([]byte("2026/11/22 03:30:00 [chat] sample info line\n"))
	_, _ = buf.Write([]byte("2026/11/22 03:30:01 [auth] refresh failed error\n"))
	srv.SetLogBuffer(buf)

	// 1. Root & /admin redirect to /admin/; unknown path stays 404.
	for _, p := range []string{"/", "/admin"} {
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/admin/" {
			t.Fatalf("expected 302 -> /admin/ for %s, got %d loc=%q", p, w.Code, w.Header().Get("Location"))
		}
	}
	w404 := httptest.NewRecorder()
	srv.ServeHTTP(w404, httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))
	if w404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown path, got %d", w404.Code)
	}

	// 2. Embedded WebUI index + CSS + JS with security headers.
	wUI := httptest.NewRecorder()
	srv.ServeHTTP(wUI, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if wUI.Code != http.StatusOK || !strings.Contains(wUI.Body.String(), "quick2api") {
		t.Fatalf("unexpected /admin/ response: %d", wUI.Code)
	}
	if wUI.Header().Get("X-Frame-Options") != "DENY" || wUI.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers on /admin/: %v", wUI.Header())
	}
	for _, asset := range []string{"/admin/assets/style.css", "/admin/assets/app.js"} {
		wa := httptest.NewRecorder()
		srv.ServeHTTP(wa, httptest.NewRequest(http.MethodGet, asset, nil))
		if wa.Code != http.StatusOK || wa.Body.Len() < 100 {
			t.Fatalf("expected embedded asset %s to load, got %d len=%d", asset, wa.Code, wa.Body.Len())
		}
	}

	// 3. /admin/metrics & /admin/logs require auth.
	for _, ep := range []string{"/admin/metrics", "/admin/logs"} {
		wu := httptest.NewRecorder()
		srv.ServeHTTP(wu, httptest.NewRequest(http.MethodGet, ep, nil))
		if wu.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 without auth on %s, got %d", ep, wu.Code)
		}
	}

	// Record one chat completion metric and verify /admin/metrics + reset.
	srv.recordChatMetrics(chatMetrics{
		id: "chatcmpl-m1", model: "quick-opus-5.5", catalogModel: "quick-smart", account: "t1", stream: true,
		started: time.Now().Add(-250 * time.Millisecond), status: "ok", httpStatus: http.StatusOK,
		usage: &quick.TurnUsage{
			InputTokens:     500,
			CacheReadTokens: 66000,
			OutputTokens:    120,
			CostUSD:         0.01,
		},
		toolCalls: 1,
	})

	authReq := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer sk-test-admin")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	wm := authReq(http.MethodGet, "/admin/metrics")
	if wm.Code != http.StatusOK || wm.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected /admin/metrics: %d cc=%q", wm.Code, wm.Header().Get("Cache-Control"))
	}
	var snap telemetry.MetricsSnapshot
	if err := json.Unmarshal(wm.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Totals.Requests != 1 || snap.Totals.ToolCallRequests != 1 || len(snap.ByModel) != 1 || snap.ByModel[0].Model != "quick-smart" {
		t.Fatalf("unexpected metrics snapshot: %+v", snap)
	}

	// Verify /admin/logs filtering + clear.
	wl := authReq(http.MethodGet, "/admin/logs?level=error")
	if wl.Code != http.StatusOK {
		t.Fatalf("unexpected /admin/logs: %d %s", wl.Code, wl.Body.String())
	}
	var logPage telemetry.LogPage
	if err := json.Unmarshal(wl.Body.Bytes(), &logPage); err != nil {
		t.Fatal(err)
	}
	if len(logPage.Entries) != 1 || logPage.Entries[0].Tag != "auth" {
		t.Fatalf("expected 1 error log entry from auth, got %+v", logPage.Entries)
	}

	if wr := authReq(http.MethodPost, "/admin/metrics/reset"); wr.Code != http.StatusOK {
		t.Fatalf("metrics reset failed: %d", wr.Code)
	}
	if wc := authReq(http.MethodPost, "/admin/logs/clear"); wc.Code != http.StatusOK {
		t.Fatalf("logs clear failed: %d", wc.Code)
	}
}

func TestAdminPasswordLoginSessionCSRFAndRateLimit(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().AdminPassword = "TestStrongPass!99"
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, srv.conf().AdminPassword)

	// 1. Unauthenticated /admin/auth/me -> 401.
	wMe := httptest.NewRecorder()
	srv.ServeHTTP(wMe, httptest.NewRequest(http.MethodGet, "/admin/auth/me", nil))
	if wMe.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /admin/auth/me, got %d", wMe.Code)
	}

	// 2. Wrong username or password -> 401.
	badLogin := func(user, pass, clientAddr string) *httptest.ResponseRecorder {
		body := `{"username":"` + user + `","password":"` + pass + `"}`
		req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("X-Forwarded-For", clientAddr)
		req.Header.Set("X-Forwarded-Proto", "https")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	if w := badLogin("admin", "TestStrongPass!99", "203.0.113.10"); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for non-root username, got %d", w.Code)
	}

	// 3. Valid root login via loopback proxy with X-Forwarded-Proto: https -> 200 + HttpOnly/Secure/SameSite=Strict cookie.
	wOK := badLogin("root", "TestStrongPass!99", "203.0.113.10")
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d %s", wOK.Code, wOK.Body.String())
	}
	cookies := wOK.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != adminSessionCookieName || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected session cookie attributes: %+v", cookies)
	}
	sessionCookie := cookies[0]

	// 4. GET /admin/status with session cookie -> 200.
	reqSt := httptest.NewRequest(http.MethodGet, "/admin/status", nil)
	reqSt.AddCookie(sessionCookie)
	wSt := httptest.NewRecorder()
	srv.ServeHTTP(wSt, reqSt)
	if wSt.Code != http.StatusOK {
		t.Fatalf("expected 200 on cookie-authed GET /admin/status, got %d", wSt.Code)
	}

	// 5. POST /admin/logs/clear with session cookie WITHOUT CSRF header -> 403; WITH CSRF header -> 200.
	reqNoCSRF := httptest.NewRequest(http.MethodPost, "/admin/logs/clear", nil)
	reqNoCSRF.AddCookie(sessionCookie)
	wNoCSRF := httptest.NewRecorder()
	srv.ServeHTTP(wNoCSRF, reqNoCSRF)
	if wNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 missing CSRF header, got %d", wNoCSRF.Code)
	}
	reqCSRF := httptest.NewRequest(http.MethodPost, "/admin/logs/clear", nil)
	reqCSRF.AddCookie(sessionCookie)
	reqCSRF.Header.Set(adminCSRFHeader, adminCSRFValue)
	withConsoleOrigin(reqCSRF)
	wCSRF := httptest.NewRecorder()
	srv.ServeHTTP(wCSRF, reqCSRF)
	if wCSRF.Code != http.StatusOK {
		t.Fatalf("expected 200 with CSRF header, got %d", wCSRF.Code)
	}

	// 6. Logout revokes session so subsequent GET -> 401.
	reqOut := httptest.NewRequest(http.MethodPost, "/admin/auth/logout", nil)
	reqOut.AddCookie(sessionCookie)
	reqOut.Header.Set(adminCSRFHeader, adminCSRFValue)
	withConsoleOrigin(reqOut)
	wOut := httptest.NewRecorder()
	srv.ServeHTTP(wOut, reqOut)
	if wOut.Code != http.StatusOK {
		t.Fatalf("logout failed: %d", wOut.Code)
	}
	reqAfter := httptest.NewRequest(http.MethodGet, "/admin/status", nil)
	reqAfter.AddCookie(sessionCookie)
	wAfter := httptest.NewRecorder()
	srv.ServeHTTP(wAfter, reqAfter)
	if wAfter.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", wAfter.Code)
	}

	// 7. Brute-force IP rate limit kicks in after maxLoginFailures -> 429.
	for i := 0; i < maxLoginFailures; i++ {
		if w := badLogin("root", "wrong", "203.0.113.99"); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, w.Code)
		}
	}
	if w := badLogin("root", "TestStrongPass!99", "203.0.113.99"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after brute-force lockout, got %d", w.Code)
	}
}

func TestAdminWebOAuthFlowAndAccountManagement(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().AdminAPIKeys = []string{"admin-secret"}
	// Login and import only accept official tenant hosts; a dead global proxy keeps the
	// post-login usage/identity probes off the network.
	deadProxyMgr, mgrErr := quick.NewManager(srv.store, "socks5h://127.0.0.1:1", false)
	if mgrErr != nil {
		t.Fatal(mgrErr)
	}
	srv.manager.Close()
	srv.manager = deadProxyMgr
	defer deadProxyMgr.Close()

	// Mock AWS sso-oidc (/client/register, /token) and the tenant's user-info.
	var gotRedirect, gotIssuer string
	userEmail := "web@example.com"
	awsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.URL.Path {
		case "/client/register":
			gotIssuer, _ = body["issuerUrl"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"clientId": "mock-client-id", "clientSecret": "mock-client-secret", "clientSecretExpiresAt": time.Now().Add(24 * time.Hour).Unix()})
		case "/token":
			if body["code"] != "auth-code-xyz" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			gotRedirect, _ = body["redirectUri"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "aoa_mock_access", "refreshToken": "aor_mock_refresh", "expiresIn": 3600})
		case "/integration/quick-work/user-info":
			_ = json.NewEncoder(w).Encode(map[string]any{"email": userEmail, "displayName": "Web User"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer awsMock.Close()
	srv.oauthBaseURL = awsMock.URL
	srv.oauthTenantBase = awsMock.URL

	postJSON := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-secret")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	type loginView struct {
		LoginID      string `json:"login_id"`
		Phase        string `json:"phase"`
		URL          string `json:"url"`
		AuthorizeURL string `json:"authorize_url"`
		Added        bool   `json:"added"`
		Account      *struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		} `json:"account"`
	}
	decodeView := func(w *httptest.ResponseRecorder) loginView {
		t.Helper()
		var v loginView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("login view %s: %v", w.Body.String(), err)
		}
		return v
	}
	// signIn runs a whole login the way a browser on another machine does:
	// open the link, paste the sign-in address, paste the consent address.
	signIn := func(body string) loginView {
		t.Helper()
		w := postJSON("/admin/oauth/login", body)
		if w.Code != http.StatusOK {
			t.Fatalf("oauth/login: %d %s", w.Code, w.Body.String())
		}
		start := decodeView(w)
		link, _ := url.Parse(start.URL)
		surface := strings.Split(link.Query().Get("qwSurface"), ":")
		if start.Phase != "login" || link.Host != "quick.aws.com" || len(surface) != 4 {
			t.Fatalf("unexpected start view %+v", start)
		}
		nonce, port := surface[1], surface[2]
		paste := func(raw string) *httptest.ResponseRecorder {
			b, _ := json.Marshal(map[string]string{"login_id": start.LoginID, "url": raw})
			return postJSON("/admin/oauth/paste", string(b))
		}
		signedIn := "http://localhost:" + port + "/callback?nonce=" + nonce + "&issuerUrl=https%3A%2F%2Fidentitycenter.amazonaws.com%2Fssoins-web&tenantUrl=https%3A%2F%2Fcell-web.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev&idcRegion=us-east-1"
		if w := paste(strings.Replace(signedIn, nonce, "stale", 1)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "oauth_paste_rejected") {
			t.Fatalf("a stale sign-in address must be refused: %d %s", w.Code, w.Body.String())
		}
		w = paste(signedIn)
		authorizing := decodeView(w)
		consent, _ := url.Parse(authorizing.AuthorizeURL)
		if w.Code != http.StatusOK || authorizing.Phase != "authorize" || consent == nil || consent.Query().Get("redirect_uri") != "http://127.0.0.1:"+port {
			t.Fatalf("sign-in paste: %d %s", w.Code, w.Body.String())
		}
		if gotIssuer != "https://identitycenter.amazonaws.com/ssoins-web" {
			t.Fatalf("client registered for issuer %q", gotIssuer)
		}
		w = paste("http://127.0.0.1:" + port + "/?code=auth-code-xyz&state=" + consent.Query().Get("state"))
		done := decodeView(w)
		if w.Code != http.StatusOK || done.Phase != "done" || done.Account == nil || gotRedirect != "http://127.0.0.1:"+port {
			t.Fatalf("consent paste: %d %s (redirect %q)", w.Code, w.Body.String(), gotRedirect)
		}
		req := httptest.NewRequest(http.MethodGet, "/admin/oauth/login?login_id="+start.LoginID, nil)
		req.Header.Set("Authorization", "Bearer admin-secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if polled := decodeView(rec); rec.Code != http.StatusOK || polled.Phase != "done" || polled.Account == nil || polled.Account.ID != done.Account.ID {
			t.Fatalf("polling the login: %d %s", rec.Code, rec.Body.String())
		}
		return done
	}

	if w := postJSON("/admin/oauth/login", `{"proxy_url":"ftp://bad:21"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid proxy_url, got %d: %s", w.Code, w.Body.String())
	}
	if w := postJSON("/admin/oauth/paste", `{"login_id":"nope","url":"code=x&state=y"}`); w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 pasting into an unknown login, got %d", w.Code)
	}

	// A new sign-in stores the account with the identity user-info reports.
	first := signIn(`{"id":"web-oauth-1"}`)
	acct, ok := srv.store.GetAccount("web-oauth-1")
	if !first.Added || !ok || acct.AccessToken != "aoa_mock_access" || acct.RefreshToken != "aor_mock_refresh" || acct.Email != userEmail ||
		acct.TenantURL != "https://cell-web.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev" || acct.IssuerURL != "https://identitycenter.amazonaws.com/ssoins-web" {
		t.Fatalf("expected the signed-in account stored, got added=%v ok=%v acct=%+v", first.Added, ok, acct)
	}
	// Signing the same account in again updates it, keeping its ID.
	again := signIn(`{}`)
	if again.Added || again.Account.ID != "web-oauth-1" || len(srv.store.Statuses()) != 2 {
		t.Fatalf("a re-login must update web-oauth-1, got %+v with %d accounts", again, len(srv.store.Statuses()))
	}

	// A login that is cancelled stays readable as failed.
	w := postJSON("/admin/oauth/login", `{}`)
	cancelled := decodeView(w)
	if w := postJSON("/admin/oauth/cancel", `{"login_id":"`+cancelled.LoginID+`"}`); w.Code != http.StatusOK || decodeView(w).Phase != "failed" {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}

	// 6. Manual JSON import adds account with proxy override and rejects missing tokens and non-official tenants.
	wBadImp := postJSON("/admin/accounts/import", `{"payload":{"id":"no-tok","tenant_url":"https://cell-imp.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"}}`)
	if wBadImp.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on import missing tokens, got %d", wBadImp.Code)
	}
	wEvilImp := postJSON("/admin/accounts/import", `{"payload":{"id":"evil","tenant_url":"https://evil.example.com","access_token":"at_evil","access_token_expiry":2000000000}}`)
	if wEvilImp.Code != http.StatusBadRequest || !strings.Contains(wEvilImp.Body.String(), "is not an Amazon Quick endpoint") {
		t.Fatalf("expected 400 on non-official tenant_url import, got %d %s", wEvilImp.Code, wEvilImp.Body.String())
	}
	wImp := postJSON("/admin/accounts/import", `{"payload":{"id":"imp-1","tenant_url":"https://cell-imp.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at_imp","access_token_expiry":2000000000},"proxy_url":"socks5h://127.0.0.1:1"}`)
	if wImp.Code != http.StatusOK {
		t.Fatalf("accounts/import failed: %d %s", wImp.Code, wImp.Body.String())
	}
	if impAcct, ok := srv.store.GetAccount("imp-1"); !ok || impAcct.ProxyURL != "socks5h://127.0.0.1:1" {
		t.Fatalf("expected imported account with proxy override, got ok=%v acct=%+v", ok, impAcct)
	}

	// Files import together: an old accounts.json envelope (one account
	// without an ID) and another tool's single-account file.
	wFiles := postJSON("/admin/accounts/import", `{"files":[
		{"name":"accounts.json","payload":{"accounts":[
			{"id":"old-1","email":"old1@example.com","tenant_url":"https://cell-imp.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at_o1","access_token_expiry":2000000000},
			{"email":"old2@example.com","tenant_url":"https://cell-imp.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","refresh_token":"rt_o2"}]}},
		{"name":"kirox@example.com.json","payload":{"id":"arn:aws:quicksight:us-east-1:1:user/default/kirox@example.com","email":"kirox@example.com","account_name":"x","tenant_url":"https://cell-imp.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at_k","access_token_expiry":2000000000}}
	]}`)
	if wFiles.Code != http.StatusOK || !strings.Contains(wFiles.Body.String(), `"added":["old-1","account-`) {
		t.Fatalf("file import failed: %d %s", wFiles.Code, wFiles.Body.String())
	}
	if _, ok := srv.store.GetAccount("arn:aws:quicksight:us-east-1:1:user/default/kirox@example.com"); !ok {
		t.Fatal("the single-account file was not imported")
	}
	if _, err := os.Stat(filepath.Join(srv.conf().AccountsDir, "old1@example.com__old-1.json")); err != nil {
		t.Fatalf("imported account not stored as email__id.json: %v", err)
	}
	wBadFile := postJSON("/admin/accounts/import", `{"files":[{"name":"broken.json","payload":{"id":"b"}}]}`)
	if wBadFile.Code != http.StatusBadRequest || !strings.Contains(wBadFile.Body.String(), "broken.json") {
		t.Fatalf("a bad file must be named in the error, got %d %s", wBadFile.Code, wBadFile.Body.String())
	}

	// 7. Toggle disable/enable and delete via admin API.
	if wTog := postJSON("/admin/accounts/toggle", `{"id":"imp-1","disabled":true}`); wTog.Code != http.StatusOK {
		t.Fatalf("toggle disable failed: %d %s", wTog.Code, wTog.Body.String())
	}
	if impAcct, _ := srv.store.GetAccount("imp-1"); !impAcct.Disabled {
		t.Fatalf("expected imp-1 to be disabled")
	}
	if wDel := postJSON("/admin/accounts/delete", `{"id":"imp-1"}`); wDel.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", wDel.Code, wDel.Body.String())
	}
	if _, ok := srv.store.GetAccount("imp-1"); ok {
		t.Fatalf("expected imp-1 removed from store")
	}
	if wDel404 := postJSON("/admin/accounts/delete", `{"id":"imp-1"}`); wDel404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing account, got %d", wDel404.Code)
	}
}

func TestServeRetryableTransientAuthOverflowAndImageDedup(t *testing.T) {
	srv := newTestServer(t)
	srv.keepAlive = 0
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Transient InternalFailure before output retries on a fresh session at once.
	trCh := make(chan quick.StreamEvent, 1)
	trCh <- quick.StreamEvent{Kind: "error", ErrorCode: "InternalFailure", ErrorMsg: "Failed to deliver message", Retryable: true}
	close(trCh)
	w1 := httptest.NewRecorder()
	dir := srv.serveSSE(w1, cancel, auth.Account{ID: "t1"}, "chatcmpl-tr", 1700000000, "quick-opus-5.5", nil, false, trCh, true, true, false)
	if dir.kind != "stale_conn" || dir.backoff != 0 || w1.Body.Len() != 0 {
		t.Fatalf("expected an immediate stale_conn retry for InternalFailure, got dir=%+v body=%q", dir, w1.Body.String())
	}

	// 2. Mid-WS auth_error before headers triggers auth_refresh retry.
	authCh := make(chan quick.StreamEvent, 1)
	authCh <- quick.StreamEvent{Kind: "error", ErrorCode: "auth_error", ErrorMsg: "ExpiredToken"}
	close(authCh)
	w2 := httptest.NewRecorder()
	dir = srv.serveNonStreaming(w2, cancel, auth.Account{ID: "t1"}, "chatcmpl-auth", 1700000000, "quick-opus-5.5", nil, authCh, true, true, false)
	if dir.kind != "auth_refresh" || w2.Body.Len() != 0 {
		t.Fatalf("expected auth_refresh directive, got dir=%+v body=%q", dir, w2.Body.String())
	}

	// 3. Upstream context_overflow maps cleanly to HTTP 400 context_length_exceeded.
	ovCh := make(chan quick.StreamEvent, 1)
	ovCh <- quick.StreamEvent{Kind: "error", ErrorCode: "context_overflow", ErrorMsg: "context window exceeded"}
	close(ovCh)
	w3 := httptest.NewRecorder()
	dir = srv.serveSSE(w3, cancel, auth.Account{ID: "t1"}, "chatcmpl-ov", 1700000000, "quick-opus-5.5", nil, false, ovCh, true, true, false)
	if w3.Code != http.StatusBadRequest || !strings.Contains(w3.Body.String(), `"context_length_exceeded"`) || dir.kind != "" {
		t.Fatalf("expected 400 context_length_exceeded, got code=%d dir=%+v body=%s", w3.Code, dir, w3.Body.String())
	}
}

// serveSSE and serveNonStreaming keep the retired signatures so the existing
// rendering tests exercise the new sinks through pumpTurn.
func (s *Server) serveSSE(
	w http.ResponseWriter,
	cancel context.CancelFunc,
	acct auth.Account,
	id string,
	created int64,
	model string,
	stops []string,
	includeUsage bool,
	events <-chan quick.StreamEvent,
	canRetryStale bool,
	canRetryAuth bool,
	canRotate bool,
) retryDirective {
	return s.pumpTurn(context.Background(), cancel, "openai_chat", id, acct, chat.Request{}, stops, 0, events, canRetryStale, canRetryAuth, canRotate, false, newChatStreamSink(newSSEWriter(w), id, created, model, includeUsage), nil, nil)
}

func (s *Server) serveNonStreaming(
	w http.ResponseWriter,
	cancel context.CancelFunc,
	acct auth.Account,
	id string,
	created int64,
	model string,
	stops []string,
	events <-chan quick.StreamEvent,
	canRetryStale bool,
	canRetryAuth bool,
	canRotate bool,
) retryDirective {
	return s.pumpTurn(context.Background(), cancel, "openai_chat", id, acct, chat.Request{}, stops, 0, events, canRetryStale, canRetryAuth, canRotate, false, newChatJSONSink(w, id, created, model), nil, nil)
}
