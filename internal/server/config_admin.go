package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"quick2api/internal/config"
	"quick2api/internal/models"
)

// The console edits config.yaml, the only source of configuration: a change
// is validated as the next start would read it, written back changing only
// its own lines, then applied. Most keys apply at once; the rest are written
// and reported as waiting for a restart, while the running process keeps
// its value. A key an environment variable overrides is locked. API keys and
// the admin password have their own endpoints and are never sent back.

const (
	applyHot         = "hot"          // takes effect at once
	applyNewSessions = "new_sessions" // reaches cloud sessions opened from now on
	applyRestart     = "restart"      // written; the running process keeps its value
)

var restartFields = map[string]bool{
	"listen_addrs": true, "data_dir": true, "admin_password": true,
	// Built when the process starts: the TLS listeners and the webhook
	// notifier.
	"tls_cert_file": true, "tls_key_file": true, "alert_webhook_url": true,
	// Read by the master before any worker starts.
	"seamless_update": true,
	// The request history opens once, with its retention, when the process starts.
	"request_history_days": true,
}

var newSessionFields = map[string]bool{"user_locale": true, "user_timezone": true}

// keyFields are edited through /admin/config/keys only.
var keyFields = map[string]bool{"api_keys": true, "admin_api_keys": true}

func applyClass(key string) string {
	switch {
	case restartFields[key]:
		return applyRestart
	case newSessionFields[key]:
		return applyNewSessions
	}
	return applyHot
}

// conf is the running configuration. Callers must not keep it across a
// request: the console replaces it whole.
func (s *Server) conf() *config.Config { return s.cfg.Load() }

// SetConfigFile names the file the console edits; "" keeps config.yaml in
// the working directory, which the next start reads by default.
func (s *Server) SetConfigFile(path string) {
	if path != "" {
		s.configPath = path
	}
}

func (s *Server) setConcurrency(n int) {
	if n <= 0 {
		n = 1
	}
	sem := make(chan struct{}, n)
	s.sem.Store(&sem)
}

// setAffinityWait gives the session manager the affinity_wait_sec and
// affinity_wait_min_tokens settings.
func (s *Server) setAffinityWait(cfg config.Config) {
	if s.manager != nil {
		s.manager.SetAffinityWait(time.Duration(cfg.AffinityWaitSec)*time.Second, cfg.AffinityWaitMinTokens)
	}
}

// setOrphanGrace gives the session manager the orphan_grace_sec setting.
func (s *Server) setOrphanGrace(sec int) {
	if s.manager != nil {
		s.manager.SetOrphanGrace(time.Duration(sec) * time.Second)
	}
}

// readConfigFile returns the file and its hash; a missing file reads empty.
func (s *Server) readConfigFile() ([]byte, string, error) {
	data, err := os.ReadFile(s.configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

type configChange struct {
	Hash string `json:"hash"`
	// Applied lists the keys now in effect; Restart those written but
	// waiting for a restart.
	Applied []string `json:"applied"`
	Restart []string `json:"restart"`
}

type configError struct {
	status  int
	code    string
	message string
}

func (e *configError) Error() string { return e.message }

func badConfig(format string, args ...any) *configError {
	return &configError{status: http.StatusBadRequest, code: "invalid_config", message: fmt.Sprintf(format, args...)}
}

func writeConfigError(w http.ResponseWriter, err error) {
	var ce *configError
	if errors.As(err, &ce) {
		writeOpenAIError(w, ce.status, ce.code, "invalid_request_error", ce.message)
		return
	}
	writeOpenAIError(w, http.StatusInternalServerError, "config_write_failed", "server_error", err.Error())
}

// checkHash refuses an edit based on a file that changed since it was read.
func checkHash(got, want string) error {
	if got != want {
		return &configError{status: http.StatusConflict, code: "config_changed",
			message: "config.yaml changed since it was loaded; reload the settings and edit again"}
	}
	return nil
}

// commitConfig validates data as the next start would read it, writes it
// when write is set, and applies it. Restart-only keys keep their running
// values; the admin password changes only through its own endpoint.
//
// request_log_content is file-only: a write that changes it is refused, so a
// leaked admin key or a hijacked console session cannot switch conversation
// recording on. Edit config.yaml and reload it, or restart.
func (s *Server) commitConfig(data []byte, write bool) (configChange, error) {
	parsed, err := config.Parse(data, s.configPath)
	if err != nil {
		return configChange{}, badConfig("%v", err)
	}
	if write {
		old, _, err := s.readConfigFile()
		if err != nil {
			return configChange{}, err
		}
		// A file that no longer parses is left to the write's own validation.
		if prev, perr := config.Parse(old, s.configPath); perr == nil && prev.ContentLogMode() != parsed.ContentLogMode() {
			return configChange{}, &configError{status: http.StatusForbidden, code: "config_file_only",
				message: "request_log_content can only be changed in config.yaml (or QUICK2API_REQUEST_LOG_CONTENT); edit the file, then reload it in Settings or restart"}
		}
	}
	cur := *s.conf()
	next := parsed
	var restart []string
	for key := range restartFields {
		// With no admin_password set, the running one was generated at start.
		generated := key == "admin_password" && parsed.AdminPassword == ""
		if !generated && !reflect.DeepEqual(cur.Get(key), parsed.Get(key)) {
			restart = append(restart, key)
		}
		config.CopyField(&next, cur, key)
	}
	// The data directory waits for a restart, and the files in it with it.
	next.AccountsDir, next.APIKeyFile, next.APIKeyPolicyFile, next.RequestLogDir = cur.AccountsDir, cur.APIKeyFile, cur.APIKeyPolicyFile, cur.RequestLogDir
	next.RequestHistoryDir = cur.RequestHistoryDir
	slices.Sort(restart)
	if _, _, err := next.EnsureAPIKey(); err != nil {
		return configChange{}, badConfig("%v", err)
	}
	if write {
		if err := config.WriteFileAtomic(s.configPath, data); err != nil {
			return configChange{}, err
		}
	}
	sum := sha256.Sum256(data)
	return configChange{Hash: hex.EncodeToString(sum[:]), Applied: s.applyConfig(next), Restart: restart}, nil
}

// applyConfig makes next the running configuration and pushes each changed
// key to the component holding it. It returns the changed keys.
func (s *Server) applyConfig(next config.Config) []string {
	cur := s.conf()
	changed := config.ChangedFields(*cur, next)
	// model_routes is a []models.Route, excluded from the generic
	// Fields()/ChangedFields() reflection (its own endpoint edits it, not
	// the field-by-field editor), so its diff is checked by hand.
	if !reflect.DeepEqual(cur.ModelRoutes, next.ModelRoutes) {
		changed = append(changed, "model_routes")
	}
	if len(changed) == 0 {
		return []string{}
	}
	s.cfg.Store(&next)
	for _, key := range changed {
		switch key {
		case "model_routes":
			models.SetRoutes(next.ModelRoutes)
		case "debug":
			s.manager.SetDebug(next.Debug)
		case "max_concurrent_turns":
			// Turns holding the old semaphore finish on it.
			s.setConcurrency(next.MaxConcurrentTurn)
		case "orphan_grace_sec":
			s.setOrphanGrace(next.OrphanGraceSec)
		case "affinity_wait_sec", "affinity_wait_min_tokens":
			s.setAffinityWait(next)
		case "account_priority_mode", "reserve_fresh_enabled",
			"fresh_reserve_min_runway_sec", "fresh_reserve_min_free_connections",
			"drain_simple_enabled", "drain_max_monthly_left", "drain_min_remaining_units",
			"drain_max_input_tokens", "drain_max_output_tokens", "priority_hysteresis_sec":
			s.setPriority(next)
		case "log_retention_days":
			s.convlog.SetRetention(next.LogRetention(), next.ContentRetention())
		case "user_timezone":
			// Quick sees it from the next new session; the log names new files
			// in it now.
			s.convlog.SetLocation(next.Location())
		case "proxy_url":
			s.applyGlobalProxy(next.ProxyURL)
		case "request_log_content":
			if s.convlog != nil {
				if warning := next.ContentWarning(); warning != "" {
					log.Printf("[quick2api] WARNING: %s", warning)
				}
			}
		}
	}
	s.syncReservedAccounts()
	log.Printf("[admin] config applied: %s", strings.Join(changed, ", "))
	return changed
}

// applyGlobalProxy moves the accounts without a proxy of their own to the
// new global one; their open sockets close so the next turn dials through it.
func (s *Server) applyGlobalProxy(proxyURL string) {
	if err := s.store.SetGlobalProxy(proxyURL); err != nil {
		log.Printf("[admin] proxy_url not applied: %v", err)
		return
	}
	if err := s.manager.SetProxyURL(proxyURL); err != nil {
		log.Printf("[admin] proxy_url not applied: %v", err)
		return
	}
	for _, acct := range s.store.AccountsSnapshot() {
		if strings.TrimSpace(acct.ProxyURL) == "" {
			s.manager.InvalidateConn(acct.ID)
		}
	}
}

type configFieldView struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Value any    `json:"value"`
	// Apply is "hot", "new_sessions" or "restart".
	Apply string `json:"apply"`
	// InFile reports the key is written in config.yaml; otherwise Value
	// is the default.
	InFile bool `json:"in_file"`
	// LockedBy names the environment variable overriding the key.
	LockedBy string `json:"locked_by,omitempty"`
	// PendingRestart reports a restart-only key whose file value differs
	// from the running one.
	PendingRestart bool   `json:"pending_restart,omitempty"`
	Comment        string `json:"comment,omitempty"`
}

// retiredView is a retired key config.yaml still sets, or a retired
// environment variable still set (Env), with what the gateway does instead.
type retiredView struct {
	Key  string `json:"key"`
	Note string `json:"note"`
	Env  bool   `json:"env,omitempty"`
}

type keyView struct {
	ID     string `json:"id"`
	Masked string `json:"masked"`
	// Limits are an inference key's policy and usage (api_key_policies.json).
	Limits *keyLimitView `json:"limits,omitempty"`
}

type keyListView struct {
	Keys     []keyView `json:"keys"`
	LockedBy string    `json:"locked_by,omitempty"`
	// FromFile reports inference keys read from api_key.txt because
	// api_keys is empty.
	FromFile bool `json:"from_file,omitempty"`
}

func keyID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

func maskKey(key string) string {
	if len(key) < 16 {
		return "••••"
	}
	return key[:7] + "…" + key[len(key)-4:]
}

func keyViews(keys []string) []keyView {
	out := make([]keyView, 0, len(keys))
	for _, key := range keys {
		out = append(out, keyView{ID: keyID(key), Masked: maskKey(key)})
	}
	return out
}

// inferenceKeyViews lists inference keys with their limits and usage.
func (s *Server) inferenceKeyViews(keys []string) []keyView {
	views := keyViews(keys)
	for i, key := range keys {
		views[i].Limits = s.keyLimits(key)
	}
	return views
}

func (s *Server) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.getConfig(w)
	case http.MethodPut:
		s.putConfig(w, r)
	default:
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET and PUT are allowed.")
	}
}

func (s *Server) getConfig(w http.ResponseWriter) {
	data, hash, err := s.readConfigFile()
	if err != nil {
		writeConfigError(w, err)
		return
	}
	running := *s.conf()
	file, parseErr := config.Parse(data, s.configPath)
	if parseErr != nil {
		// A hand edit broke the file: show what runs, and why saving fails.
		file = running
	}
	locked := config.EnvLocked()
	inFile := config.FileKeys(data)
	fields := make([]configFieldView, 0, len(config.Fields()))
	for _, f := range config.Fields() {
		// request_log_content is file-only and the console does not show it.
		if keyFields[f.Key] || f.Key == "admin_password" || f.Key == "request_log_content" {
			continue
		}
		view := configFieldView{
			Key: f.Key, Type: f.Kind, Value: file.Get(f.Key), Apply: applyClass(f.Key),
			InFile: inFile[f.Key], LockedBy: locked[f.Key], Comment: config.DefaultComment(f.Key),
		}
		if view.Apply == applyRestart && !reflect.DeepEqual(running.Get(f.Key), view.Value) {
			view.PendingRestart = true
		}
		fields = append(fields, view)
	}
	resp := map[string]any{
		"path":   s.configPath,
		"hash":   hash,
		"fields": fields,
		"api_keys": keyListView{
			Keys: s.inferenceKeyViews(running.APIKeys), LockedBy: locked["api_keys"],
			FromFile: locked["api_keys"] == "" && len(file.APIKeys) == 0,
		},
		"admin_api_keys": keyListView{Keys: keyViews(running.AdminAPIKeys), LockedBy: locked["admin_api_keys"]},
		"admin_password": map[string]any{"locked_by": locked["admin_password"]},
		"model_routes":   file.ModelRoutes,
	}
	if len(file.Retired) > 0 {
		retired := make([]retiredView, 0, len(file.Retired))
		for _, name := range file.Retired {
			retired = append(retired, retiredView{Key: name, Note: config.RetiredNote(name), Env: config.IsRetiredEnv(name)})
		}
		resp["retired"] = retired
	}
	if parseErr != nil {
		resp["error"] = parseErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hash   string         `json:"hash"`
		Values map[string]any `json:"values"`
	}
	if err := decodeStrictJSON(r, 1<<20, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	change, err := s.editConfig(req.Hash, func(data []byte) (map[string]any, error) {
		locked := config.EnvLocked()
		typed := make(map[string]any, len(req.Values))
		for key, value := range req.Values {
			f, ok := config.LookupField(key)
			switch {
			case !ok:
				return nil, badConfig("unknown setting %q", key)
			case keyFields[key] || key == "admin_password":
				return nil, badConfig("%s has its own endpoint", key)
			case locked[key] != "":
				return nil, badConfig("%s is set by the environment variable %s", key, locked[key])
			}
			v, err := f.Coerce(value)
			if err != nil {
				return nil, badConfig("%v", err)
			}
			typed[key] = v
		}
		return typed, nil
	})
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, change)
}

// editConfig rewrites the keys edit returns in the file read at hash, then
// commits the result. The caller holds configMu.
func (s *Server) editConfig(hash string, edit func(data []byte) (map[string]any, error)) (configChange, error) {
	data, current, err := s.readConfigFile()
	if err != nil {
		return configChange{}, err
	}
	if err := checkHash(hash, current); err != nil {
		return configChange{}, err
	}
	values, err := edit(data)
	if err != nil {
		return configChange{}, err
	}
	if len(values) == 0 {
		return configChange{Hash: current, Applied: []string{}, Restart: []string{}}, nil
	}
	next, err := config.SetFields(data, values)
	if err != nil {
		return configChange{}, badConfig("%v", err)
	}
	return s.commitConfig(next, true)
}

// handleAdminConfigRetired takes the retired keys out of config.yaml, with
// the comments above them. They have no effect, so nothing that runs
// changes; retired environment variables are not the file's to remove.
func (s *Server) handleAdminConfigRetired(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		Hash string `json:"hash"`
	}
	if err := decodeStrictJSON(r, 1<<16, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	data, current, err := s.readConfigFile()
	if err != nil {
		writeConfigError(w, err)
		return
	}
	if err := checkHash(req.Hash, current); err != nil {
		writeConfigError(w, err)
		return
	}
	file, err := config.Parse(data, s.configPath)
	if err != nil {
		writeConfigError(w, badConfig("%v", err))
		return
	}
	keys := make([]string, 0, len(file.Retired))
	for _, name := range file.Retired {
		if !config.IsRetiredEnv(name) {
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		writeJSON(w, http.StatusOK, configChange{Hash: current, Applied: []string{}, Restart: []string{}})
		return
	}
	next, err := config.RemoveKeys(data, keys)
	if err != nil {
		writeConfigError(w, badConfig("%v", err))
		return
	}
	change, err := s.commitConfig(next, true)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, change)
}

// handleAdminConfigReload applies config.yaml as it is on disk, after a hand
// edit; Windows has no SIGHUP.
func (s *Server) handleAdminConfigReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	data, _, err := s.readConfigFile()
	if err != nil {
		writeConfigError(w, err)
		return
	}
	change, err := s.commitConfig(data, false)
	if err != nil {
		writeConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, change)
}

// handleAdminConfigKeys creates or revokes an inference or admin API key. A
// new key is returned once and never again.
func (s *Server) handleAdminConfigKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		Hash   string `json:"hash"`
		Kind   string `json:"kind"`   // "api_keys" or "admin_api_keys"
		Action string `json:"action"` // "create" or "revoke"
		ID     string `json:"id"`     // the key to revoke
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	if !keyFields[req.Kind] {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", `kind must be "api_keys" or "admin_api_keys"`)
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	created := ""
	change, err := s.editConfig(req.Hash, func([]byte) (map[string]any, error) {
		if env := config.EnvLocked()[req.Kind]; env != "" {
			return nil, badConfig("%s is set by the environment variable %s", req.Kind, env)
		}
		// The running list: for api_keys it holds the api_key.txt key when
		// api_keys is empty, which an edit then moves into config.yaml.
		running := s.conf().APIKeys
		if req.Kind == "admin_api_keys" {
			running = s.conf().AdminAPIKeys
		}
		keys := append([]string(nil), running...)
		switch req.Action {
		case "create":
			key, err := config.NewAPIKey()
			if err != nil {
				return nil, err
			}
			created = key
			keys = append(keys, key)
		case "revoke":
			index := slices.IndexFunc(keys, func(k string) bool { return keyID(k) == req.ID })
			if index < 0 {
				return nil, &configError{status: http.StatusNotFound, code: "key_not_found", message: "no such key"}
			}
			keys = slices.Delete(keys, index, index+1)
			if req.Kind == "api_keys" && len(keys) == 0 {
				return nil, badConfig("the last inference key cannot be revoked; create another first")
			}
		default:
			return nil, badConfig(`action must be "create" or "revoke"`)
		}
		return map[string]any{req.Kind: keys}, nil
	})
	if err != nil {
		writeConfigError(w, err)
		return
	}
	log.Printf("[admin] %s: %s key", req.Kind, req.Action)
	resp := map[string]any{"hash": change.Hash}
	if created != "" {
		resp["key"] = created
		resp["id"] = keyID(created)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAdminModelRoutes replaces the whole model_routes table: the console
// edits the rows together, not one setting at a time, and a table is
// validated as a whole (duplicate patterns, a route shadowing a tier ID
// depend on every row, not just the one that changed).
func (s *Server) handleAdminModelRoutes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{
			"routes":   s.conf().ModelRoutes,
			"defaults": models.DefaultRoutes(),
			"tiers":    models.Catalog,
		})
	case http.MethodPut:
		s.putModelRoutes(w, r)
	default:
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET and PUT are allowed.")
	}
}

func (s *Server) putModelRoutes(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hash   string         `json:"hash"`
		Routes []models.Route `json:"routes"`
	}
	if err := decodeStrictJSON(r, 1<<20, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	if err := models.ValidateRoutes(req.Routes); err != nil {
		writeConfigError(w, badConfig("%v", err))
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	change, err := s.editConfig(req.Hash, func([]byte) (map[string]any, error) {
		return map[string]any{"model_routes": req.Routes}, nil
	})
	if err != nil {
		writeConfigError(w, err)
		return
	}
	log.Printf("[admin] model_routes: %d routes saved", len(req.Routes))
	writeJSON(w, http.StatusOK, change)
}

// handleAdminConfigPassword changes the admin password after checking the
// current one; every other console session is signed out.
func (s *Server) handleAdminConfigPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		Hash    string `json:"hash"`
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	if env := config.EnvLocked()["admin_password"]; env != "" {
		writeConfigError(w, badConfig("admin_password is set by the environment variable %s", env))
		return
	}
	if !s.adminAuth.verifyCredentials(config.AdminUsername, req.Current) {
		writeOpenAIError(w, http.StatusForbidden, "wrong_password", "authentication_error", "The current password is wrong.")
		return
	}
	if len([]rune(req.New)) < 12 {
		writeConfigError(w, badConfig("the new password needs at least 12 characters"))
		return
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	change, err := s.editConfig(req.Hash, func([]byte) (map[string]any, error) {
		return map[string]any{"admin_password": req.New}, nil
	})
	if err != nil {
		writeConfigError(w, err)
		return
	}
	next := *s.conf()
	next.AdminPassword = req.New
	s.cfg.Store(&next)
	_, token, _ := s.sessionFromRequest(r)
	s.adminAuth.setPassword(req.New, token)
	log.Printf("[admin] admin password changed; other console sessions signed out")
	writeJSON(w, http.StatusOK, map[string]any{"hash": change.Hash})
}
