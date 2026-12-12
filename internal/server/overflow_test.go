package server

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// anthropicTooLong is the exact text Claude Code matches to start
// auto-compaction. A different wording silently leaves it stuck.
var anthropicTooLong = regexp.MustCompile(`^prompt is too long: (\d+) tokens > (\d+) maximum$`)

// A request too large to stage is a client mistake, and each protocol names
// it in its own terms: Anthropic's fixed wording above, OpenAI's context
// length error.
func TestContextOverflowErrorText(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = -1
	big := strings.Repeat("A", 1_500_000)

	anthropic := postAPI(srv, "/v1/messages",
		`{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"`+big+`"}]}`)
	if anthropic.Code != http.StatusBadRequest {
		t.Fatalf("anthropic: got %d %s, want 400", anthropic.Code, anthropic.Body.String())
	}
	var aBody struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(anthropic.Body.Bytes(), &aBody); err != nil {
		t.Fatalf("anthropic: %v in %s", err, anthropic.Body.String())
	}
	if aBody.Type != "error" || aBody.Error.Type != "invalid_request_error" {
		t.Fatalf("anthropic: wrong error shape: %s", anthropic.Body.String())
	}
	m := anthropicTooLong.FindStringSubmatch(aBody.Error.Message)
	if m == nil {
		t.Fatalf("anthropic: message %q does not match %s", aBody.Error.Message, anthropicTooLong)
	}
	tokens, _ := strconv.Atoi(m[1])
	limit, _ := strconv.Atoi(m[2])
	if tokens <= limit {
		t.Fatalf("anthropic: message must report more tokens than the maximum: %q", aBody.Error.Message)
	}

	openai := postAPI(srv, "/v1/chat/completions",
		`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"`+big+`"}]}`)
	if openai.Code != http.StatusBadRequest {
		t.Fatalf("openai: got %d %s, want 400", openai.Code, openai.Body.String())
	}
	var oBody struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(openai.Body.Bytes(), &oBody); err != nil {
		t.Fatalf("openai: %v in %s", err, openai.Body.String())
	}
	if oBody.Error.Type != "invalid_request_error" || oBody.Error.Code != "context_length_exceeded" {
		t.Fatalf("openai: wrong error shape: %s", openai.Body.String())
	}
	want := "This model's maximum context length is " + m[2] + " tokens. However, your messages resulted in " + m[1] + " tokens."
	if oBody.Error.Message != want {
		t.Fatalf("openai: message %q, want %q", oBody.Error.Message, want)
	}
}
