package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/models"
)

// apiKeyCtx carries the inference key a /v1 request authenticated with.
type apiKeyCtx struct{}

func requestKey(ctx context.Context) string {
	key, _ := ctx.Value(apiKeyCtx{}).(string)
	return key
}

// SetKeyPolicies replaces the in-memory key policy store with one kept on
// disk and saves its usage every interval until ctx ends, then once more.
func (s *Server) SetKeyPolicies(ctx context.Context, store *apikeys.Store, interval time.Duration) {
	s.keys = store
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				if err := store.Flush(); err != nil {
					log.Printf("[keys] WARNING: %v", err)
				}
				return
			case <-ticker.C:
				if err := store.Flush(); err != nil {
					log.Printf("[keys] WARNING: %v", err)
				}
			}
		}
	}()
}

// FlushKeyPolicies saves key usage not yet written.
func (s *Server) FlushKeyPolicies() error { return s.keys.Flush() }

// withKeyAuth requires an inference key its policy admits now. A turn is
// counted toward the key's daily requests only when it starts
// (serveCompletion), so a request refused as invalid or for its model is not.
func (s *Server) withKeyAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := requestAPIKey(r)
		if !keyListed(key, s.conf().APIKeys) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "authentication_error", "Invalid or missing API key.")
			return
		}
		if err := s.keys.Admit(key, false); err != nil {
			s.writeKeyLimit(w, r, err)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), apiKeyCtx{}, key)))
	}
}

// writeKeyLimit answers a request its key's policy refuses, in the error
// shape of the endpoint's protocol.
func (s *Server) writeKeyLimit(w http.ResponseWriter, r *http.Request, err error) {
	anthropic := strings.HasPrefix(r.URL.Path, "/v1/messages")
	switch {
	case errors.Is(err, apikeys.ErrExpired):
		if anthropic {
			writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusUnauthorized, "api_key_expired", "authentication_error", err.Error())
	case errors.Is(err, apikeys.ErrDailyLimit):
		w.Header().Set("Retry-After", strconv.Itoa(int(time.Until(s.keys.NextDay()).Seconds())+1))
		if anthropic {
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_error", err.Error())
	default:
		if anthropic {
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusTooManyRequests, "insufficient_quota", "insufficient_quota", err.Error())
	}
}

// keyAllowsModel reports whether the request's key may call model; requests
// without a key (the console's playground) may call any.
func (s *Server) keyAllowsModel(r *http.Request, model string) bool {
	key := requestKey(r.Context())
	return key == "" || s.keys.AllowsModel(key, model)
}

// keyAllowsTarget checks a turn's model by the ID the client sent or the
// catalog model it resolved to, so a policy may name either.
func (s *Server) keyAllowsTarget(r *http.Request, requested string, target models.ResolvedTarget) bool {
	return s.keyAllowsModel(r, requested) || s.keyAllowsModel(r, target.CanonicalID)
}

func modelNotAllowed(model string) string {
	return fmt.Sprintf("This API key may not use model %q.", model)
}

// chargeKey adds the tokens a request consumed to its key's usage.
func (s *Server) chargeKey(key string, tokens int64) {
	if key != "" {
		s.keys.AddTokens(key, tokens)
	}
}

// keyLimitView is one inference key's policy and usage as the console shows
// them.
type keyLimitView struct {
	Policy *apikeys.Policy `json:"policy,omitempty"`
	Usage  apikeys.Usage   `json:"usage"`
	// Blocked names the limit refusing the key now, "" when none does.
	Blocked string `json:"blocked,omitempty"`
}

func (s *Server) keyLimits(key string) *keyLimitView {
	policy, usage := s.keys.Lookup(key)
	view := &keyLimitView{Policy: policy, Usage: usage}
	switch err := s.keys.Admit(key, false); {
	case errors.Is(err, apikeys.ErrExpired):
		view.Blocked = "expired"
	case errors.Is(err, apikeys.ErrDailyLimit):
		view.Blocked = "daily_requests"
	case errors.Is(err, apikeys.ErrTokenQuota):
		view.Blocked = "total_tokens"
	}
	return view
}

// handleAdminKeyPolicy sets or clears one inference key's limits, or resets
// its usage. The key is named by its console id.
func (s *Server) handleAdminKeyPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID     string          `json:"id"`
		Action string          `json:"action"` // "set", "clear" or "reset_usage"
		Policy *apikeys.Policy `json:"policy"`
	}
	if err := decodeStrictJSON(r, 64<<10, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	key := ""
	for _, k := range s.conf().APIKeys {
		if keyID(k) == req.ID {
			key = k
		}
	}
	if key == "" {
		writeOpenAIError(w, http.StatusNotFound, "key_not_found", "invalid_request_error", "No inference API key has this id.")
		return
	}
	var err error
	switch req.Action {
	case "set":
		if req.Policy == nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "policy is required")
			return
		}
		err = s.keys.SetPolicy(key, req.Policy)
	case "clear":
		err = s.keys.SetPolicy(key, nil)
	case "reset_usage":
		err = s.keys.ResetUsage(key)
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", `action must be "set", "clear" or "reset_usage"`)
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_policy", "invalid_request_error", err.Error())
		return
	}
	log.Printf("[admin] API key %s: %s", req.ID, req.Action)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.keyLimits(key))
}

// filterModels drops the catalog entries the request's key may not call.
func (s *Server) filterModels(r *http.Request, data []map[string]any) []map[string]any {
	out := data[:0]
	for _, entry := range data {
		if id, _ := entry["id"].(string); s.keyAllowsModel(r, id) {
			out = append(out, entry)
		}
	}
	return out
}
