//go:build soak

package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/apikeys"
)

// TestSoakMixedTraffic drives about 200 concurrent mixed requests for a
// minute against the gateway and checks that it gives everything back: no
// leaked goroutines, no held connection slots, and only well-formed bodies.
//
//	go test -tags soak -run Soak -count=1 ./internal/server
func TestSoakMixedTraffic(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().MaxConcurrentTurn = 512
	srv.setConcurrency(512)
	srv.manager.SetMaxConnectionsPerAccount(64)
	srv.manager.SetSessionTTL(time.Second)
	srv.manager.SetDormantTTL(-1)
	srv.manager.SetWarmSpare(-1)
	srv.conf().APIKeys = append(srv.conf().APIKeys, "sk-limit")
	if err := srv.keys.SetPolicy("sk-limit", &apikeys.Policy{DailyRequests: 1}); err != nil {
		t.Fatal(err)
	}

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		text, _ := payload["text"].(string)
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		switch {
		case strings.Contains(text, "toolrun"):
			_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
				"tool_call_id": "tc-" + text, "tool_name": alias, "arguments": map[string]any{"path": "x.go"},
			}})
		case strings.Contains(text, "stoprun"):
			_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "before STOP after"}})
			complete(ws, "before STOP after")
		case strings.Contains(text, "slowrun"):
			_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "slow "}})
			time.Sleep(20 * time.Millisecond)
			complete(ws, "slow reply")
		default:
			_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "ok"}})
			_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{
				"input_tokens": 10, "cache_read_tokens": 2, "output_tokens": 3,
				"served_model_id": "us.anthropic.claude-opus-5-5",
			}})
			complete(ws, "ok")
		}
	}

	httpSrv := httptest.NewServer(srv)
	defer httpSrv.Close()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
	defer client.CloseIdleConnections()

	post := func(key, path, body string, ctx context.Context) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpSrv.URL+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		return client.Do(req)
	}

	// Warm up the stub and let its per-connection goroutines settle so the
	// baseline includes the server and its idle keep-alives.
	warm, err := post("sk-test", "/v1/chat/completions", soakChatBody("warmup"), context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drain(warm)
	// The limited key may legitimately serve its one allowed request; spend
	// it here so every over-limit request below must be refused.
	limited, err := post("sk-limit", "/v1/chat/completions", soakChatBody("prime"), context.Background())
	if err != nil {
		t.Fatal(err)
	}
	drain(limited)
	runtime.GC()
	baseline := runtime.NumGoroutine()

	soakFor := 60 * time.Second
	if v := os.Getenv("SOAK_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			soakFor = time.Duration(n) * time.Second
		}
	}
	deadline := time.Now().Add(soakFor)
	var requests atomic.Int64
	stats := &soakStats{}
	errCh := make(chan error, 512)
	var wg sync.WaitGroup
	for worker := 0; worker < 200; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for round := 0; time.Now().Before(deadline); round++ {
				tag := fmt.Sprintf("w%d-%d", worker, round)
				var reqErr error
				switch (worker + round) % 9 {
				case 0:
					reqErr = expectJSON(post, "sk-test", "/v1/chat/completions", soakChatBody("hi "+tag), 0, stats)
				case 1:
					reqErr = expectSSE(post, "sk-test", "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"hi `+tag+`"}]}`, stats)
				case 2:
					reqErr = expectJSON(post, "sk-test", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi `+tag+`"}]}`, 0, stats)
				case 3:
					reqErr = expectSSE(post, "sk-test", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi `+tag+`"}]}`, stats)
				case 4:
					reqErr = expectSSE(post, "sk-test", "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":"hi `+tag+`"}`, stats)
				case 5:
					reqErr = expectJSON(post, "sk-test", "/v1/chat/completions",
						`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"toolrun `+tag+`"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`, 0, stats)
				case 6:
					resp, err := post("sk-test", "/v1/chat/completions",
						`{"model":"quick-opus-5.5","stop":["STOP"],"messages":[{"role":"user","content":"stoprun `+tag+`"}]}`, context.Background())
					if err != nil {
						reqErr = err
					} else {
						reqErr = validateJSONResponse(resp, 0, stats)
					}
				case 7:
					reqErr = expectJSON(post, "sk-limit", "/v1/chat/completions", soakChatBody("limited "+tag), http.StatusTooManyRequests, stats)
				case 8:
					reqErr = cancelMidStream(client, httpSrv.URL, tag)
				}
				requests.Add(1)
				if reqErr != nil {
					select {
					case errCh <- fmt.Errorf("%s: %w", tag, reqErr):
					default:
					}
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errCh)
	var failures []string
	for err := range errCh {
		failures = append(failures, err.Error())
	}
	if len(failures) > 0 {
		t.Fatalf("%d of %d requests failed; first: %s", len(failures), requests.Load(), failures[0])
	}

	// Everything drains: idle sessions close after their TTL, and every
	// connection slot comes back.
	client.CloseIdleConnections()
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && srv.manager.ActiveConnections() != 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if active := srv.manager.ActiveConnections(); active != 0 {
		t.Fatalf("%d connection slots still busy after the run", active)
	}
	if sessions := srv.manager.Sessions(); sessions != 0 {
		t.Fatalf("%d sessions still held after the run", sessions)
	}
	runtime.GC()
	after := runtime.NumGoroutine()
	if after > baseline+30 {
		t.Fatalf("goroutines leaked: %d before, %d after\n%s", baseline, after, stackDump())
	}
	t.Logf("soak: %d requests (ok %d, limited %d, degraded %d), goroutines %d -> %d, active connections 0",
		requests.Load(), stats.ok.Load(), stats.limited.Load(), stats.degraded.Load(), baseline, after)
	for _, line := range stats.breakdown() {
		t.Logf("soak breakdown: %s", line)
	}
}

func stackDump() string {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return string(buf[:n])
}

func soakChatBody(text string) string {
	return `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"` + text + `"}]}`
}

func drain(resp *http.Response) {
	if resp == nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// soakStats counts what the mix actually got. Degraded answers are expected
// under 200 concurrent requests; they still have to be well-formed.
type soakStats struct {
	ok       atomic.Int64
	limited  atomic.Int64
	degraded atomic.Int64

	mu    sync.Mutex
	codes map[string]int64 // "status code", or "status" when the body has none
}

var soakDegraded = map[int]bool{
	http.StatusTooManyRequests:    true,
	http.StatusBadGateway:         true,
	http.StatusServiceUnavailable: true,
	http.StatusGatewayTimeout:     true,
}

func (s *soakStats) note(code int, errCode string) {
	switch {
	case code == http.StatusOK:
		s.ok.Add(1)
	case code == http.StatusTooManyRequests:
		s.limited.Add(1)
	default:
		s.degraded.Add(1)
	}
	key := fmt.Sprintf("%d", code)
	if errCode != "" {
		key += " " + errCode
	}
	s.mu.Lock()
	if s.codes == nil {
		s.codes = make(map[string]int64)
	}
	s.codes[key]++
	s.mu.Unlock()
}

// breakdown lists the status/error-code counts, most frequent first.
func (s *soakStats) breakdown() []string {
	s.mu.Lock()
	keys := make([]string, 0, len(s.codes))
	for key := range s.codes {
		keys = append(keys, key)
	}
	s.mu.Unlock()
	sort.Slice(keys, func(i, j int) bool {
		if s.codes[keys[i]] != s.codes[keys[j]] {
			return s.codes[keys[i]] > s.codes[keys[j]]
		}
		return keys[i] < keys[j]
	})
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, fmt.Sprintf("%s x%d", key, s.codes[key]))
	}
	return out
}

// errorCodeOf reads the OpenAI/Anthropic error code from an error body.
func errorCodeOf(body []byte) string {
	var parsed struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return ""
	}
	if parsed.Error.Code != "" {
		return parsed.Error.Code
	}
	return parsed.Error.Type
}

func validateJSONResponse(resp *http.Response, wantStatus int, stats *soakStats) error {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if wantStatus != 0 {
		if resp.StatusCode != wantStatus {
			return fmt.Errorf("status %d, want %d: %s", resp.StatusCode, wantStatus, body)
		}
	} else if resp.StatusCode != http.StatusOK && !soakDegraded[resp.StatusCode] {
		return fmt.Errorf("status %d: %s", resp.StatusCode, body)
	}
	if !json.Valid(body) {
		return fmt.Errorf("invalid JSON: %s", body)
	}
	stats.note(resp.StatusCode, errorCodeOf(body))
	return nil
}

func expectJSON(post func(string, string, string, context.Context) (*http.Response, error), key, path, body string, wantStatus int, stats *soakStats) error {
	resp, err := post(key, path, body, context.Background())
	if err != nil {
		return err
	}
	return validateJSONResponse(resp, wantStatus, stats)
}

func expectSSE(post func(string, string, string, context.Context) (*http.Response, error), key, path, body string, stats *soakStats) error {
	resp, err := post(key, path, body, context.Background())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		if !soakDegraded[resp.StatusCode] || !json.Valid(raw) {
			return fmt.Errorf("status %d: %s", resp.StatusCode, raw)
		}
		stats.note(resp.StatusCode, errorCodeOf(raw))
		return nil
	}
	if err := validateSSE(raw); err != nil {
		return err
	}
	stats.note(http.StatusOK, "")
	return nil
}

// validateSSE checks every line is a comment, an event name or a data line
// whose payload is valid JSON (or [DONE]).
func validateSSE(raw []byte) error {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "":
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event: "):
		case strings.HasPrefix(line, "data: "):
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			if !json.Valid([]byte(payload)) {
				return fmt.Errorf("invalid SSE data line: %.120q", line)
			}
		default:
			return fmt.Errorf("malformed SSE line: %.120q", line)
		}
	}
	return nil
}

// cancelMidStream reads the first event of a stream and leaves, exercising
// the client-gone path.
func cancelMidStream(client *http.Client, baseURL, tag string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"slowrun `+tag+`"}]}`))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer sk-test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	reader := bufio.NewReader(resp.Body)
	_, _ = reader.ReadString('\n')
	cancel()
	_ = resp.Body.Close()
	return nil
}
