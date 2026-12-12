package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"quick2api/internal/models"
)

// onboardingKeyPlaceholder marks where a snippet wants the inference key. The
// read-only view shows it, so a page can render and copy a template without
// the secret; only an explicit copy request resolves it.
const onboardingKeyPlaceholder = "{{API_KEY}}"

// onboardingKey is one inference key resolved for the onboarding page: the id
// the console lists, its masked form and, for a copy request only, the key.
type onboardingKey struct {
	ID     string
	Masked string
	Secret string
}

// onboardingKeyByID finds a key the way the console names it: the short hash
// the policy store and the config view use.
func (s *Server) onboardingKeyByID(id string) (onboardingKey, bool) {
	if id == "" {
		return onboardingKey{}, false
	}
	for _, key := range s.conf().APIKeys {
		if keyID(key) == id {
			return onboardingKey{ID: id, Masked: maskKey(key), Secret: key}, true
		}
	}
	return onboardingKey{}, false
}

// handleAdminOnboardingRead answers the console with masked snippets: a
// placeholder stands where the key belongs, so an admin API key may call it.
func (s *Server) handleAdminOnboardingRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("key"))
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "key is required")
		return
	}
	key, ok := s.onboardingKeyByID(id)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "key_not_found", "invalid_request_error", "no such key")
		return
	}
	writeJSON(w, http.StatusOK, s.onboardingPayload(r, key, false))
}

// handleAdminOnboardingCopy resolves one key's snippets for a copy. It hands
// out the secret, so it is reachable only from a signed-in administrator: an
// admin API key is made to be pasted into scripts, not to read keys.
func (s *Server) handleAdminOnboardingCopy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	key, ok := s.onboardingKeyByID(strings.TrimSpace(req.ID))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "key_not_found", "invalid_request_error", "no such key")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.onboardingPayload(r, key, true))
}

// onboardingBaseURL is the address clients should dial: public_base_url when
// configured, else the scheme and host this request used. Forwarding headers
// are believed only from trusted_proxies, the same rule the admin cookie and
// the CSRF origin check follow (proxy.go).
func (s *Server) onboardingBaseURL(r *http.Request) string {
	if base := strings.TrimRight(strings.TrimSpace(s.conf().PublicBaseURL), "/"); base != "" {
		return base
	}
	scheme := "http"
	if s.isHTTPSRequest(r) {
		scheme = "https"
	}
	host := r.Host
	if forwarded := s.forwardedHost(r); forwarded != "" {
		host = forwarded
	}
	return scheme + "://" + host
}

// onboardingModels is the catalog as this key may call it, mirroring what
// GET /v1/models shows the key itself.
func (s *Server) onboardingModels(key string) []string {
	out := make([]string, 0, len(models.Catalog))
	for _, spec := range models.Catalog {
		if s.keys.AllowsModel(key, spec.ID) {
			out = append(out, spec.ID)
		}
	}
	return out
}

// pickOnboardingModel prefers the named tiers in order and falls back to the
// key's first allowed model, so a restricted key still gets a working snippet.
func pickOnboardingModel(allowed []string, preferred ...string) string {
	for _, want := range preferred {
		for _, have := range allowed {
			if have == want {
				return want
			}
		}
	}
	if len(allowed) > 0 {
		return allowed[0]
	}
	return ""
}

// onboardingPayload renders every client the console offers. With secret set,
// the snippets carry the key and the CC Switch link; otherwise they carry the
// placeholder and the page keeps the key masked.
func (s *Server) onboardingPayload(r *http.Request, key onboardingKey, secret bool) map[string]any {
	base := s.onboardingBaseURL(r)
	allowed := s.onboardingModels(key.Secret)
	token := onboardingKeyPlaceholder
	if secret {
		token = key.Secret
	}

	fast := pickOnboardingModel(allowed, "quick-fast")
	balanced := pickOnboardingModel(allowed, "quick-balanced")
	smart := pickOnboardingModel(allowed, "quick-smart")
	primary := pickOnboardingModel(allowed, "quick-smart", "quick-balanced", "quick-fast")

	claudeEnv := map[string]string{
		"ANTHROPIC_BASE_URL":   base,
		"ANTHROPIC_AUTH_TOKEN": token,
	}
	if smart != "" {
		claudeEnv["ANTHROPIC_DEFAULT_OPUS_MODEL"] = smart
	}
	if balanced != "" {
		claudeEnv["ANTHROPIC_DEFAULT_SONNET_MODEL"] = balanced
	}
	if fast != "" {
		claudeEnv["ANTHROPIC_DEFAULT_HAIKU_MODEL"] = fast
	}
	settings, _ := json.MarshalIndent(map[string]any{"env": claudeEnv}, "", "  ")

	codex := fmt.Sprintf(`model_provider = "quick2api"
model = %q

[model_providers.quick2api]
name = "Quick2API"
base_url = %q
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
`, primary, base+"/v1")

	snippets := map[string]any{
		"claude_code": map[string]any{
			"env":           claudeEnv,
			"settings_json": string(settings),
		},
		"codex": map[string]any{"config_toml": codex},
		"openai": map[string]any{
			"base_url": base + "/v1",
			"model":    primary,
			"api_key":  token,
		},
		"ccswitch": map[string]any{"import_url": ""},
	}
	if secret {
		snippets["ccswitch"] = map[string]any{
			"import_url": ccswitchImportURL(base, key.Secret, fast, balanced, smart),
		}
	}

	return map[string]any{
		"base_url": base,
		"key":      map[string]any{"id": key.ID, "masked": key.Masked},
		"models":   allowed,
		"snippets": snippets,
	}
}

// ccswitchImportURL builds CC Switch's provider deep link. The format is the
// one aws-quick-bridge-rs documents (GPL; only the documented URL shape is
// reused here): v1/import with resource, app, endpoint, apiKey, model and the
// per-app model overrides.
func ccswitchImportURL(base, key, fast, balanced, smart string) string {
	values := url.Values{}
	values.Set("resource", "provider")
	values.Set("app", "claude")
	values.Set("name", "Quick2API")
	values.Set("endpoint", base)
	values.Set("apiKey", key)
	values.Set("apiFormat", "anthropic")
	values.Set("icon", "aws")
	if fast != "" {
		values.Set("haikuModel", fast)
	}
	if balanced != "" {
		values.Set("sonnetModel", balanced)
	}
	if smart != "" {
		values.Set("opusModel", smart)
	}
	values.Set("notes", "Amazon Quick via quick2api; keep the gateway running.")
	return "ccswitch://v1/import?" + values.Encode()
}
