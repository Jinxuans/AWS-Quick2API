package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/models"
	"quick2api/internal/netproxy"
	"quick2api/internal/quick"
	"quick2api/internal/replycache"
	"quick2api/internal/telemetry"
	"quick2api/internal/webui"
)

// Server serves OpenAI-compatible HTTP endpoints backed by Amazon Quick.
type Server struct {
	// cfg is the running configuration; the console swaps it whole
	// (config_admin.go), so a request reads one snapshot via conf().
	cfg       atomic.Pointer[config.Config]
	store     *auth.Store
	manager   *quick.Manager
	metrics   *telemetry.Metrics
	health    *telemetry.HealthWindow // upstream health from recent requests
	keys      *apikeys.Store          // inference key limits and usage
	logs      *telemetry.LogBuffer
	adminAuth *adminAuthManager
	webLogins *webLogins                    // console sign-ins (oauth_admin.go)
	sem       atomic.Pointer[chan struct{}] // max_concurrent_turns
	mux       *http.ServeMux
	convlog   *convlog.Logger // nil when conversation logging is off
	probeURL  string          // fixed HTTPS IP echo endpoint (overridable in unit tests)
	// oauthBaseURL and oauthTenantBase point sign-in calls at mocks in tests.
	oauthBaseURL    string
	oauthTenantBase string
	served          servedModels      // model Quick last reported per region and agent mode
	skillOps        busyAccounts      // accounts with a built-in skill action running
	skillSweep      *cloudSkillsQueue // worked only while cloud_skills_auto_disable is on
	// configPath is the file the console edits; configMu serializes edits.
	configPath string
	configMu   sync.Mutex
	// usagePath is the file the statistics are saved to (usagestate.go);
	// empty until EnableUsageState.
	usagePath string
	// update is the console's self-update state (update.go).
	update updateState
	// replies answers repeated short requests from memory (replycache.go).
	replies *replycache.Cache
}

// New creates a configured HTTP handler.
func New(cfg config.Config, store *auth.Store, manager *quick.Manager) *Server {
	adminPass, _ := cfg.EnsureAdminPassword()
	s := &Server{
		store:      store,
		manager:    manager,
		metrics:    telemetry.NewMetrics(),
		health:     telemetry.NewHealthWindow(),
		keys:       apikeys.NewMemory(),
		logs:       telemetry.NewLogBuffer(1000),
		adminAuth:  newAdminAuthManager(config.AdminUsername, adminPass),
		webLogins:  newWebLogins(),
		mux:        http.NewServeMux(),
		probeURL:   "https://api.ipify.org?format=json",
		skillSweep: newCloudSkillsQueue(),
		replies:    replycache.New(),
		configPath: "config.yaml",
	}
	s.cfg.Store(&cfg)
	s.applyReplyCache(cfg)
	s.update.restart = make(chan struct{})
	s.setConcurrency(cfg.MaxConcurrentTurn)
	store.SetQuotaObserver(s.observeQuota)
	uiHandler := webui.Handler()
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/admin/", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	s.mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusFound)
	})
	s.mux.Handle("/admin/", uiHandler)
	s.mux.HandleFunc("/admin/auth/login", s.handleAdminAuthLogin)
	s.mux.HandleFunc("/admin/auth/logout", s.handleAdminAuthLogout)
	s.mux.HandleFunc("/admin/auth/me", s.handleAdminAuthMe)
	s.mux.HandleFunc("/healthz", s.handleHealth)
	// A key's daily requests count turns only (serveCompletion).
	s.mux.HandleFunc("/v1/models", s.withKeyAuth(s.handleModels))
	s.mux.HandleFunc("/v1/models/", s.withKeyAuth(s.handleModelGet))
	s.mux.HandleFunc("/v1/chat/completions", s.withRequestLog(s.withKeyAuth(s.handleChatCompletions)))
	s.mux.HandleFunc("/v1/messages", s.withRequestLog(s.withKeyAuth(s.handleMessages)))
	s.mux.HandleFunc("/v1/messages/count_tokens", s.withKeyAuth(s.handleCountTokens))
	s.mux.HandleFunc("/v1/responses", s.withRequestLog(s.withKeyAuth(s.handleResponses)))
	s.mux.HandleFunc("/admin/status", s.withAdminAuth(s.handleAdminStatus))
	s.mux.HandleFunc("/admin/metrics", s.withAdminAuth(s.handleAdminMetrics))
	s.mux.HandleFunc("/admin/metrics/reset", s.withAdminAuth(s.handleAdminMetricsReset))
	s.mux.HandleFunc("/admin/usage/accounts", s.withAdminAuth(s.handleAdminUsageAccounts))
	s.mux.HandleFunc("/admin/usage/reconcile", s.withAdminAuth(s.handleAdminUsageReconcile))
	s.mux.HandleFunc("/admin/logs", s.withAdminAuth(s.handleAdminLogs))
	s.mux.HandleFunc("/admin/logs/clear", s.withAdminAuth(s.handleAdminLogsClear))
	s.mux.HandleFunc("/admin/logs/export", s.withAdminAuth(s.handleAdminLogsExport))
	// The console's playground runs turns without an inference key.
	s.mux.HandleFunc("/admin/playground/models", s.withAdminSession(s.handleModels))
	s.mux.HandleFunc("/admin/playground/chat", s.withRequestLog(s.withAdminSession(s.handleChatCompletions)))
	s.mux.HandleFunc("/admin/requests/detail", s.withAdminAuth(s.handleAdminRequestDetail))
	s.mux.HandleFunc("/admin/requests/content", s.withAdminAuth(s.handleAdminRequestContent))
	s.mux.HandleFunc("/admin/requests/search", s.withAdminAuth(s.handleAdminRequestSearch))
	s.mux.HandleFunc("/admin/requests/media", s.withAdminSession(s.handleAdminRequestMedia))
	s.mux.HandleFunc("/admin/update/check", s.withAdminSession(s.handleAdminUpdateCheck))
	s.mux.HandleFunc("/admin/update/apply", s.withAdminSession(s.handleAdminUpdateApply))
	s.mux.HandleFunc("/admin/reload", s.withAdminAuth(s.handleAdminReload))
	s.mux.HandleFunc("/admin/oauth/login", s.withAdminAuth(s.handleAdminOAuthLogin))
	s.mux.HandleFunc("/admin/oauth/paste", s.withAdminAuth(s.handleAdminOAuthPaste))
	s.mux.HandleFunc("/admin/oauth/cancel", s.withAdminAuth(s.handleAdminOAuthCancel))
	s.mux.HandleFunc("/admin/accounts/import", s.withAdminAuth(s.handleAdminAccountImport))
	s.mux.HandleFunc("/admin/accounts/proxy", s.withAdminAuth(s.handleAdminAccountProxy))
	s.mux.HandleFunc("/admin/accounts/probe-proxy", s.withAdminAuth(s.handleAdminProbeProxy))
	s.mux.HandleFunc("/admin/accounts/reset-cooldown", s.withAdminAuth(s.handleAdminResetCooldown))
	s.mux.HandleFunc("/admin/accounts/toggle", s.withAdminAuth(s.handleAdminAccountToggle))
	s.mux.HandleFunc("/admin/accounts/delete", s.withAdminAuth(s.handleAdminAccountDelete))
	s.mux.HandleFunc("/admin/accounts/cloud-skills", s.withAdminAuth(s.handleAdminCloudSkills))
	s.mux.HandleFunc("/admin/accounts/outposts", s.withAdminAuth(s.handleAdminOutposts))
	s.mux.HandleFunc("/admin/accounts/outposts/clean", s.withAdminAuth(s.handleAdminOutpostsClean))
	s.mux.HandleFunc("/admin/accounts", s.withAdminAuth(s.handleAdminAccountList))
	s.mux.HandleFunc("/admin/accounts/detail", s.withAdminAuth(s.handleAdminAccountDetail))
	s.mux.HandleFunc("/admin/info", s.withAdminAuth(s.handleAdminInfo))
	s.mux.HandleFunc("/admin/accounts/summary", s.withAdminAuth(s.handleAdminAccountSummary))
	s.mux.HandleFunc("/admin/accounts/bulk", s.withAdminAuth(s.handleAdminAccountsBulk))
	s.mux.HandleFunc("/admin/accounts/export", s.withAdminAuth(s.handleAdminAccountsExport))
	s.mux.HandleFunc("/admin/config", s.withAdminAuth(s.handleAdminConfig))
	s.mux.HandleFunc("/admin/config/reload", s.withAdminAuth(s.handleAdminConfigReload))
	s.mux.HandleFunc("/admin/config/keys", s.withAdminSession(s.handleAdminConfigKeys))
	s.mux.HandleFunc("/admin/config/key-policy", s.withAdminSession(s.handleAdminKeyPolicy))
	s.mux.HandleFunc("/admin/config/password", s.withAdminSession(s.handleAdminConfigPassword))
	return s
}

// SetLogBuffer attaches the shared process log ring buffer to /admin/logs.
func (s *Server) SetLogBuffer(buf *telemetry.LogBuffer) {
	if buf != nil {
		s.logs = buf
	}
}

// Metrics returns the server's in-memory telemetry collector.
func (s *Server) Metrics() *telemetry.Metrics {
	return s.metrics
}

// ReloadAccounts atomically reloads accounts.json and reconciles cached WebSocket connections.
func (s *Server) ReloadAccounts() (auth.ReloadResult, error) {
	res, err := s.store.Reload()
	if err != nil {
		return auth.ReloadResult{}, err
	}
	s.manager.ReconcileReload(res)
	s.queueCloudSkills(res.Added...)
	return res, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/admin") {
		origin, ok := s.corsOrigin(r)
		if ok {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Requested-With, x-api-key, anthropic-version, anthropic-beta, openai-beta")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		}
		if origin != "*" {
			// The answer depends on the request's Origin.
			w.Header().Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	// While an update waits to restart, API requests already inside finish and
	// new ones are turned away (update.go).
	ok, done := s.admit(r.URL.Path)
	if !ok {
		writeRestarting(w)
		return
	}
	defer done()
	s.mux.ServeHTTP(w, r)
}

// corsOrigin is the Access-Control-Allow-Origin a /v1 response carries:
// "*" when cors_allowed_origins is empty or lists "*", else the request's
// Origin when it is listed.
func (s *Server) corsOrigin(r *http.Request) (string, bool) {
	allowed := s.conf().CORSAllowedOrigins
	if len(allowed) == 0 {
		return "*", true
	}
	origin := r.Header.Get("Origin")
	for _, a := range allowed {
		if a == "*" {
			return "*", true
		}
		if origin != "" && strings.EqualFold(a, origin) {
			return origin, true
		}
	}
	return "", false
}

func extractBearer(hdr string) string {
	hdr = strings.TrimSpace(hdr)
	if len(hdr) > 7 && strings.EqualFold(hdr[:7], "Bearer ") {
		return strings.TrimSpace(hdr[7:])
	}
	return hdr
}

const serviceName = "quick2api"

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	enabled := s.store.AccountCount()
	status := http.StatusOK
	label := "ok"
	if enabled == 0 {
		status = http.StatusServiceUnavailable
		label = "degraded"
	}
	upstream := s.health.Report()
	if upstream.Status == "degraded" {
		// Reported, not a 503: the gateway still serves, and a restart
		// would not mend Quick.
		label = "degraded"
	}
	w.Header().Set("X-Service", serviceName)
	writeJSON(w, status, map[string]any{
		"status":             label,
		"version":            buildinfo.Get().Version,
		"service":            serviceName,
		"enabled_accounts":   enabled,
		"active_connections": s.manager.ActiveConnections(),
		"active_sessions":    s.manager.Sessions(),
		"upstream":           upstream,
	})
}

func (s *Server) handleAdminStatus(w http.ResponseWriter, r *http.Request) {
	statuses := s.store.Statuses()
	resp := map[string]any{
		"status":             "ok",
		"version":            buildinfo.Get().Version,
		"commit":             buildinfo.Get().Commit,
		"active_connections": s.manager.ActiveConnections(),
		"active_sessions":    s.manager.Sessions(),
		"accounts":           statuses,
		"request_log":        s.convlog != nil,
		// "off", "errors" or "all"; text is readable only with admin_session.
		"request_log_content": s.contentLogMode(),
		"admin_session":       s.isAdminSession(r),
		// Accounts are swept in the background; see StartCloudSkillsSweeper.
		"cloud_skills_auto_disable": s.conf().CloudSkillsAutoDisable,
		"upstream":                  s.health.Report(),
	}
	if r.URL.Query().Get("usage") == "1" {
		usages := map[string]any{}
		for _, st := range statuses {
			if st.Disabled {
				continue
			}
			uctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			acct, err := s.store.EnsureFresh(uctx, st.ID, false)
			if err == nil {
				u, err2 := s.manager.FetchUsage(uctx, acct)
				if err2 == nil {
					usages[st.ID] = u
					if q := quick.ParseQuota(u); q != nil {
						s.store.UpdateQuota(st.ID, q)
					}
					if st.Email == "" {
						idCtx, idCancel := context.WithTimeout(uctx, 6*time.Second)
						_ = s.manager.FetchIdentity(idCtx, acct)
						idCancel()
					}
				} else {
					usages[st.ID] = map[string]string{"error": err2.Error()}
				}
			} else {
				usages[st.ID] = map[string]string{"error": err.Error()}
			}
			cancel()
		}
		resp["usage"] = usages
		resp["accounts"] = s.store.Statuses()
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

// contentLogMode is the effective content logging mode; "off" without a
// request log.
func (s *Server) contentLogMode() string {
	if s.convlog == nil {
		return config.ContentOff
	}
	return s.conf().ContentLogMode()
}

func (s *Server) isAdminSession(r *http.Request) bool {
	_, _, ok := s.sessionFromRequest(r)
	return ok
}

func (s *Server) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.metrics.Snapshot())
}

func (s *Server) handleAdminMetricsReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	s.metrics.Reset()
	log.Printf("[admin] reset in-memory usage metrics")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	q := r.URL.Query()
	var since uint64
	if v := strings.TrimSpace(q.Get("since")); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			since = n
		}
	}
	limit := 200
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	page := s.logs.Query(telemetry.LogQuery{
		Since:  since,
		Level:  q.Get("level"),
		Tag:    q.Get("tag"),
		Search: q.Get("q"),
		Limit:  limit,
	})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleAdminLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	s.logs.Clear()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleAdminRequestDetail returns one request's conversation log lines and
// an outline of its session.
func (s *Server) handleAdminRequestDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.convlog == nil {
		writeOpenAIError(w, http.StatusNotFound, "request_log_disabled", "invalid_request_error", "Request logging is off (request_log=false).")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "missing_id", "invalid_request_error", "Query parameter id is required.")
		return
	}
	detail, err := s.convlog.Lookup(id)
	if errors.Is(err, convlog.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "request_not_found", "invalid_request_error",
			"This request is not in the log: it is from before the last restart, or its log has expired.")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_log_unreadable", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func decodeStrictJSON(r *http.Request, maxBytes int64, dst any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return errors.New("failed to read request body")
	}
	if int64(len(body)) > maxBytes {
		return errors.New("request body too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("invalid JSON request body")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func (s *Server) handleAdminReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	res, err := s.ReloadAccounts()
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "reload_failed", "invalid_request_error", err.Error())
		return
	}
	log.Printf("[admin] hot reloaded accounts total=%d enabled=%d added=%v removed=%v disabled=%v proxy_changed=%v",
		res.Total, res.Enabled, res.Added, res.Removed, res.Disabled, res.ProxyChanged)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"reload": res,
	})
}

func (s *Server) handleAdminAccountProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID       string  `json:"id"`
		ProxyURL *string `json:"proxy_url"`
	}
	if err := decodeStrictJSON(r, 8192, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" || req.ProxyURL == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Both `id` and `proxy_url` fields are required (use empty string to clear or \"direct\" to bypass global proxy).")
		return
	}
	changed, status, err := s.store.SetAccountProxy(req.ID, *req.ProxyURL)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			code = http.StatusNotFound
		}
		writeOpenAIError(w, code, "proxy_update_failed", "invalid_request_error", err.Error())
		return
	}
	if changed {
		s.manager.InvalidateConn(req.ID)
		log.Printf("[admin] updated outbound proxy account=%s proxy=%s", req.ID, netproxy.Redact(*req.ProxyURL))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"changed": changed,
		"account": status,
	})
}

func (s *Server) handleAdminProbeProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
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
	acct, ok := s.store.GetAccount(strings.TrimSpace(req.ID))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
		return
	}
	egressIP, latencyMs, err := s.manager.ProbeProxy(r.Context(), acct, s.probeURL)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "proxy_probe_failed", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"id":         acct.ID,
		"proxy":      netproxy.Redact(s.store.EffectiveProxyURL(acct)),
		"egress_ip":  egressIP,
		"latency_ms": latencyMs,
	})
}

func (s *Server) handleAdminResetCooldown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if r.ContentLength != 0 {
		if err := decodeStrictJSON(r, 4096, &req); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
			return
		}
	}
	cleared := s.store.ResetCooldown(strings.TrimSpace(req.ID))
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"cleared": cleared,
	})
}

func (s *Server) applyQuotaOrRateCooldown(acct auth.Account, evKind, msg, req string) {
	if evKind == "rate_limited" {
		d := s.store.MarkRateLimited(acct.ID, msg)
		log.Printf("[chat] rate_limited account=%s req=%s cooldown=%s", acct.ID, req, d.Round(time.Second))
		return
	}
	// usage_blocked: set immediate interim session cooldown so concurrent requests rotate away,
	// then query profile/usage (bounded 5s) to distinguish monthly vs session vs trial expiry.
	fallbackKind := auth.CooldownSessionQuota
	fallbackDur := 30 * time.Minute
	if strings.Contains(strings.ToLower(msg), "monthly") {
		fallbackKind = auth.CooldownMonthlyQuota
		fallbackDur = 6 * time.Hour
	}
	s.store.MarkCooldownWithKind(acct.ID, fallbackKind, fallbackDur, msg)

	if acct.TenantURL != "" && acct.AccessToken != "" {
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		raw, err := s.manager.FetchUsage(uctx, acct)
		cancel()
		if err == nil {
			if q := quick.ParseQuota(raw); q != nil {
				if qKind, qDur := s.store.UpdateQuota(acct.ID, q); qKind != "" {
					log.Printf("[chat] usage_blocked classified account=%s req=%s kind=%s cooldown=%s (monthly=%d/%d session=%d/%d)",
						acct.ID, req, qKind, qDur.Round(time.Second), q.MonthlyUsed, q.MonthlyLimit, q.SessionUsed, q.SessionLimit)
					return
				}
			}
		}
	}
	log.Printf("[chat] usage_blocked account=%s req=%s kind=%s cooldown=%s", acct.ID, req, fallbackKind, fallbackDur)
}

func modelCatalogEntry(m models.ModelSpec, created int64) map[string]any {
	return map[string]any{
		"id":                 m.ID,
		"object":             "model",
		"created":            created,
		"owned_by":           m.OwnedBy,
		"context_length":     m.ContextWindow,
		"context_window":     m.ContextWindow,
		"max_output_tokens":  m.MaxOutputTokens,
		"supports_images":    m.SupportsImages,
		"supports_tool_call": m.SupportsToolCall,
		"supports_reasoning": m.SupportsReasoning,
	}
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	now := time.Now().Unix()
	data := make([]map[string]any, 0, len(models.Catalog))
	for _, m := range models.Catalog {
		data = append(data, modelCatalogEntry(m, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   s.filterModels(r, data),
	})
}

func (s *Server) handleModelGet(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	resolved, ok := models.Resolve(id, "")
	if !ok || !s.keyAllowsModel(r, id) {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", "invalid_request_error", fmt.Sprintf("Model %q not found.", id))
		return
	}
	spec, _ := models.LookupCatalog(resolved.CanonicalID)
	writeJSON(w, http.StatusOK, modelCatalogEntry(spec, time.Now().Unix()))
}

type retryDirective struct {
	kind       string // "", "stale_conn", "auth_refresh", "rotate_account"
	errMsg     string
	status     string // "ok" or error code
	httpStatus int
	backoff    time.Duration
	usage      *quick.TurnUsage
	toolCalls  int
	finish     string    // the reply's finish reason when it finished
	firstOut   time.Time // when the first reply output reached the sink; zero when none
}

// chatMetrics is one finished request as the metrics feed records it.
type chatMetrics struct {
	id         string
	model      string
	account    string
	stream     bool
	started    time.Time
	status     string
	httpStatus int
	usage      *quick.TurnUsage
	toolCalls  int
	ttft       time.Duration // 0 when no reply output reached the client
	sessionID  string
	sessionNew bool
	// apiKey is the inference key the request used, "" for the console.
	apiKey string
	// cached marks a request answered from the reply cache.
	cached bool
	// warm marks a request whose answering attempt ran on a spare socket.
	warm bool
}

func (s *Server) recordChatMetrics(m chatMetrics) {
	rec := telemetry.RequestRecord{
		ID:         m.id,
		Timestamp:  time.Now().Unix(),
		Model:      m.model,
		AccountID:  m.account,
		Stream:     m.stream,
		ToolCalls:  m.toolCalls,
		Status:     m.status,
		HTTPStatus: m.httpStatus,
		LatencyMs:  time.Since(m.started).Milliseconds(),
		TTFTMs:     m.ttft.Milliseconds(),
		SessionID:  m.sessionID,
		SessionNew: m.sessionNew,
		Cached:     m.cached,
		Warm:       m.warm,
	}
	if m.ttft > 0 && rec.TTFTMs == 0 {
		// Sub-millisecond output is still output; 0 would read as "none".
		rec.TTFTMs = 1
	}
	if rec.TTFTMs > rec.LatencyMs {
		rec.LatencyMs = rec.TTFTMs
	}
	u := m.usage
	if u != nil {
		rec.InputTokens = u.InputTokens
		rec.OutputTokens = u.OutputTokens
		rec.CacheReadTokens = u.CacheReadTokens
		rec.CacheWriteTokens = u.CacheWriteTokens
		rec.TotalTokens = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
		rec.CostUSD = u.CostUSD
		rec.ServedModel = servedModelID(u)
	}
	s.metrics.Record(rec)
	if !m.cached {
		// A hit says nothing about how Quick is doing.
		s.health.Record(m.httpStatus, rec.TTFTMs)
	}
	s.chargeKey(m.apiKey, int64(rec.TotalTokens))
}

// ---------------------------------------------------------------------------
// OpenAI Streaming (SSE) & Non-Streaming response builders
// ---------------------------------------------------------------------------

type openAIUsage struct {
	PromptTokens             int                 `json:"prompt_tokens"`
	CompletionTokens         int                 `json:"completion_tokens"`
	TotalTokens              int                 `json:"total_tokens"`
	PromptTokensDetails      *promptTokenDetails `json:"prompt_tokens_details,omitempty"`
	CacheReadInputTokens     int                 `json:"cache_read_input_tokens,omitempty"`
	PromptCacheHitTokens     int                 `json:"prompt_cache_hit_tokens,omitempty"`
	CacheCreationInputTokens int                 `json:"cache_creation_input_tokens,omitempty"`
}

// promptTokenDetails is where OpenAI-format billing (new-api and similar)
// reads the cache split. A cache write reported only at the top level of usage
// is not found there, and its tokens are billed as plain input.
type promptTokenDetails struct {
	CachedTokens             int `json:"cached_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
}

func toOpenAIUsage(u *quick.TurnUsage) *openAIUsage {
	if u == nil {
		return nil
	}
	promptTok := u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
	if promptTok == 0 && u.TotalTokens > u.OutputTokens {
		promptTok = u.TotalTokens - u.OutputTokens
	}
	out := &openAIUsage{
		PromptTokens:     promptTok,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      promptTok + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 || u.CacheWriteTokens > 0 {
		out.PromptTokensDetails = &promptTokenDetails{
			CachedTokens:             u.CacheReadTokens,
			CacheCreationInputTokens: u.CacheWriteTokens,
		}
	}
	if u.CacheReadTokens > 0 {
		out.CacheReadInputTokens = u.CacheReadTokens
		out.PromptCacheHitTokens = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		out.CacheCreationInputTokens = u.CacheWriteTokens
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, errType, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    errType,
			"code":    code,
		},
	})
}
