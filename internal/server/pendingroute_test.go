package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// twoAccountServer serves a pool of two accounts, a1 and a2, whose dials the
// stub tells apart by access token.
func twoAccountServer(t *testing.T, tenantURL string) *Server {
	t.Helper()
	dir := newAccountsDir(t, `{"accounts":[
		{"id":"a1","tenant_url":"`+tenantURL+`","access_token":"at1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"`+tenantURL+`","access_token":"at2","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	// No warm spare: a spare dialed on the waiting session's account would
	// route the tool results there without the pending index.
	manager.SetWarmSpare(0)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.SSEKeepAliveSec = -1
	cfg.AccountsDir = dir
	// One connection per account: the account holding the waiting session has
	// no free slot left, so the weighted pick cannot choose it.
	cfg.MaxConnectionsPerAccount = 1
	manager.SetWarmSpare(0)
	return New(cfg, store, manager)
}

// tiltTo leaves id all of the quota and the other account a sliver, so the
// weighted pick draws id about a hundred times to one. The weights are
// fractions with a 0.01 floor (auth.quotaLeft, auth.minPickWeight), so no tilt
// is certain; a test that needs a known account reads the token its dial
// carried instead. Neither account cools down, so both stay available.
func tiltTo(srv *Server, id string) {
	reset := time.Now().Add(48 * time.Hour).Unix()
	full := &auth.QuotaInfo{SessionLimit: 1000, MonthlyLimit: 1000000, MonthlyResetsAt: reset}
	sliver := &auth.QuotaInfo{
		SessionLimit: 1000, SessionUsed: 999, SessionPercent: 99,
		MonthlyLimit: 1000000, MonthlyUsed: 999999, MonthlyPercent: 99, MonthlyResetsAt: reset,
	}
	for _, account := range []struct {
		id    string
		quota *auth.QuotaInfo
	}{{"a1", sliver}, {"a2", sliver}} {
		if account.id == id {
			account.quota = full
		}
		srv.store.UpdateQuota(account.id, account.quota)
	}
}

// A request carrying tool results answers calls a session is waiting for. The
// session is found by its calls, not by the history prefix, so the sticky pick
// misses it; unless the request reaches the account holding it, the session is
// never taken and the request imports the history instead, losing the prompt
// cache the session was kept for.
func TestToolResultsReachTheSessionWaitingForThem(t *testing.T) {
	stub := newGatewayStub(t)
	srv := twoAccountServer(t, stub.srv.URL)
	defer srv.manager.Close()
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		gatewayFrame(ws, "tool_call", map[string]any{
			"tool_call_id": "tc1",
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
		})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		complete(ws, "read it")
	}

	tiltTo(srv, "a1")
	first := `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"read a.go"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`
	response := postJSONTo(t, srv, "/v1/chat/completions", first)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"tool_calls"`) {
		t.Fatalf("first turn = %d %s", response.Code, response.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) != 1 {
		t.Fatalf("the first turn dialed %v, want one connection", tokens)
	}
	// Whichever account served it holds the waiting session; the other one is
	// the account the weighted pick then prefers.
	waiting := map[string]string{"at1": "a1", "at2": "a2"}[tokens[0]]
	if waiting == "" {
		t.Fatalf("the first turn dialed an unknown token %q", tokens[0])
	}

	// The other account now outweighs the waiting one: only the pending index
	// can send the results back.
	other := map[string]string{"a1": "a2", "a2": "a1"}[waiting]
	tiltTo(srv, other)
	second := `{"model":"quick-opus-5.5","messages":[
		{"role":"user","content":"read a.go again"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"tc1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},
		{"role":"tool","tool_call_id":"tc1","content":"package main"}
		],"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`
	response = postJSONTo(t, srv, "/v1/chat/completions", second)
	if response.Code != http.StatusOK {
		t.Fatalf("second turn = %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.Choices) != 1 || body.Choices[0].Message.Content != "read it" {
		t.Fatalf("second turn = %s", response.Body.String())
	}
	stub.mu.Lock()
	tokens = append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) != 1 {
		t.Fatalf("the tool results dialed a second connection (%v): the waiting session on %s was not taken", tokens, waiting)
	}
}
