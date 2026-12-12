package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// countTokens posts a Messages body to count_tokens and returns the estimate.
func countTokens(t *testing.T, srv *Server, body string) int {
	t.Helper()
	w := serve(t, srv, http.MethodPost, "/v1/messages/count_tokens", "sk-test-secret", body, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("count_tokens = %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("x-quick2api-token-count"); got != "estimated" {
		t.Fatalf("token count header = %q, want estimated", got)
	}
	var response struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	return response.InputTokens
}

// CJK costs one token per rune and ASCII a quarter of a token per byte, so a
// Chinese system prompt is not priced like the bytes it occupies.
func TestCountTokensCJK(t *testing.T) {
	srv := newTestServer(t)
	body := `{"model":"quick-smart","max_tokens":10,"system":"你好世界","messages":[{"role":"user","content":"abc"}]}`
	if got := countTokens(t, srv, body); got != 5 {
		t.Fatalf("cjk estimate = %d, want 5 (4 runes + 1 for abc)", got)
	}
	// The same runes as JSON escapes are still runes, not bytes.
	escaped := `{"model":"quick-smart","max_tokens":10,"system":"\u4f60\u597d\u4e16\u754c","messages":[{"role":"user","content":"abc"}]}`
	if got := countTokens(t, srv, escaped); got != 5 {
		t.Fatalf("escaped cjk estimate = %d, want 5", got)
	}
}

// A code-heavy prompt is ASCII, so 400 bytes are 100 tokens regardless of how
// the JSON around them is formatted.
func TestCountTokensCodeHeavy(t *testing.T) {
	srv := newTestServer(t)
	code := strings.Repeat("a", 400)
	body := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":"` + code + `"}]}`
	if got := countTokens(t, srv, body); got != 100 {
		t.Fatalf("code estimate = %d, want 100", got)
	}
}

// Tool definitions are priced as compact JSON: the whitespace a client sends
// does not change the estimate, and the schemas do cost tokens.
func TestCountTokensTools(t *testing.T) {
	srv := newTestServer(t)
	pretty := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":"hi"}],
		"tools":[{"name":"t","description":"d","input_schema":{"type":"object","properties":{"a":{"type":"string"}}}}]}`
	compact := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"t","description":"d","input_schema":{"type":"object","properties":{"a":{"type":"string"}}}}]}`

	var buffer bytes.Buffer
	var parsed struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal([]byte(compact), &parsed); err != nil {
		t.Fatal(err)
	}
	if err := json.Compact(&buffer, parsed.Tools); err != nil {
		t.Fatal(err)
	}
	want := 1 + (buffer.Len()+3)/4 // the "hi" message plus the tools' compact JSON
	if got := countTokens(t, srv, compact); got != want {
		t.Fatalf("compact tools estimate = %d, want %d", got, want)
	}
	if got := countTokens(t, srv, pretty); got != want {
		t.Fatalf("pretty tools estimate = %d, want %d (formatting must not count)", got, want)
	}
	without := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	if got := countTokens(t, srv, without); got >= want {
		t.Fatalf("tools did not add to the estimate: %d vs %d", got, want)
	}
}

// An image is charged flat, and tool input and tool results are counted as
// content rather than ignored.
func TestCountTokensImagesAndToolBlocks(t *testing.T) {
	srv := newTestServer(t)
	image := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":[
		{"type":"text","text":"hello"},
		{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	// "hello" is 5 bytes -> 2 tokens, plus the flat image charge.
	if got := countTokens(t, srv, image); got != 2+1600 {
		t.Fatalf("image estimate = %d, want %d", got, 2+1600)
	}

	tools := `{"model":"quick-smart","max_tokens":10,"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"t","input":{"a":1}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`
	// {"a":1} is 7 bytes -> 2 tokens, "ok" is 2 bytes -> 1 token.
	if got := countTokens(t, srv, tools); got != 3 {
		t.Fatalf("tool block estimate = %d, want 3", got)
	}
}

// Fields that are not content do not move the estimate, and an unreadable body
// still answers with at least one token.
func TestCountTokensIgnoresScaffolding(t *testing.T) {
	srv := newTestServer(t)
	plain := `{"model":"quick-smart","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	noisy := `{"model":"quick-smart","max_tokens":10,"metadata":{"user_id":"` + strings.Repeat("u", 500) + `"},
		"messages":[{"role":"user","content":"hi"}],"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}`
	if countTokens(t, srv, plain) != 1 {
		t.Fatalf("plain estimate = %d, want 1", countTokens(t, srv, plain))
	}
	// The one-byte system prompt costs its own token; the 500-byte metadata does not.
	if got := countTokens(t, srv, noisy); got != 2 {
		t.Fatalf("noisy estimate = %d, want 2", got)
	}
	if got := countTokens(t, srv, `not json`); got < 1 {
		t.Fatalf("unreadable body estimate = %d, want at least 1", got)
	}
}
