package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type anthropicErrorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeAnthropicError(t *testing.T, w *httptest.ResponseRecorder) anthropicErrorBody {
	t.Helper()
	var body anthropicErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("not an Anthropic error body: %v in %s", err, w.Body.String())
	}
	return body
}

// Every error answered before the handler runs uses Anthropic's shape on
// /v1/messages: the key, the method, an oversized body and the update drain.
func TestAnthropicPreHandlerErrorsUseAnthropicShape(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().MaxBodyMB = 1

	t.Run("invalid key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer wrong-key")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		body := decodeAnthropicError(t, w)
		if w.Code != http.StatusUnauthorized || body.Type != "error" || body.Error.Type != "authentication_error" {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), `"code"`) {
			t.Fatalf("an Anthropic body has no code field: %s", w.Body.String())
		}
	})

	t.Run("method", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		body := decodeAnthropicError(t, w)
		if w.Code != http.StatusMethodNotAllowed || body.Error.Type != "invalid_request_error" {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("oversized body", func(t *testing.T) {
		big := strings.Repeat("a", (1<<20)+1)
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(big))
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		body := decodeAnthropicError(t, w)
		if w.Code != http.StatusRequestEntityTooLarge || body.Error.Type != "request_too_large" {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
	})

	t.Run("update drain", func(t *testing.T) {
		srv.update.draining.Store(true)
		t.Cleanup(func() { srv.update.draining.Store(false) })
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		body := decodeAnthropicError(t, w)
		if w.Code != http.StatusServiceUnavailable || body.Type != "error" || body.Error.Type != "api_error" || w.Header().Get("Retry-After") == "" {
			t.Fatalf("got %d %s", w.Code, w.Body.String())
		}
	})
}
