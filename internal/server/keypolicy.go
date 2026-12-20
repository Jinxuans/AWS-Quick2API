package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"sort"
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

// requestKeyHash names the request's inference key without holding it, the
// customer a stored response or a waiting session belongs to. The console's
// playground has no key and gets "", a namespace of its own.
func requestKeyHash(ctx context.Context) string {
	key := requestKey(ctx)
	if key == "" {
		return ""
	}
	return keyDigest(key)
}

// SetKeyPolicies replaces the in-memory key policy store with one kept on
// disk and saves its usage every interval until ctx ends, then once more.
func (s *Server) SetKeyPolicies(ctx context.Context, store *apikeys.Store, interval time.Duration) {
	s.keys = store
	s.syncReservedAccounts()
	flush := func() {
		if s.handedOff() {
			return
		}
		if err := store.Flush(); err != nil {
			log.Printf("[keys] WARNING: %v", err)
		}
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				flush()
				return
			case <-ticker.C:
				flush()
			}
		}
	}()
}

// FlushKeyPolicies saves key usage not yet written, unless a successor has
// taken the file over.
func (s *Server) FlushKeyPolicies() error {
	if s.handedOff() {
		return nil
	}
	return s.keys.Flush()
}

// withKeyAuth requires an inference key its policy admits now. A turn is
// counted toward the key's daily requests only when it starts
// (serveCompletion), so a request refused as invalid or for its model is not.
func (s *Server) withKeyAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		addr := s.clientIP(r)
		now := time.Now()
		if locked, secs := s.keyFails.blocked(addr, now); locked {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			const message = "Too many requests with an invalid API key from this address; try again later."
			if anthropicRoute(r) {
				writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", message)
				return
			}
			writeOpenAIError(w, http.StatusTooManyRequests, "too_many_auth_failures", "rate_limit_error", message)
			return
		}
		key := requestAPIKey(r)
		if !keyListed(key, s.conf().APIKeys) {
			if s.keyFails.fail(addr, now) {
				hint := ""
				if ip, ok := remoteAddrIP(addr); ok && (ip.IsLoopback() || ip.IsPrivate()) {
					hint = "; if this is your reverse proxy, list it in trusted_proxies so each client is counted on its own"
				}
				log.Printf("[auth] %s locked out of /v1 for %s after %d invalid API keys%s", addr, keyAuthWindow, keyAuthMaxFailures, hint)
			}
			if anthropicRoute(r) {
				writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "Invalid or missing API key.")
				return
			}
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "authentication_error", "Invalid or missing API key.")
			return
		}
		if policy, _ := s.keys.Lookup(key); policy != nil && !s.keyIPAllowed(policy.AllowedIPs, r) {
			// The key is valid; it was sold for other networks.
			message := fmt.Sprintf("This API key may not be used from %s.", s.clientIP(r))
			if anthropicRoute(r) {
				writeAnthropicError(w, http.StatusForbidden, "permission_error", message)
				return
			}
			writeOpenAIError(w, http.StatusForbidden, "ip_not_allowed", "permission_error", message)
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
	anthropic := anthropicRoute(r)
	var limit *apikeys.LimitError
	if errors.As(err, &limit) {
		secs := int((limit.RetryAfter + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		if anthropic {
			writeAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", limit.Error())
			return
		}
		writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limit_error", limit.Error())
		return
	}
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

// anthropicRoute reports whether a path speaks Anthropic's error shape.
func anthropicRoute(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/v1/messages")
}

// keyAllowsModel reports whether the request's key may call model; requests
// without a key (the console's playground) may call any.
// keyIPAllowed reports whether the trusted-proxy-aware client address falls
// inside one of the policy's IPs or CIDRs; an empty list allows any address.
func (s *Server) keyIPAllowed(entries []string, r *http.Request) bool {
	if len(entries) == 0 {
		return true
	}
	addr, err := netip.ParseAddr(s.clientIP(r))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(entry); err == nil {
			if prefix.Contains(addr) {
				return true
			}
			continue
		}
		if ip, err := netip.ParseAddr(entry); err == nil && ip.Unmap() == addr {
			return true
		}
	}
	return false
}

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

// requestKeyView names the inference key a logged request came with, as the
// console's key list does. Revoked marks a key no longer configured, known by
// its id alone.
type requestKeyView struct {
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Masked  string `json:"masked,omitempty"`
	Revoked bool   `json:"revoked,omitempty"`
}

// loggedRequestKey finds the key a request's turn_start line names among the
// configured ones; nil when the request came with none (the console's
// playground) or was logged before keys were recorded.
func (s *Server) loggedRequestKey(events []json.RawMessage) *requestKeyView {
	for _, raw := range events {
		var line struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if json.Unmarshal(raw, &line) != nil || line.Type != "turn_start" {
			continue
		}
		if line.Key == "" {
			return nil
		}
		for _, key := range s.conf().APIKeys {
			if keyID(key) != line.Key {
				continue
			}
			view := &requestKeyView{ID: line.Key, Masked: maskKey(key)}
			if policy, _ := s.keys.Lookup(key); policy != nil {
				view.Name = policy.Name
			}
			return view
		}
		return &requestKeyView{ID: line.Key, Revoked: true}
	}
	return nil
}

// chargeKey adds the tokens a request consumed to its key's usage.
func (s *Server) chargeKey(key string, tokens int64) {
	if key != "" {
		s.keys.AddTokens(key, tokens)
	}
}

// keyUsageTotals is one period of a key's use, summed over served models.
type keyUsageTotals struct {
	Requests         int64 `json:"requests"`
	InputTokens      int64 `json:"input_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// addDays sums the days matching keep.
func addDays(days []apikeys.DayUse, keep func(day string) bool) keyUsageTotals {
	var out keyUsageTotals
	for _, d := range days {
		if !keep(d.Day) {
			continue
		}
		for _, use := range d.Models {
			if use == nil {
				continue
			}
			out.Requests += int64(use.Requests)
			out.InputTokens += use.Input
			out.CacheReadTokens += use.CacheRead
			out.CacheWriteTokens += use.CacheWrite
			out.OutputTokens += use.Output
		}
	}
	out.TotalTokens = out.InputTokens + out.CacheReadTokens + out.CacheWriteTokens + out.OutputTokens
	return out
}

// keyLimitView is one inference key's policy and usage as the console shows
// them.
type keyLimitView struct {
	Policy *apikeys.Policy `json:"policy,omitempty"`
	Usage  apikeys.Usage   `json:"usage"`
	// Blocked names the limit refusing the key now, "" when none does.
	Blocked string `json:"blocked,omitempty"`
	// Today and Month are the per-model usage totals of the direct-sale
	// report.
	Today keyUsageTotals `json:"today"`
	Month keyUsageTotals `json:"month"`
}

func (s *Server) keyLimits(key string) *keyLimitView {
	policy, usage := s.keys.Lookup(key)
	view := &keyLimitView{Policy: policy, Usage: usage}
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	month := today[:7]
	days := s.keys.UsageDays(key)
	view.Today = addDays(days, func(day string) bool { return day == today })
	view.Month = addDays(days, func(day string) bool { return strings.HasPrefix(day, month) })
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

// handleAdminKeyUsageCSV exports one inference key's daily per-model usage for
// the reporting window. It is admin-only, like the rest of /admin/*.
func (s *Server) handleAdminKeyUsageCSV(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/keys/")
	id, ok := strings.CutSuffix(rest, "/usage.csv")
	if !ok || id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	key := ""
	for _, k := range s.conf().APIKeys {
		if keyID(k) == id {
			key = k
		}
	}
	if key == "" {
		writeOpenAIError(w, http.StatusNotFound, "key_not_found", "invalid_request_error", "No inference API key has this id.")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="quick2api-key-`+id+`-usage.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	out := csv.NewWriter(w)
	_ = out.Write([]string{"day", "model", "requests", "input_tokens", "cache_read_tokens", "cache_write_tokens", "output_tokens"})
	for _, d := range s.keys.UsageDays(key) {
		models := make([]string, 0, len(d.Models))
		for model := range d.Models {
			models = append(models, model)
		}
		sort.Strings(models)
		for _, model := range models {
			use := d.Models[model]
			if use == nil {
				continue
			}
			_ = out.Write([]string{
				d.Day, model, strconv.Itoa(use.Requests),
				strconv.FormatInt(use.Input, 10), strconv.FormatInt(use.CacheRead, 10),
				strconv.FormatInt(use.CacheWrite, 10), strconv.FormatInt(use.Output, 10),
			})
		}
	}
	out.Flush()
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
		routing, cleanErr := apikeys.CleanAccountRouting(req.Policy.AccountRouting)
		if cleanErr != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_policy", "invalid_request_error", cleanErr.Error())
			return
		}
		modelRouting, cleanErr := apikeys.CleanModelAccountRouting(req.Policy.ModelAccountRouting)
		if cleanErr != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_policy", "invalid_request_error", cleanErr.Error())
			return
		}
		pools := make([]*apikeys.AccountRouting, 0, 1+len(modelRouting))
		if routing != nil {
			pools = append(pools, routing)
		}
		for i := range modelRouting {
			pools = append(pools, &modelRouting[i].AccountRouting)
		}
		s.keyPolicyMu.Lock()
		if verr := s.validateKeyRouting(key, pools); verr != nil {
			s.keyPolicyMu.Unlock()
			writeOpenAIError(w, http.StatusBadRequest, "invalid_policy", "invalid_request_error", verr.Error())
			return
		}
		req.Policy.AccountRouting = routing
		req.Policy.ModelAccountRouting = modelRouting
		err = s.keys.SetPolicy(key, req.Policy)
		s.keyPolicyMu.Unlock()
	case "clear":
		s.keyPolicyMu.Lock()
		err = s.keys.SetPolicy(key, nil)
		s.keyPolicyMu.Unlock()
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
	s.syncReservedAccounts()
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
