package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/filelock"
	"quick2api/internal/netproxy"
)

// Cooldown kinds distinguish transient throttling from session/monthly quota exhaustion.
const (
	CooldownRateLimited         = "rate_limited"
	CooldownSessionQuota        = "session_quota"
	CooldownMonthlyQuota        = "monthly_quota"
	CooldownSubscriptionExpired = "subscription_expired"
	CooldownAuthFailed          = "auth_failed"
)

// ErrAllCoolingDown reports that every enabled account is cooling down or was
// excluded by the caller, so no account can take the turn right now.
var ErrAllCoolingDown = errors.New("all quick accounts are currently in cooldown")

// Account stores one Amazon Quick social (AWS sso-oidc) account credential.
type Account struct {
	ID                    string  `json:"id"`
	Email                 string  `json:"email,omitempty"`
	DisplayName           string  `json:"display_name,omitempty"`
	Disabled              bool    `json:"disabled,omitempty"`
	ProxyURL              string  `json:"proxy_url,omitempty"`
	TenantURL             string  `json:"tenant_url"`
	IssuerURL             string  `json:"issuer_url,omitempty"`
	Region                string  `json:"region,omitempty"`
	ClientID              string  `json:"client_id"`
	ClientSecret          string  `json:"client_secret"`
	ClientSecretExpiresAt float64 `json:"client_secret_expires_at,omitempty"`
	AccessToken           string  `json:"access_token"`
	AccessTokenExpiry     float64 `json:"access_token_expiry"`
	RefreshToken          string  `json:"refresh_token"`
	RefreshTokenExpiry    float64 `json:"refresh_token_expiry,omitempty"`
	AWSAccountID          string  `json:"aws_account_id,omitempty"`
	ExternalID            string  `json:"external_id,omitempty"`
	// CloudSkillsRestore lists the built-in Quick skills the gateway switched
	// off on this account, so they can be switched back on.
	CloudSkillsRestore *CloudSkillsRestore `json:"cloud_skills_restore,omitempty"`
	// CloudSkillsManual marks an account whose built-in skills an admin
	// switched back on: automatic switching-off leaves it alone until an
	// admin switches them off again.
	CloudSkillsManual bool `json:"cloud_skills_manual,omitempty"`
}

// CloudSkillsRestore names what the gateway switched off, by the call that
// switched it: Skills through skill_toggle, Integrations through
// integration_toggle ("skill:<id>" entries Quick keeps apart from the skill).
type CloudSkillsRestore struct {
	Skills       []string `json:"skills,omitempty"`
	Integrations []string `json:"integrations,omitempty"`
}

// Empty reports whether nothing is left to switch back on.
func (r *CloudSkillsRestore) Empty() bool {
	return r == nil || len(r.Skills)+len(r.Integrations) == 0
}

// Merge returns the union of both lists, keeping r's order first.
func (r *CloudSkillsRestore) Merge(other *CloudSkillsRestore) *CloudSkillsRestore {
	out := &CloudSkillsRestore{}
	for _, list := range []*CloudSkillsRestore{r, other} {
		if list == nil {
			continue
		}
		out.Skills = appendMissing(out.Skills, list.Skills)
		out.Integrations = appendMissing(out.Integrations, list.Integrations)
	}
	return out
}

func appendMissing(dst, src []string) []string {
	for _, v := range src {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

// CloudSkills is the latest read of an account's built-in Quick skills,
// merged across Quick's skill and integration views by bare skill id.
type CloudSkills struct {
	Enabled   []string `json:"enabled"`
	Total     int      `json:"total"`
	CheckedAt int64    `json:"checked_at"`
}

// QuotaInfo holds the latest parsed profile/usage snapshot for an account.
type QuotaInfo struct {
	MonthlyUsed      int    `json:"monthly_used"`
	MonthlyLimit     int    `json:"monthly_limit"`
	MonthlyPercent   int    `json:"monthly_percent"`
	MonthlyResetsAt  int64  `json:"monthly_resets_at,omitempty"`
	SessionUsed      int    `json:"session_used"`
	SessionLimit     int    `json:"session_limit"`
	SessionPercent   int    `json:"session_percent"`
	SessionResetsAt  int64  `json:"session_resets_at,omitempty"`
	SessionResumeMin int    `json:"session_resume_in_minutes,omitempty"`
	SubscriptionType string `json:"subscription_type,omitempty"`
	TrialStatus      string `json:"trial_status,omitempty"`
	UpdatedAt        int64  `json:"updated_at"`
}

// AccountStatus is a secret-free status snapshot for /healthz and /admin/status.
type AccountStatus struct {
	ID                   string     `json:"id"`
	Email                string     `json:"email,omitempty"`
	DisplayName          string     `json:"display_name,omitempty"`
	Disabled             bool       `json:"disabled"`
	Region               string     `json:"region"`
	TenantHost           string     `json:"tenant_host"`
	Proxy                string     `json:"proxy,omitempty"`
	AccessExpiresInSec   int64      `json:"access_expires_in_sec"`
	RefreshExpiresInSec  int64      `json:"refresh_expires_in_sec,omitempty"`
	CooldownRemainingSec int64      `json:"cooldown_remaining_sec"`
	CooldownKind         string     `json:"cooldown_kind,omitempty"`
	CooldownUntil        string     `json:"cooldown_until,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	HasRefreshToken      bool       `json:"has_refresh_token"`
	Quota                *QuotaInfo `json:"quota,omitempty"`
	// CloudSkills is unset until the account's built-in skills are checked.
	CloudSkills *CloudSkills `json:"cloud_skills,omitempty"`
	// CloudSkillsRestorable counts the skills the gateway can switch back on.
	CloudSkillsRestorable int  `json:"cloud_skills_restorable,omitempty"`
	CloudSkillsManual     bool `json:"cloud_skills_manual,omitempty"`
}

// ReloadResult summarizes changes detected during an atomic accounts.json hot reload.
type ReloadResult struct {
	Total        int      `json:"total"`
	Enabled      int      `json:"enabled"`
	Added        []string `json:"added,omitempty"`
	Removed      []string `json:"removed,omitempty"`
	Disabled     []string `json:"disabled,omitempty"`
	ProxyChanged []string `json:"proxy_changed,omitempty"`
	Updated      []string `json:"updated,omitempty"`
}

type accountRuntime struct {
	mu            sync.Mutex // serializes OIDC token refresh for this account
	cooldownUntil time.Time
	cooldownKind  string
	rateStreak    int
	lastError     string
	quota         *QuotaInfo
	cloudSkills   *CloudSkills
	// turns counts completed turns since quota was last recorded, so busy
	// accounts are re-measured sooner than idle ones.
	turns int
	// failures is a decaying count of attempts that failed on the account's
	// connection, as of failedAt.
	failures float64
	failedAt time.Time
}

// Store manages the account pool, quota-weighted selection, cooldowns, per-account proxies, and OIDC refresh.
type Store struct {
	path string
	// refreshLead (a time.Duration) and globalProxy (a string) change at
	// runtime: SetRefreshLead, SetGlobalProxy.
	refreshLead atomic.Int64
	globalProxy atomic.Value
	baseTr      *http.Transport
	oidcBaseURL string // optional override for unit tests; empty -> https://oidc.<region>.amazonaws.com

	clientMu    sync.Mutex
	httpClients map[string]*http.Client // keyed by effective resolved proxy URL

	mu       sync.RWMutex
	accounts []*Account
	runtime  map[string]*accountRuntime
	// random draws account selections; tests make it deterministic.
	random func() float64
	// deleted holds IDs removed by DeleteAccount whose removal is not yet on
	// disk, so the merging save drops them instead of keeping the file entry.
	deleted map[string]struct{}
	// quotaStopPercent (0 = off) cools an account down at this session or
	// monthly usage percentage, before Quick itself starts refusing turns.
	quotaStopPercent atomic.Int32
}

type accountsFileEnvelope struct {
	Accounts []*Account `json:"accounts"`
}

var regionInHostRe = regexp.MustCompile(`\.([a-z]{2}-[a-z]+-\d+)\.`)

// NewStore loads accounts from path and prepares per-proxy OIDC HTTP transports.
func NewStore(path string, refreshLead time.Duration, globalProxy string) (*Store, error) {
	if err := netproxy.Validate(globalProxy); err != nil {
		return nil, fmt.Errorf("global %w", err)
	}
	baseTr := &http.Transport{
		MaxIdleConns:        32,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	s := &Store{
		path:        path,
		baseTr:      baseTr,
		httpClients: make(map[string]*http.Client),
		runtime:     make(map[string]*accountRuntime),
		random:      rand.Float64,
		deleted:     make(map[string]struct{}),
	}
	s.refreshLead.Store(int64(refreshLead))
	s.globalProxy.Store(strings.TrimSpace(globalProxy))
	if err := s.Load(); err != nil {
		return nil, err
	}
	return s, nil
}

// EffectiveProxyURL resolves an account's outbound proxy URL ("" means direct).
func (s *Store) EffectiveProxyURL(acct Account) string {
	return netproxy.Resolve(acct.ProxyURL, s.globalProxyURL())
}

func (s *Store) httpClientForProxy(effectiveProxy string) (*http.Client, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	if c, ok := s.httpClients[effectiveProxy]; ok {
		return c, nil
	}
	tr, err := netproxy.NewTransport(s.baseTr, effectiveProxy)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Transport: tr, Timeout: 30 * time.Second}
	s.httpClients[effectiveProxy] = c
	return c, nil
}

// ParseAccountsJSONBytes parses, normalizes, and strictly validates accounts JSON
// (supports single object, array, or {"accounts":[...]} envelope; allows explicit empty list).
func ParseAccountsJSONBytes(data []byte) ([]*Account, error) {
	trimmed := bytes.TrimSpace(data)
	var list []*Account
	explicitEmpty := false
	switch {
	case len(trimmed) == 0:
		return nil, errors.New("accounts payload is empty")
	case trimmed[0] == '[':
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("parse accounts array: %w", err)
		}
		explicitEmpty = len(list) == 0
	default:
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rawMap); err != nil {
			return nil, fmt.Errorf("parse accounts JSON: %w", err)
		}
		if rawAccts, hasKey := rawMap["accounts"]; hasKey {
			if err := json.Unmarshal(rawAccts, &list); err != nil {
				return nil, fmt.Errorf("parse accounts list: %w", err)
			}
			explicitEmpty = len(list) == 0
		} else {
			var single Account
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return nil, fmt.Errorf("parse account object: %w", err)
			}
			if single.TenantURL != "" || single.ClientID != "" {
				list = []*Account{&single}
			}
		}
	}
	if len(list) == 0 {
		if explicitEmpty {
			return []*Account{}, nil
		}
		return nil, errors.New("no accounts configured in accounts payload")
	}

	seenIDs := make(map[string]bool, len(list))
	clean := make([]*Account, 0, len(list))
	for i, a := range list {
		if a == nil {
			continue
		}
		a.ID = strings.TrimSpace(a.ID)
		if a.ID == "" {
			a.ID = fmt.Sprintf("account-%d", i+1)
		}
		if seenIDs[a.ID] {
			return nil, fmt.Errorf("duplicate account id %q in accounts file", a.ID)
		}
		seenIDs[a.ID] = true

		a.TenantURL = strings.TrimRight(strings.TrimSpace(a.TenantURL), "/")
		if a.TenantURL == "" {
			return nil, fmt.Errorf("account %s missing tenant_url", a.ID)
		}
		if a.Region == "" {
			a.Region = inferRegion(a.TenantURL, a.ClientID)
		}
		a.ProxyURL = strings.TrimSpace(a.ProxyURL)
		if err := netproxy.Validate(a.ProxyURL); err != nil {
			return nil, fmt.Errorf("account %s: %w", a.ID, err)
		}
		clean = append(clean, a)
	}
	return clean, nil
}

// parseAccountsFile reads, normalizes, and strictly validates an accounts JSON file.
func parseAccountsFile(path string) ([]*Account, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read accounts file %s: %w", path, err)
	}
	return ParseAccountsJSONBytes(data)
}

// Load reads accounts from JSON on initial startup.
func (s *Store) Load() error {
	clean, err := parseAccountsFile(s.path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts = clean
	for _, a := range clean {
		if _, ok := s.runtime[a.ID]; !ok {
			s.runtime[a.ID] = &accountRuntime{}
		}
	}
	return nil
}

// Reload atomically reloads accounts.json without dropping unchanged accounts' runtime state
// or regressing freshly refreshed in-memory tokens. Invalid files are rejected without mutating live state.
func (s *Store) Reload() (ReloadResult, error) {
	incoming, err := parseAccountsFile(s.path)
	if err != nil {
		return ReloadResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	oldByID := make(map[string]*Account, len(s.accounts))
	for _, a := range s.accounts {
		oldByID[a.ID] = a
	}

	newByID := make(map[string]*Account, len(incoming))
	var res ReloadResult
	for _, a := range incoming {
		newByID[a.ID] = a
		delete(s.deleted, a.ID)
		old, existed := oldByID[a.ID]
		if !existed {
			res.Added = append(res.Added, a.ID)
			s.runtime[a.ID] = &accountRuntime{}
		} else {
			// Preserve newer in-memory refreshed tokens and discovered profile metadata when disk
			// holds an older snapshot for the exact same credential identity.
			if old.ClientID == a.ClientID && old.TenantURL == a.TenantURL {
				if old.AccessToken != "" && old.AccessTokenExpiry > a.AccessTokenExpiry {
					a.AccessToken = old.AccessToken
					a.AccessTokenExpiry = old.AccessTokenExpiry
					if old.RefreshToken != "" && old.RefreshToken != a.RefreshToken {
						a.RefreshToken = old.RefreshToken
					}
				}
				if a.Email == "" && old.Email != "" {
					a.Email = old.Email
				}
				if a.DisplayName == "" && old.DisplayName != "" {
					a.DisplayName = old.DisplayName
				}
				if a.AWSAccountID == "" && old.AWSAccountID != "" {
					a.AWSAccountID = old.AWSAccountID
				}
				if a.ExternalID == "" && old.ExternalID != "" {
					a.ExternalID = old.ExternalID
				}
			}
			oldEffProxy := netproxy.Resolve(old.ProxyURL, s.globalProxyURL())
			newEffProxy := netproxy.Resolve(a.ProxyURL, s.globalProxyURL())
			if oldEffProxy != newEffProxy {
				res.ProxyChanged = append(res.ProxyChanged, a.ID)
			}
			if a.Disabled && !old.Disabled {
				res.Disabled = append(res.Disabled, a.ID)
			}
			if old.TenantURL != a.TenantURL || old.Disabled != a.Disabled || oldEffProxy != newEffProxy ||
				old.ClientID != a.ClientID || old.RefreshToken != a.RefreshToken {
				res.Updated = append(res.Updated, a.ID)
			}
		}
		if !a.Disabled {
			res.Enabled++
		}
	}
	for id := range oldByID {
		if _, stillPresent := newByID[id]; !stillPresent {
			res.Removed = append(res.Removed, id)
			delete(s.runtime, id)
		}
	}

	s.accounts = incoming
	res.Total = len(incoming)
	return res, nil
}

// SetAccountProxy updates and atomically persists one account's proxy_url.
// Rolls back the in-memory field if disk persistence fails. Returns whether the effective proxy changed.
func (s *Store) SetAccountProxy(id, proxyURL string) (changed bool, status AccountStatus, err error) {
	proxyURL = strings.TrimSpace(proxyURL)
	if err := netproxy.Validate(proxyURL); err != nil {
		return false, AccountStatus{}, err
	}
	s.mu.Lock()
	var target *Account
	for _, a := range s.accounts {
		if a.ID == id {
			target = a
			break
		}
	}
	if target == nil {
		s.mu.Unlock()
		return false, AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	oldRaw := target.ProxyURL
	oldEff := netproxy.Resolve(oldRaw, s.globalProxyURL())
	newEff := netproxy.Resolve(proxyURL, s.globalProxyURL())
	target.ProxyURL = proxyURL
	if saveErr := s.saveLocked(); saveErr != nil {
		target.ProxyURL = oldRaw
		s.mu.Unlock()
		return false, AccountStatus{}, fmt.Errorf("persist account proxy: %w", saveErr)
	}
	st := s.statusLocked(target, time.Now())
	s.mu.Unlock()
	return oldEff != newEff, st, nil
}

// SetAccountDisabled toggles an account's disabled flag and atomically persists accounts.json.
func (s *Store) SetAccountDisabled(id string, disabled bool) (changed bool, status AccountStatus, err error) {
	s.mu.Lock()
	var target *Account
	for _, a := range s.accounts {
		if a.ID == id {
			target = a
			break
		}
	}
	if target == nil {
		s.mu.Unlock()
		return false, AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	oldVal := target.Disabled
	target.Disabled = disabled
	if oldVal != disabled {
		if saveErr := s.saveLocked(); saveErr != nil {
			target.Disabled = oldVal
			s.mu.Unlock()
			return false, AccountStatus{}, fmt.Errorf("persist account state: %w", saveErr)
		}
	}
	st := s.statusLocked(target, time.Now())
	s.mu.Unlock()
	return oldVal != disabled, st, nil
}

// DeleteAccount removes an account from the pool and atomically persists accounts.json.
func (s *Store) DeleteAccount(id string) (bool, error) {
	s.mu.Lock()
	idx := -1
	for i, a := range s.accounts {
		if a.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return false, fmt.Errorf("account %q not found", id)
	}
	oldSlice := make([]*Account, len(s.accounts))
	copy(oldSlice, s.accounts)
	s.accounts = append(s.accounts[:idx], s.accounts[idx+1:]...)
	s.deleted[id] = struct{}{}
	if saveErr := s.saveLocked(); saveErr != nil {
		s.accounts = oldSlice
		delete(s.deleted, id)
		s.mu.Unlock()
		return false, fmt.Errorf("persist account deletion: %w", saveErr)
	}
	delete(s.runtime, id)
	s.mu.Unlock()
	return true, nil
}

// GetAccount returns a copy of a specific account by ID.
func (s *Store) GetAccount(id string) (Account, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if a.ID == id {
			return *a, true
		}
	}
	return Account{}, false
}

// AccountsSnapshot returns copies of all configured accounts.
func (s *Store) AccountsSnapshot() []Account {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Account, 0, len(s.accounts))
	for _, a := range s.accounts {
		out = append(out, *a)
	}
	return out
}

func inferRegion(tenantURL, clientID string) string {
	if m := regionInHostRe.FindStringSubmatch(tenantURL); len(m) == 2 {
		return m[1]
	}
	if clientID != "" {
		dec, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(clientID, "="))
		if err == nil {
			if idx := strings.LastIndex(string(dec), ":"); idx > 0 && idx+1 < len(dec) {
				cand := string(dec[idx+1:])
				if strings.Count(cand, "-") == 2 {
					return cand
				}
			}
		}
	}
	return "us-east-1"
}

// AccountCount returns total enabled accounts.
func (s *Store) AccountCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, a := range s.accounts {
		if !a.Disabled {
			n++
		}
	}
	return n
}

func (s *Store) statusLocked(a *Account, now time.Time) AccountStatus {
	rt := s.runtime[a.ID]
	var cd int64
	var cdKind, cdUntil, lastErr string
	var quotaCopy *QuotaInfo
	var skillsCopy *CloudSkills
	if rt != nil {
		if now.Before(rt.cooldownUntil) {
			cd = int64(rt.cooldownUntil.Sub(now).Seconds())
			if cd < 1 {
				cd = 1
			}
			cdKind = rt.cooldownKind
			cdUntil = rt.cooldownUntil.UTC().Format(time.RFC3339)
		}
		lastErr = rt.lastError
		if rt.quota != nil {
			qc := *rt.quota
			quotaCopy = &qc
		}
		if rt.cloudSkills != nil {
			sc := *rt.cloudSkills
			skillsCopy = &sc
		}
	}
	host := ""
	if u, err := url.Parse(a.TenantURL); err == nil {
		host = u.Host
	}
	var accessIn int64
	if a.AccessTokenExpiry > 0 {
		accessIn = int64(a.AccessTokenExpiry) - now.Unix()
	}
	var refreshIn int64
	if a.RefreshTokenExpiry > 0 {
		refreshIn = int64(a.RefreshTokenExpiry) - now.Unix()
	}
	proxyDisplay := netproxy.Redact(a.ProxyURL)
	if global := s.globalProxyURL(); proxyDisplay == "" && global != "" {
		proxyDisplay = netproxy.Redact(global) + " (global)"
	}
	st := AccountStatus{
		ID:                   a.ID,
		Email:                a.Email,
		DisplayName:          a.DisplayName,
		Disabled:             a.Disabled,
		Region:               a.Region,
		TenantHost:           host,
		Proxy:                proxyDisplay,
		AccessExpiresInSec:   accessIn,
		RefreshExpiresInSec:  refreshIn,
		CooldownRemainingSec: cd,
		CooldownKind:         cdKind,
		CooldownUntil:        cdUntil,
		LastError:            lastErr,
		HasRefreshToken:      a.RefreshToken != "",
		Quota:                quotaCopy,
		CloudSkills:          skillsCopy,
	}
	st.CloudSkillsManual = a.CloudSkillsManual
	if r := a.CloudSkillsRestore; r != nil {
		st.CloudSkillsRestorable = len(r.Skills) + len(r.Integrations)
	}
	return st
}

// Statuses returns secret-free status snapshots for all accounts.
func (s *Store) Statuses() []AccountStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	out := make([]AccountStatus, 0, len(s.accounts))
	for _, a := range s.accounts {
		out = append(out, s.statusLocked(a, now))
	}
	return out
}

// PickAccount selects an available account and ensures its access token is fresh.
func (s *Store) PickAccount(ctx context.Context) (Account, error) {
	return s.PickAccountExcluding(ctx, nil, nil)
}

// LoadFunc reports how many of an account's Quick connections are free and
// how many it may hold.
type LoadFunc func(accountID string) (free, capacity int)

// PickAccountExcluding selects an available account not in exclude. Each
// candidate is drawn with probability proportional to its weight: quota
// left, free connections (from load, when given) and recent health. A
// weighted draw, not the best account, so that concurrent new conversations
// spread over the good accounts instead of piling onto one.
func (s *Store) PickAccountExcluding(ctx context.Context, exclude map[string]bool, load LoadFunc) (Account, error) {
	type candidate struct {
		id     string
		weight float64
	}
	s.mu.RLock()
	hasEnabled := false
	now := time.Now()
	ready := make([]candidate, 0, len(s.accounts))
	for _, a := range s.accounts {
		if a.Disabled {
			continue
		}
		hasEnabled = true
		if !exclude[a.ID] && s.availableLocked(a, now) {
			ready = append(ready, candidate{id: a.ID, weight: s.weightLocked(a.ID, now)})
		}
	}
	s.mu.RUnlock()

	if !hasEnabled {
		return Account{}, errors.New("no enabled quick accounts")
	}
	if len(ready) == 0 {
		return Account{}, ErrAllCoolingDown
	}

	total := 0.0
	for i := range ready {
		// Outside s.mu: load reads the connection manager's own lock.
		if load != nil {
			ready[i].weight *= loadFactor(load(ready[i].id))
		}
		total += ready[i].weight
	}
	chosen := ready[len(ready)-1].id
	draw := s.random() * total
	for _, c := range ready {
		if draw < c.weight {
			chosen = c.id
			break
		}
		draw -= c.weight
	}
	return s.EnsureFresh(ctx, chosen, false)
}

const (
	// unknownQuotaWeight stands in for an account whose quota has not been
	// measured yet: average, so it gets traffic until its numbers arrive.
	unknownQuotaWeight = 0.5
	// minPickWeight keeps every available account drawable.
	minPickWeight = 0.01
	// failureHalfLife is how fast recorded connection failures are forgiven.
	failureHalfLife = 10 * time.Minute
)

// weightLocked is an account's selection weight before connection load: the
// share of its session quota left times the share of its monthly quota
// left, so usage evens out across the pool, discounted by recent failures.
func (s *Store) weightLocked(id string, now time.Time) float64 {
	rt := s.runtime[id]
	if rt == nil {
		return unknownQuotaWeight
	}
	weight := unknownQuotaWeight
	if q := rt.quota; q != nil {
		weight = quotaLeft(q.SessionUsed, q.SessionLimit, q.SessionPercent) *
			quotaLeft(q.MonthlyUsed, q.MonthlyLimit, q.MonthlyPercent)
	}
	weight /= 1 + decayedFailures(rt.failures, rt.failedAt, now)
	return max(weight, minPickWeight)
}

// quotaLeft is the unused share of a quota window, from whichever of
// percent and used/limit Quick reported (the larger use wins). A window
// Quick reports nothing for counts as unused.
func quotaLeft(used, limit, percent int) float64 {
	share := float64(percent) / 100
	if limit > 0 {
		share = max(share, float64(used)/float64(limit))
	}
	return 1 - min(max(share, 0), 1)
}

// loadFactor scales an account's weight by its free connections; an account
// with none left still counts a little, since an idle session can be retired
// for one.
func loadFactor(free, capacity int) float64 {
	if capacity <= 0 {
		return 1
	}
	return float64(min(max(free, 0), capacity)+1) / float64(capacity+1)
}

// decayedFailures halves a failure count every failureHalfLife since at.
func decayedFailures(count float64, at, now time.Time) float64 {
	if count == 0 || at.IsZero() {
		return 0
	}
	return count * math.Exp2(-now.Sub(at).Seconds()/failureHalfLife.Seconds())
}

// NoteFailure records an attempt that failed on the account's connection
// (it would not open, dropped or stalled). Recent failures lower the
// account's weight for new conversations until they decay.
func (s *Store) NoteFailure(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		now := time.Now()
		rt.failures = decayedFailures(rt.failures, rt.failedAt, now) + 1
		rt.failedAt = now
	}
}

// QuotaDue lists enabled accounts whose quota snapshot is missing, older
// than maxAge, or behind by at least maxTurns completed turns; never-measured
// accounts first, then the oldest snapshots.
func (s *Store) QuotaDue(now time.Time, maxAge time.Duration, maxTurns int) []string {
	type due struct {
		id      string
		updated int64
	}
	s.mu.RLock()
	list := make([]due, 0, len(s.accounts))
	for _, a := range s.accounts {
		if a.Disabled {
			continue
		}
		rt := s.runtime[a.ID]
		var updated int64
		if rt != nil && rt.quota != nil {
			updated = rt.quota.UpdatedAt
		}
		stale := updated == 0 || now.Sub(time.Unix(updated, 0)) >= maxAge
		if stale || (rt != nil && maxTurns > 0 && rt.turns >= maxTurns) {
			list = append(list, due{id: a.ID, updated: updated})
		}
	}
	s.mu.RUnlock()
	sort.SliceStable(list, func(i, j int) bool { return list[i].updated < list[j].updated })
	ids := make([]string, len(list))
	for i, d := range list {
		ids[i] = d.id
	}
	return ids
}

// EnsureAvailable prepares a preferred account for routing only if it is enabled
// and outside cooldown. Administrative refreshes can still use EnsureFresh.
func (s *Store) EnsureAvailable(ctx context.Context, id string) (Account, error) {
	if !s.isAvailable(id) {
		return Account{}, fmt.Errorf("account %q is unavailable", id)
	}
	acct, err := s.EnsureFresh(ctx, id, false)
	if err != nil {
		return Account{}, err
	}
	if !s.isAvailable(id) {
		return Account{}, fmt.Errorf("account %q became unavailable during refresh", id)
	}
	return acct, nil
}

func (s *Store) isAvailable(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if a.ID == id {
			return s.availableLocked(a, time.Now())
		}
	}
	return false
}

func (s *Store) availableLocked(a *Account, now time.Time) bool {
	rt := s.runtime[a.ID]
	return !a.Disabled && (rt == nil || !now.Before(rt.cooldownUntil))
}

// NextAvailable reports the earliest moment an enabled account is out of
// cooldown: now or earlier when one is already available. ok is false when no
// account is enabled, so no wait will help.
func (s *Store) NextAvailable() (at time.Time, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if a.Disabled {
			continue
		}
		var until time.Time
		if rt := s.runtime[a.ID]; rt != nil {
			until = rt.cooldownUntil
		}
		if !ok || until.Before(at) {
			at, ok = until, true
		}
	}
	return at, ok
}

// EnsureFresh returns a specific account with a valid token (optionally forcing refresh).
func (s *Store) EnsureFresh(ctx context.Context, id string, force bool) (Account, error) {
	s.mu.RLock()
	var acct *Account
	var rt *accountRuntime
	for _, a := range s.accounts {
		if a.ID == id {
			acct = a
			rt = s.runtime[id]
			break
		}
	}
	if acct == nil {
		s.mu.RUnlock()
		return Account{}, fmt.Errorf("account %q not found", id)
	}
	snap := *acct
	s.mu.RUnlock()

	if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(time.Duration(s.refreshLead.Load()))) {
		return snap, nil
	}

	// Serialize refresh per account.
	rt.mu.Lock()
	defer rt.mu.Unlock()

	// Re-check after acquiring per-account refresh lock.
	s.mu.RLock()
	acct = nil
	for _, a := range s.accounts {
		if a.ID == id {
			acct = a
			break
		}
	}
	if acct == nil {
		s.mu.RUnlock()
		return Account{}, fmt.Errorf("account %q removed during refresh", id)
	}
	snap = *acct
	s.mu.RUnlock()
	if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(time.Duration(s.refreshLead.Load()))) {
		return snap, nil
	}

	if snap.RefreshToken == "" || snap.ClientID == "" || snap.ClientSecret == "" {
		if snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now()) {
			return snap, nil
		}
		return Account{}, fmt.Errorf("account %s cannot refresh: missing client_id/client_secret/refresh_token", id)
	}

	refreshed, err := s.doOIDCRefresh(ctx, snap)
	if err != nil {
		s.mu.Lock()
		if curRT, ok := s.runtime[id]; ok {
			curRT.lastError = err.Error()
		}
		s.mu.Unlock()
		// If token isn't actually expired yet and this was a proactive refresh, still serve current token.
		if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(30*time.Second)) {
			log.Printf("[auth] proactive refresh failed for %s (%v); using existing non-expired token", id, err)
			return snap, nil
		}
		return Account{}, fmt.Errorf("refresh account %s: %w", id, err)
	}

	s.mu.Lock()
	// Re-resolve pointer in case Reload replaced the slice while OIDC HTTP was in-flight.
	var liveAcct *Account
	for _, a := range s.accounts {
		if a.ID == id {
			liveAcct = a
			break
		}
	}
	out := refreshed
	var persistErr error
	if liveAcct != nil {
		liveAcct.AccessToken = refreshed.AccessToken
		liveAcct.AccessTokenExpiry = refreshed.AccessTokenExpiry
		if refreshed.RefreshToken != "" {
			liveAcct.RefreshToken = refreshed.RefreshToken
		}
		if curRT, ok := s.runtime[id]; ok {
			curRT.lastError = ""
		}
		out = *liveAcct
		persistErr = s.saveLocked()
	}
	s.mu.Unlock()

	if persistErr != nil {
		log.Printf("[auth] WARNING: refreshed %s in memory but failed to persist accounts file: %v", id, persistErr)
	} else if liveAcct != nil {
		log.Printf("[auth] refreshed access token for %s (expires_in=%ds, rotated=%v)",
			id, int64(out.AccessTokenExpiry)-time.Now().Unix(), refreshed.RefreshToken != "" && refreshed.RefreshToken != snap.RefreshToken)
	}
	return out, nil
}

// MarkCooldown puts an account on temporary cooldown with a generic reason.
func (s *Store) MarkCooldown(id string, d time.Duration, reason string) {
	s.MarkCooldownWithKind(id, CooldownAuthFailed, d, reason)
}

// MarkCooldownWithKind sets an account's cooldown with an explicit kind and duration.
func (s *Store) MarkCooldownWithKind(id, kind string, d time.Duration, reason string) {
	if d <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		until := time.Now().Add(d)
		if until.After(rt.cooldownUntil) {
			rt.cooldownUntil = until
			rt.cooldownKind = kind
		}
		if reason != "" {
			rt.lastError = reason
		}
	}
}

// MarkRateLimited applies short bounded exponential backoff (1m -> 2m -> 4m -> 8m, max 15m)
// for transient throttling without over-penalizing healthy accounts.
func (s *Store) MarkRateLimited(id, reason string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runtime[id]
	if !ok {
		return 0
	}
	d := time.Minute << min(rt.rateStreak, 4)
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	rt.rateStreak++
	rt.cooldownUntil = time.Now().Add(d)
	rt.cooldownKind = CooldownRateLimited
	if reason != "" {
		rt.lastError = reason
	}
	return d
}

// NoteSuccess resets transient rate-limit streaks and clears stale error labels after a clean turn.
func (s *Store) NoteSuccess(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		rt.rateStreak = 0
		rt.lastError = ""
		rt.turns++
		if !time.Now().Before(rt.cooldownUntil) {
			rt.cooldownKind = ""
		}
	}
}

// ResetCooldown clears active cooldowns for one account, or all accounts when id == "".
func (s *Store) ResetCooldown(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	cleared := 0
	for acctID, rt := range s.runtime {
		if id != "" && acctID != id {
			continue
		}
		if !rt.cooldownUntil.IsZero() || rt.cooldownKind != "" || rt.rateStreak > 0 {
			cleared++
		}
		rt.cooldownUntil = time.Time{}
		rt.cooldownKind = ""
		rt.rateStreak = 0
		rt.lastError = ""
	}
	return cleared
}

// UpdateProfile updates an account's non-secret identity metadata (email, display_name,
// aws_account_id, external_id) learned from Quick's WS connected frame and atomically
// persists accounts.json only when a field actually changed.
func (s *Store) UpdateProfile(id, email, displayName, awsAccountID, externalID string) bool {
	email = strings.TrimSpace(email)
	displayName = strings.TrimSpace(displayName)
	awsAccountID = strings.TrimSpace(awsAccountID)
	externalID = strings.TrimSpace(externalID)
	if email == "" && displayName == "" && awsAccountID == "" && externalID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var target *Account
	for _, a := range s.accounts {
		if a.ID == id {
			target = a
			break
		}
	}
	if target == nil {
		return false
	}
	changed := false
	if email != "" && target.Email != email {
		target.Email = email
		changed = true
	}
	if displayName != "" && target.DisplayName != displayName {
		target.DisplayName = displayName
		changed = true
	}
	if awsAccountID != "" && target.AWSAccountID != awsAccountID {
		target.AWSAccountID = awsAccountID
		changed = true
	}
	if externalID != "" && target.ExternalID != externalID {
		target.ExternalID = externalID
		changed = true
	}
	if !changed {
		return false
	}
	if err := s.saveLocked(); err != nil {
		log.Printf("[auth] warning: failed to persist discovered profile for %s: %v", id, err)
	}
	return true
}

// SetCloudSkills records the latest read of an account's built-in skills.
func (s *Store) SetCloudSkills(id string, info *CloudSkills) (AccountStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.findLocked(id)
	if target == nil {
		return AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	if rt := s.runtime[id]; rt != nil {
		rt.cloudSkills = info
	}
	return s.statusLocked(target, time.Now()), nil
}

// SetCloudSkillsState persists what the gateway may switch back on for an
// account (an empty list clears it) and whether automatic switching-off
// leaves the account alone. Both are rolled back in memory if accounts.json
// cannot be written, so memory never claims more than the file.
func (s *Store) SetCloudSkillsState(id string, restore *CloudSkillsRestore, manual bool) (AccountStatus, error) {
	if restore.Empty() {
		restore = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.findLocked(id)
	if target == nil {
		return AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	oldRestore, oldManual := target.CloudSkillsRestore, target.CloudSkillsManual
	target.CloudSkillsRestore, target.CloudSkillsManual = restore, manual
	if err := s.saveLocked(); err != nil {
		target.CloudSkillsRestore, target.CloudSkillsManual = oldRestore, oldManual
		return AccountStatus{}, fmt.Errorf("persist account state: %w", err)
	}
	return s.statusLocked(target, time.Now()), nil
}

func (s *Store) findLocked(id string) *Account {
	for _, a := range s.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// SetQuotaStopPercent sets the usage percentage at which UpdateQuota cools an
// account down as if its session or monthly quota were exhausted; 0 disables it.
func (s *Store) SetQuotaStopPercent(percent int) {
	s.quotaStopPercent.Store(int32(percent))
}

// SetRefreshLead sets how long before expiry a token is refreshed.
func (s *Store) SetRefreshLead(lead time.Duration) {
	s.refreshLead.Store(int64(lead))
}

// SetGlobalProxy sets the egress proxy of accounts without their own.
func (s *Store) SetGlobalProxy(proxyURL string) error {
	proxyURL = strings.TrimSpace(proxyURL)
	if err := netproxy.Validate(proxyURL); err != nil {
		return err
	}
	s.globalProxy.Store(proxyURL)
	return nil
}

func (s *Store) globalProxyURL() string {
	proxyURL, _ := s.globalProxy.Load().(string)
	return proxyURL
}

// UpdateQuota records the latest Quick profile/usage snapshot and proactively applies
// quota-appropriate cooldowns when monthly, session, or free-trial limits are exhausted,
// or when monthly/session usage reaches the configured quota stop percentage.
func (s *Store) UpdateQuota(id string, q *QuotaInfo) (kind string, dur time.Duration) {
	if q == nil {
		return "", 0
	}
	now := time.Now()
	qc := *q
	if qc.UpdatedAt == 0 {
		qc.UpdatedAt = now.Unix()
	}

	stop := int(s.quotaStopPercent.Load())
	monthlyFull := qc.MonthlyLimit > 0 && (qc.MonthlyUsed >= qc.MonthlyLimit || qc.MonthlyPercent >= 100)
	sessionFull := qc.SessionLimit > 0 && (qc.SessionUsed >= qc.SessionLimit || qc.SessionPercent >= 100)
	var reason string
	switch {
	case qc.TrialStatus != "" && !strings.EqualFold(qc.TrialStatus, "ACTIVE"):
		kind = CooldownSubscriptionExpired
		dur = 24 * time.Hour
		reason = fmt.Sprintf("subscription trial status=%s", qc.TrialStatus)

	case monthlyFull || reachedQuotaStop(qc.MonthlyUsed, qc.MonthlyLimit, qc.MonthlyPercent, stop):
		kind = CooldownMonthlyQuota
		dur = 6 * time.Hour
		if qc.MonthlyResetsAt > now.Unix() {
			untilReset := time.Until(time.Unix(qc.MonthlyResetsAt, 0))
			if untilReset < time.Hour {
				untilReset = time.Hour
			} else if untilReset > 72*time.Hour {
				untilReset = 72 * time.Hour
			}
			dur = untilReset
		}
		reason = quotaCooldownReason("monthly", qc.MonthlyUsed, qc.MonthlyLimit, monthlyFull, stop)

	case sessionFull || reachedQuotaStop(qc.SessionUsed, qc.SessionLimit, qc.SessionPercent, stop):
		kind = CooldownSessionQuota
		dur = 30 * time.Minute
		if qc.SessionResetsAt > now.Unix() {
			untilReset := time.Until(time.Unix(qc.SessionResetsAt, 0))
			if untilReset < 5*time.Minute {
				untilReset = 5 * time.Minute
			} else if untilReset > 6*time.Hour {
				untilReset = 6 * time.Hour
			}
			dur = untilReset
		} else if qc.SessionResumeMin > 0 {
			d := time.Duration(qc.SessionResumeMin) * time.Minute
			if d < 5*time.Minute {
				d = 5 * time.Minute
			} else if d > 6*time.Hour {
				d = 6 * time.Hour
			}
			dur = d
		}
		reason = quotaCooldownReason("session", qc.SessionUsed, qc.SessionLimit, sessionFull, stop)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		rt.quota = &qc
		rt.turns = 0
		if kind != "" && dur > 0 {
			until := now.Add(dur)
			if until.After(rt.cooldownUntil) || rt.cooldownKind == kind || rt.cooldownKind == CooldownRateLimited {
				rt.cooldownUntil = until
				rt.cooldownKind = kind
			}
			rt.lastError = reason
		}
	}
	return kind, dur
}

// reachedQuotaStop reports usage at or past stop percent. Quick may omit the
// percentage, so used/limit counts as well when the limit is known.
func reachedQuotaStop(used, limit, percent, stop int) bool {
	return stop > 0 && (percent >= stop || (limit > 0 && used*100 >= stop*limit))
}

func quotaCooldownReason(window string, used, limit int, exhausted bool, stop int) string {
	if exhausted {
		return fmt.Sprintf("%s quota exhausted (%d/%d)", window, used, limit)
	}
	return fmt.Sprintf("%s quota reached quota_stop_percent=%d (%d/%d)", window, stop, used, limit)
}

// StartBackgroundRefresher periodically refreshes tokens before expiry.
func (s *Store) StartBackgroundRefresher(ctx context.Context) {
	ticker := time.NewTicker(4 * time.Minute)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.mu.RLock()
				ids := make([]string, 0, len(s.accounts))
				for _, a := range s.accounts {
					if !a.Disabled {
						ids = append(ids, a.ID)
					}
				}
				s.mu.RUnlock()
				for _, id := range ids {
					rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
					if _, err := s.EnsureFresh(rctx, id, false); err != nil {
						log.Printf("[auth] background refresh error for %s: %v", id, err)
					}
					cancel()
				}
			}
		}
	}()
}

type oidcTokenRequest struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	GrantType    string `json:"grantType"`
	RefreshToken string `json:"refreshToken"`
}

type oidcTokenResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	TokenType    string `json:"tokenType"`
	ExpiresIn    int64  `json:"expiresIn"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
	Message      string `json:"message"`
}

func (s *Store) doOIDCRefresh(ctx context.Context, acct Account) (Account, error) {
	effProxy := s.EffectiveProxyURL(acct)
	client, err := s.httpClientForProxy(effProxy)
	if err != nil {
		return Account{}, err
	}

	base := s.oidcBaseURL
	if base == "" {
		region := acct.Region
		if region == "" {
			region = "us-east-1"
		}
		base = fmt.Sprintf("https://oidc.%s.amazonaws.com", region)
	}
	endpoint := strings.TrimRight(base, "/") + "/token"

	bodyBytes, err := json.Marshal(oidcTokenRequest{
		ClientID:     acct.ClientID,
		ClientSecret: acct.ClientSecret,
		GrantType:    "refresh_token",
		RefreshToken: acct.RefreshToken,
	})
	if err != nil {
		return Account{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return Account{}, netproxy.SanitizeError(err, effProxy)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Account{}, err
	}

	var parsed oidcTokenResponse
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode != http.StatusOK {
		msg := parsed.ErrorDesc
		if msg == "" {
			msg = parsed.Message
		}
		if msg == "" {
			msg = parsed.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("http %d", resp.StatusCode)
		}
		return Account{}, fmt.Errorf("sso-oidc token refresh failed (%d): %s", resp.StatusCode, msg)
	}
	if parsed.AccessToken == "" {
		return Account{}, errors.New("sso-oidc returned empty accessToken")
	}
	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}

	out := acct
	out.AccessToken = parsed.AccessToken
	out.AccessTokenExpiry = float64(time.Now().Unix() + expiresIn)
	if parsed.RefreshToken != "" {
		out.RefreshToken = parsed.RefreshToken
	}
	return out, nil
}

// accountsLockTimeout bounds the wait for another process (CLI login/import or
// a second server) to finish its read-modify-write of the accounts file.
const accountsLockTimeout = 10 * time.Second

// lockAccountsFile serializes read-modify-write cycles of path across
// processes; the file itself is replaced by rename, so the lock is a sidecar.
func lockAccountsFile(path string) (*filelock.Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := filelock.Acquire(path, accountsLockTimeout)
	if err != nil {
		return nil, fmt.Errorf("lock accounts file: %w", err)
	}
	return lock, nil
}

// readAccountsFileIfExists parses path, or returns no accounts when it is absent.
func readAccountsFileIfExists(path string) ([]*Account, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return parseAccountsFile(path)
}

// saveLocked persists the pool (caller must hold s.mu write lock). Another
// process may have added accounts since this Store last loaded, so the file
// is merged rather than overwritten: every ID held in memory is written from
// memory, IDs deleted here are dropped, and every other file entry is kept.
func (s *Store) saveLocked() error {
	lock, err := lockAccountsFile(s.path)
	if err != nil {
		return err
	}
	defer lock.Release()

	merged := s.accounts
	if onDisk, err := readAccountsFileIfExists(s.path); err != nil {
		log.Printf("[auth] WARNING: cannot re-read %s before saving; writing only in-memory accounts: %v", s.path, err)
	} else {
		merged = mergeAccounts(s.accounts, onDisk, s.deleted)
	}
	if err := writeAccountsAtomic(s.path, merged); err != nil {
		return err
	}
	clear(s.deleted)
	return nil
}

// mergeAccounts keeps the file's order, replacing held IDs with the in-memory
// account, then appends held accounts the file lacks.
func mergeAccounts(held, onDisk []*Account, deleted map[string]struct{}) []*Account {
	pending := make(map[string]*Account, len(held))
	for _, a := range held {
		pending[a.ID] = a
	}
	out := make([]*Account, 0, len(held)+len(onDisk))
	for _, d := range onDisk {
		if a, ok := pending[d.ID]; ok {
			out = append(out, a)
			delete(pending, d.ID)
			continue
		}
		if _, gone := deleted[d.ID]; gone {
			continue
		}
		out = append(out, d)
	}
	for _, a := range held {
		if _, ok := pending[a.ID]; ok {
			out = append(out, a)
		}
	}
	return out
}

func writeAccountsAtomic(path string, accounts []*Account) error {
	env := accountsFileEnvelope{Accounts: accounts}
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".accounts-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// UpsertAccountsFile merges one or more accounts into path (creating it if absent) and persists atomically with 0600 permissions.
func UpsertAccountsFile(path string, incoming []Account) (added []string, updated []string, err error) {
	if len(incoming) == 0 {
		return nil, nil, errors.New("no accounts to upsert")
	}
	lock, err := lockAccountsFile(path)
	if err != nil {
		return nil, nil, err
	}
	defer lock.Release()
	existing, err := readAccountsFileIfExists(path)
	if err != nil {
		return nil, nil, err
	}

	for _, cand := range incoming {
		a := cand
		a.ID = strings.TrimSpace(a.ID)
		a.TenantURL = strings.TrimRight(strings.TrimSpace(a.TenantURL), "/")
		a.ProxyURL = strings.TrimSpace(a.ProxyURL)
		if a.TenantURL == "" {
			return nil, nil, errors.New("account missing tenant_url")
		}
		if err := netproxy.Validate(a.ProxyURL); err != nil {
			return nil, nil, err
		}
		if a.Region == "" {
			a.Region = inferRegion(a.TenantURL, a.ClientID)
		}
		if a.ID == "" {
			a.ID = fmt.Sprintf("account-%d", len(existing)+1)
		}

		matched := -1
		for i, ex := range existing {
			if ex.ID == a.ID ||
				(a.ExternalID != "" && ex.ExternalID == a.ExternalID && ex.TenantURL == a.TenantURL) ||
				(a.Email != "" && strings.EqualFold(ex.Email, a.Email) && ex.TenantURL == a.TenantURL) {
				matched = i
				break
			}
		}
		if matched >= 0 {
			// Preserve existing proxy_url and identity fields if incoming left them empty.
			if a.ProxyURL == "" && existing[matched].ProxyURL != "" {
				a.ProxyURL = existing[matched].ProxyURL
			}
			if a.Email == "" && existing[matched].Email != "" {
				a.Email = existing[matched].Email
			}
			if a.DisplayName == "" && existing[matched].DisplayName != "" {
				a.DisplayName = existing[matched].DisplayName
			}
			if a.AWSAccountID == "" && existing[matched].AWSAccountID != "" {
				a.AWSAccountID = existing[matched].AWSAccountID
			}
			if a.ExternalID == "" && existing[matched].ExternalID != "" {
				a.ExternalID = existing[matched].ExternalID
			}
			// A fresh login carries no skill state; keep what the gateway recorded.
			if a.CloudSkillsRestore.Empty() {
				a.CloudSkillsRestore = existing[matched].CloudSkillsRestore
			}
			a.CloudSkillsManual = a.CloudSkillsManual || existing[matched].CloudSkillsManual
			// Preserve existing ID when matched by ExternalID/Email+TenantURL.
			if existing[matched].ID != "" {
				a.ID = existing[matched].ID
			}
			cp := a
			existing[matched] = &cp
			updated = append(updated, a.ID)
		} else {
			cp := a
			existing = append(existing, &cp)
			added = append(added, a.ID)
		}
	}

	if err := writeAccountsAtomic(path, existing); err != nil {
		return nil, nil, err
	}
	return added, updated, nil
}
