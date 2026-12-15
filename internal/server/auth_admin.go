package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quick2api/internal/config"
)

const (
	adminSessionCookieName = "quick2api_session"
	adminCSRFHeader        = "X-Requested-With"
	adminCSRFValue         = "quick2api-ui"
	maxAdminSessions       = 256
	maxLoginFailures       = 8
	loginFailureWindow     = 5 * time.Minute
	defaultSessionTTL      = 24 * time.Hour
	rememberSessionTTL     = 14 * 24 * time.Hour
)

type adminSession struct {
	username  string
	expiresAt time.Time
	createdAt time.Time
	// seenAt is when the session last extended its expiry; ttl is how far a
	// use pushes it out.
	seenAt time.Time
	ttl    time.Duration
}

type loginBucket struct {
	failures    int
	windowStart time.Time
	lockedUntil time.Time
}

type adminAuthManager struct {
	username string
	passHash [32]byte

	mu       sync.Mutex
	sessions map[string]adminSession // key = sha256 hex of raw cookie token
	attempts map[string]*loginBucket
	// path keeps the sessions across a restart; "" keeps them in memory.
	path string
	// frozen stops every write to path: a successor process owns the file.
	frozen bool
	// credentialSalt keys the fingerprint stored next to the sessions: a
	// restart compares it with the admin credentials of that run, so a file
	// issued under another password cannot sign anyone in.
	credentialSalt []byte
}

// adminSessionsVersion is the on-disk layout of the session file.
const adminSessionsVersion = 1

type persistedSession struct {
	Username  string `json:"username"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	TTL       int64  `json:"ttl_seconds"`
	SeenAt    int64  `json:"seen_at"`
}

type adminSessionsFile struct {
	Version int `json:"version"`
	// CredentialSalt and CredentialHash bind the sessions to the admin
	// credentials they were issued under: an HMAC over the username and the
	// password hash, keyed by a random per-file salt. Neither the password
	// nor the bare password hash is stored.
	CredentialSalt string                      `json:"credential_salt,omitempty"`
	CredentialHash string                      `json:"credential_hash,omitempty"`
	Sessions       map[string]persistedSession `json:"sessions"`
}

// credentialFingerprint is the HMAC that ties a session file to one admin
// username and password hash.
func credentialFingerprint(salt []byte, username string, passHash [32]byte) string {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write(passHash[:])
	return hex.EncodeToString(mac.Sum(nil))
}

func newAdminAuthManager(username, password string) *adminAuthManager {
	if strings.TrimSpace(username) == "" {
		username = config.AdminUsername
	}
	return &adminAuthManager{
		username: username,
		passHash: sha256.Sum256([]byte(password)),
		sessions: make(map[string]adminSession),
		attempts: make(map[string]*loginBucket),
	}
}

func (a *adminAuthManager) verifyCredentials(username, password string) bool {
	uOK := subtle.ConstantTimeCompare([]byte(strings.TrimSpace(username)), []byte(a.username)) == 1
	gotHash := sha256.Sum256([]byte(password))
	a.mu.Lock()
	want := a.passHash
	a.mu.Unlock()
	pOK := subtle.ConstantTimeCompare(gotHash[:], want[:]) == 1
	return uOK && pOK
}

// setPassword replaces the admin password and signs out every console
// session except the one holding keepToken.
func (a *adminAuthManager) setPassword(password, keepToken string) {
	keep := hashSessionToken(keepToken)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.passHash = sha256.Sum256([]byte(password))
	for key := range a.sessions {
		if key != keep {
			delete(a.sessions, key)
		}
	}
	// A new salt makes the rewritten file carry a fingerprint for the new
	// password, so a later restart neither keeps nor accepts the old one.
	a.credentialSalt = nil
	a.saveLocked()
}

// enablePersistence keeps the hashed session tokens and their expiry in path,
// so a signed-in console survives a restart. The file is 0600 and written
// through the atomic writer.
func (a *adminAuthManager) enablePersistence(path string) error {
	a.mu.Lock()
	a.path = path
	a.mu.Unlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc adminSessionsFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	if doc.Version != adminSessionsVersion {
		return fmt.Errorf("admin session file %s has version %d, want %d", path, doc.Version, adminSessionsVersion)
	}
	salt, saltErr := hex.DecodeString(doc.CredentialSalt)
	if saltErr != nil || len(salt) == 0 ||
		subtle.ConstantTimeCompare([]byte(credentialFingerprint(salt, a.username, a.passHash)), []byte(doc.CredentialHash)) != 1 {
		// The admin credentials changed since this file was written (or it
		// predates the fingerprint): none of its sessions may survive. The
		// file is left as it is; the next saved session rewrites it under
		// the current fingerprint.
		a.mu.Lock()
		a.sessions = make(map[string]adminSession)
		a.mu.Unlock()
		return nil
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.credentialSalt = salt
	for key, s := range doc.Sessions {
		if s.ExpiresAt <= now.Unix() || s.TTL <= 0 || s.Username == "" {
			continue
		}
		a.sessions[key] = adminSession{
			username:  s.Username,
			createdAt: time.Unix(s.CreatedAt, 0),
			expiresAt: time.Unix(s.ExpiresAt, 0),
			seenAt:    time.Unix(s.SeenAt, 0),
			ttl:       time.Duration(s.TTL) * time.Second,
		}
	}
	return nil
}

// flush rewrites the session file now; shutdown calls it after the drain so
// the last sign-in or sign-out is on disk.
func (a *adminAuthManager) flush() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saveLocked()
}

// freeze writes the session file for the last time and stops it from being
// written any more. Sign-ins and sign-outs after it live in memory until the
// process exits.
func (a *adminAuthManager) freeze() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saveLocked()
	a.frozen = true
}

// saveLocked writes the session file; a failure is logged and leaves the
// in-memory sessions working.
func (a *adminAuthManager) saveLocked() {
	if a.path == "" || a.frozen {
		return
	}
	if len(a.credentialSalt) == 0 {
		salt := make([]byte, 32)
		if _, err := rand.Read(salt); err != nil {
			log.Printf("[admin] WARNING: could not generate a credential salt: %v", err)
		} else {
			a.credentialSalt = salt
		}
	}
	doc := adminSessionsFile{Version: adminSessionsVersion, Sessions: make(map[string]persistedSession, len(a.sessions))}
	if len(a.credentialSalt) > 0 {
		doc.CredentialSalt = hex.EncodeToString(a.credentialSalt)
		doc.CredentialHash = credentialFingerprint(a.credentialSalt, a.username, a.passHash)
	}
	for key, s := range a.sessions {
		doc.Sessions[key] = persistedSession{
			Username:  s.username,
			CreatedAt: s.createdAt.Unix(),
			ExpiresAt: s.expiresAt.Unix(),
			TTL:       int64(s.ttl / time.Second),
			SeenAt:    s.seenAt.Unix(),
		}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err == nil {
		err = config.WriteFileAtomic(filepath.Join(filepath.Dir(a.path), filepath.Base(a.path)), append(data, '\n'))
	}
	if err != nil {
		log.Printf("[admin] WARNING: could not save admin sessions to %s: %v", a.path, err)
	}
}

func (a *adminAuthManager) checkRateLimit(ip string, now time.Time) (blocked bool, retryAfterSec int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	b, ok := a.attempts[ip]
	if !ok {
		return false, 0
	}
	if now.Before(b.lockedUntil) {
		sec := int(b.lockedUntil.Sub(now).Seconds())
		if sec < 1 {
			sec = 1
		}
		return true, sec
	}
	if now.Sub(b.windowStart) > loginFailureWindow {
		delete(a.attempts, ip)
	}
	return false, 0
}

func (a *adminAuthManager) recordFailure(ip string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.attempts) > 1024 {
		for k, v := range a.attempts {
			if now.Sub(v.windowStart) > loginFailureWindow && !now.Before(v.lockedUntil) {
				delete(a.attempts, k)
			}
		}
	}
	b, ok := a.attempts[ip]
	if !ok || now.Sub(b.windowStart) > loginFailureWindow {
		b = &loginBucket{windowStart: now}
		a.attempts[ip] = b
	}
	b.failures++
	if b.failures >= maxLoginFailures {
		b.lockedUntil = now.Add(loginFailureWindow)
	}
}

func (a *adminAuthManager) clearFailures(ip string) {
	a.mu.Lock()
	delete(a.attempts, ip)
	a.mu.Unlock()
}

func (a *adminAuthManager) createSession(ttl time.Duration, now time.Time) (rawToken string, expiresAt time.Time, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	rawToken = hex.EncodeToString(raw[:])
	key := hashSessionToken(rawToken)
	expiresAt = now.Add(ttl)

	a.mu.Lock()
	defer a.mu.Unlock()
	// Prune expired sessions first.
	for k, s := range a.sessions {
		if !now.Before(s.expiresAt) {
			delete(a.sessions, k)
		}
	}
	// Cap total sessions by evicting oldest if needed.
	for len(a.sessions) >= maxAdminSessions {
		var oldestKey string
		var oldestTime time.Time
		for k, s := range a.sessions {
			if oldestKey == "" || s.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = s.createdAt
			}
		}
		if oldestKey != "" {
			delete(a.sessions, oldestKey)
		} else {
			break
		}
	}
	a.sessions[key] = adminSession{
		username:  a.username,
		createdAt: now,
		expiresAt: expiresAt,
		seenAt:    now,
		ttl:       ttl,
	}
	a.saveLocked()
	return rawToken, expiresAt, nil
}

func (a *adminAuthManager) validateToken(rawToken string, now time.Time) (string, bool) {
	if len(rawToken) < 32 {
		return "", false
	}
	key := hashSessionToken(rawToken)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[key]
	if !ok {
		return "", false
	}
	if !now.Before(s.expiresAt) {
		delete(a.sessions, key)
		a.saveLocked()
		return "", false
	}
	// Sliding expiry: a use pushes the session out by its TTL again, at most
	// once a minute so a busy console does not write the file per request.
	if s.ttl > 0 && now.Sub(s.seenAt) >= time.Minute {
		s.seenAt = now
		s.expiresAt = now.Add(s.ttl)
		a.sessions[key] = s
		a.saveLocked()
	}
	return s.username, true
}

func (a *adminAuthManager) revokeToken(rawToken string) {
	if rawToken == "" {
		return
	}
	key := hashSessionToken(rawToken)
	a.mu.Lock()
	delete(a.sessions, key)
	a.saveLocked()
	a.mu.Unlock()
}

func hashSessionToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// requestAPIKey is the key a client presented: OpenAI-style Bearer or
// Anthropic-style x-api-key.
func requestAPIKey(r *http.Request) string {
	if got := extractBearer(r.Header.Get("Authorization")); got != "" {
		return got
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// keyListed reports whether got is one of keys in constant time per key. An
// empty list admits nothing: every caller fails closed.
func keyListed(got string, keys []string) bool {
	if got == "" {
		return false
	}
	ok := false
	for _, k := range keys {
		if k != "" && subtle.ConstantTimeCompare([]byte(got), []byte(k)) == 1 {
			ok = true
		}
	}
	return ok
}

// hasAdminAPIKey admits scripted admin calls. Only admin_api_keys count:
// inference keys are handed to every API client and must not manage the
// gateway.
func (s *Server) hasAdminAPIKey(r *http.Request) bool {
	return keyListed(requestAPIKey(r), s.conf().AdminAPIKeys)
}

func (s *Server) sessionFromRequest(r *http.Request) (username string, rawToken string, ok bool) {
	c, err := r.Cookie(adminSessionCookieName)
	if err != nil || c == nil || c.Value == "" {
		return "", "", false
	}
	u, valid := s.adminAuth.validateToken(c.Value, time.Now())
	if !valid {
		return "", "", false
	}
	return u, c.Value, true
}

func (s *Server) withAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, _, ok := s.sessionFromRequest(r); ok {
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.requireAdminCSRF(w, r) {
				return
			}
			next(w, r)
			return
		}
		if s.hasAdminAPIKey(r) {
			next(w, r)
			return
		}
		writeOpenAIError(w, http.StatusUnauthorized, "admin_auth_required", "authentication_error", "Administrator sign-in or valid admin API key required.")
	}
}

// withAdminSession admits only a signed-in administrator (the console's
// session cookie). API keys are refused: they are handed to API clients, and
// what this guards (conversation text, keys, the admin password) must not be
// reachable with one.
func (s *Server) withAdminSession(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if _, _, ok := s.sessionFromRequest(r); !ok {
			writeOpenAIError(w, http.StatusForbidden, "admin_session_required", "authentication_error",
				"Only a signed-in administrator can do this; API keys are refused.")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.requireAdminCSRF(w, r) {
			return
		}
		next(w, r)
	}
}

// EnableAdminSessionState keeps console sign-ins across a restart: only the
// hashed session tokens and their expiry are stored, in the data directory,
// mode 0600. Call it before the server takes requests.
func (s *Server) EnableAdminSessionState(path string) error {
	return s.adminAuth.enablePersistence(path)
}

func (s *Server) handleAdminAuthLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	now := time.Now()
	ip := s.clientIP(r)
	if blocked, retrySec := s.adminAuth.checkRateLimit(ip, now); blocked {
		w.Header().Set("Retry-After", itoa(retrySec))
		writeOpenAIError(w, http.StatusTooManyRequests, "too_many_attempts", "rate_limit_error", "Too many failed sign-in attempts. Try again later.")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	if !s.adminAuth.verifyCredentials(req.Username, req.Password) {
		s.adminAuth.recordFailure(ip, now)
		log.Printf("[admin] failed login attempt ip=%s", ip)
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_credentials", "authentication_error", "Invalid username or password.")
		return
	}
	s.adminAuth.clearFailures(ip)
	ttl := defaultSessionTTL
	if req.Remember {
		ttl = rememberSessionTTL
	}
	tok, exp, err := s.adminAuth.createSession(ttl, now)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "session_error", "api_error", "Failed to create session.")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    tok,
		Path:     "/admin/",
		Expires:  exp,
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   s.isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	log.Printf("[admin] administrator signed in username=%s ip=%s", s.adminAuth.username, ip)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"username":   s.adminAuth.username,
		"expires_at": exp.Unix(),
	})
}

func (s *Server) handleAdminAuthLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	if _, raw, ok := s.sessionFromRequest(r); ok {
		if !s.requireAdminCSRF(w, r) {
			return
		}
		s.adminAuth.revokeToken(raw)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/admin/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

func (s *Server) handleAdminAuthMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	if u, _, ok := s.sessionFromRequest(r); ok {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": true,
			"username":      u,
			"mode":          "session",
		})
		return
	}
	if s.hasAdminAPIKey(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated": true,
			"username":      s.adminAuth.username,
			"mode":          "api_key",
		})
		return
	}
	writeOpenAIError(w, http.StatusUnauthorized, "admin_auth_required", "authentication_error", "Not signed in.")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
