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
	"unicode/utf8"

	"quick2api/internal/netproxy"
	"quick2api/internal/tempfiles"
)

// Cooldown kinds distinguish transient throttling from session/monthly quota exhaustion.
const (
	CooldownRateLimited         = "rate_limited"
	CooldownSessionQuota        = "session_quota"
	CooldownMonthlyQuota        = "monthly_quota"
	CooldownSubscriptionExpired = "subscription_expired"
	CooldownAuthFailed          = "auth_failed"
)

// Auth states mark an account whose refresh token Quick's sign-in service
// refused for good: the token was revoked, or the account was suspended. Such
// an account leaves the pool until it is signed in again or an admin
// re-enables it, instead of asking the service for a token every few minutes.
const (
	AuthRevoked   = "revoked"
	AuthSuspended = "suspended"
)

// ErrAllCoolingDown reports that every enabled account is cooling down or was
// excluded by the caller, so no account can take the turn right now. The text
// is deliberately generic: it is an internal sentinel, and even if it reaches
// a log or a client it must not name the upstream provider or its pool state.
var ErrAllCoolingDown = errors.New("no upstream capacity is available right now")

// Account provider values. ProviderSocial is the default AWS sso-oidc
// sign-in; ProviderGateway is an Amazon Quick enterprise SSO (AIDP Gateway)
// account, whose tokens are refreshed at its own enterprise token endpoint
// and whose cloud routes are addressed through the enterprise gateway RPC.
const (
	ProviderSocial  = "social"
	ProviderGateway = "gateway"
)

// Account stores one Amazon Quick account credential: a social (AWS sso-oidc)
// account, or an enterprise SSO account (Provider == ProviderGateway).
type Account struct {
	ID                    string  `json:"id"`
	Email                 string  `json:"email,omitempty"`
	DisplayName           string  `json:"display_name,omitempty"`
	Disabled              bool    `json:"disabled,omitempty"`
	ProxyURL              string  `json:"proxy_url,omitempty"`
	Provider              string  `json:"provider,omitempty"`
	Edition               string  `json:"edition,omitempty"`
	TenantURL             string  `json:"tenant_url"`
	IssuerURL             string  `json:"issuer_url,omitempty"`
	AuthEndpoint          string  `json:"auth_endpoint,omitempty"`
	TokenEndpoint         string  `json:"token_endpoint,omitempty"`
	Region                string  `json:"region,omitempty"`
	Namespace             string  `json:"namespace,omitempty"`
	AccountName           string  `json:"account_name,omitempty"`
	UserARN               string  `json:"user_arn,omitempty"`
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
	// AuthState is AuthRevoked or AuthSuspended once the sign-in service has
	// refused this account's refresh token for good; empty otherwise.
	AuthState string `json:"auth_state,omitempty"`
	// Tags group accounts for the console (a purchase batch, a supplier);
	// Note is the administrator's free text. Neither changes routing.
	Tags []string `json:"tags,omitempty"`
	Note string   `json:"note,omitempty"`
}

// IsGateway reports whether the account is an enterprise SSO (AIDP Gateway)
// account rather than a social AWS sso-oidc account.
func (a Account) IsGateway() bool {
	return strings.EqualFold(strings.TrimSpace(a.Provider), ProviderGateway)
}

// Limits of an account's tags and note.
const (
	MaxAccountTags    = 8
	MaxAccountTagLen  = 32
	MaxAccountNoteLen = 500
)

// NormalizeTags trims, drops empties and repeats (case-insensitively, first
// spelling kept) and checks the limits.
func NormalizeTags(tags []string) ([]string, error) {
	out := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if utf8.RuneCountInString(tag) > MaxAccountTagLen || strings.ContainsAny(tag, ",\r\n\t") {
			return nil, fmt.Errorf("tag %q: at most %d characters, without commas or line breaks", tag, MaxAccountTagLen)
		}
		key := strings.ToLower(tag)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, tag)
	}
	if len(out) > MaxAccountTags {
		return nil, fmt.Errorf("at most %d tags per account, got %d", MaxAccountTags, len(out))
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// SetAccountMeta replaces an account's tags and note and saves its file.
func (s *Store) SetAccountMeta(id string, tags []string, note string) (AccountStatus, error) {
	tags, err := NormalizeTags(tags)
	if err != nil {
		return AccountStatus{}, err
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > MaxAccountNoteLen {
		return AccountStatus{}, fmt.Errorf("note: at most %d characters", MaxAccountNoteLen)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.findLocked(id)
	if target == nil {
		return AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	oldTags, oldNote := target.Tags, target.Note
	if slices.Equal(oldTags, tags) && oldNote == note {
		return s.statusLocked(target, time.Now()), nil
	}
	target.Tags, target.Note = tags, note
	if err := s.persistLocked(target); err != nil {
		target.Tags, target.Note = oldTags, oldNote
		return AccountStatus{}, fmt.Errorf("persist account: %w", err)
	}
	return s.statusLocked(target, time.Now()), nil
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
	MonthlyUsed     int   `json:"monthly_used"`
	MonthlyLimit    int   `json:"monthly_limit"`
	MonthlyPercent  int   `json:"monthly_percent"`
	MonthlyResetsAt int64 `json:"monthly_resets_at,omitempty"`
	// MonthlySoft is set when the monthly window is the enterprise plan
	// entitlement delivered in profile/usage's overage_monthly bucket (for
	// example Enterprise includes 18 agent hours = 1080 minutes). Usage past
	// the displayed allowance is billable overage, not a hard block, so the
	// pool must not cool the account down at the limit; Quick's own
	// usage_blocked reply still does when an administrator sets a cap.
	MonthlySoft bool `json:"monthly_soft,omitempty"`
	// OverageMonthly is a second monthly window when Quick returns both
	// monthly and overage_monthly: it only counts once the base window is full.
	OverageUsed      int    `json:"overage_used,omitempty"`
	OverageLimit     int    `json:"overage_limit,omitempty"`
	OveragePercent   int    `json:"overage_percent,omitempty"`
	OverageResetsAt  int64  `json:"overage_resets_at,omitempty"`
	SessionUsed      int    `json:"session_used"`
	SessionLimit     int    `json:"session_limit"`
	SessionPercent   int    `json:"session_percent"`
	SessionResetsAt  int64  `json:"session_resets_at,omitempty"`
	SessionResumeMin int    `json:"session_resume_in_minutes,omitempty"`
	SubscriptionType string `json:"subscription_type,omitempty"`
	TrialStatus      string `json:"trial_status,omitempty"`
	// TrialExpiresAt is when the free trial ends (Unix seconds): the
	// account has no quota after it, and a monthly reset later restores none.
	TrialExpiresAt int64 `json:"trial_expires_at,omitempty"`
	UpdatedAt      int64 `json:"updated_at"`
}

// trialEndsBy reports a free trial that ends at or before at.
func (q *QuotaInfo) trialEndsBy(at int64) bool {
	return q != nil && q.TrialExpiresAt > 0 && q.TrialExpiresAt <= at
}

// AccountStatus is a secret-free status snapshot for /healthz and /admin/status.
type AccountStatus struct {
	ID                   string     `json:"id"`
	Email                string     `json:"email,omitempty"`
	DisplayName          string     `json:"display_name,omitempty"`
	Disabled             bool       `json:"disabled"`
	Tags                 []string   `json:"tags,omitempty"`
	Note                 string     `json:"note,omitempty"`
	Region               string     `json:"region"`
	Provider             string     `json:"provider,omitempty"`
	Edition              string     `json:"edition,omitempty"`
	TenantHost           string     `json:"tenant_host"`
	Proxy                string     `json:"proxy,omitempty"`
	AccessExpiresInSec   int64      `json:"access_expires_in_sec"`
	RefreshExpiresInSec  int64      `json:"refresh_expires_in_sec,omitempty"`
	CooldownRemainingSec int64      `json:"cooldown_remaining_sec"`
	CooldownKind         string     `json:"cooldown_kind,omitempty"`
	CooldownUntil        string     `json:"cooldown_until,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	AuthState            string     `json:"auth_state,omitempty"`
	HasRefreshToken      bool       `json:"has_refresh_token"`
	Quota                *QuotaInfo `json:"quota,omitempty"`
	// QuotaAgeSec is how long ago the quota reading was taken; 0 when none.
	QuotaAgeSec int64 `json:"quota_age_sec,omitempty"`
	// CloudSkills is unset until the account's built-in skills are checked.
	CloudSkills *CloudSkills `json:"cloud_skills,omitempty"`
	// CloudSkillsRestorable counts the skills the gateway can switch back on.
	CloudSkillsRestorable int  `json:"cloud_skills_restorable,omitempty"`
	CloudSkillsManual     bool `json:"cloud_skills_manual,omitempty"`
	// Preload is the account's recent first turns that were watched for the
	// client-tool skill; unset until one is seen or when the statistics
	// are off.
	Preload *PreloadInfo `json:"preload,omitempty"`
	// Outposts is the latest reading of the account's device records in
	// Quick; unset until the gateway has read them (the periodic cleanup or
	// the console's refresh).
	Outposts *OutpostInfo `json:"outposts,omitempty"`
	// OutpostsBusy is set while the account's device records are being read
	// or cleaned, by the console or by the background cleanup.
	OutpostsBusy bool `json:"outposts_busy,omitempty"`
	// Isolation is the latest check of the account's agent files and
	// memories; unset until the gateway has checked.
	Isolation *IsolationInfo `json:"isolation,omitempty"`
}

// PreloadInfo counts an account's recent first turns, aged by the preload
// half-life (SetPreloadHalfLife): how many were watched and the percentage of
// them where Quick did not load the client tools.
type PreloadInfo struct {
	Samples     float64 `json:"samples"`
	MissPercent int     `json:"miss_percent"`
}

// OutpostInfo is what the gateway last read of an account's device records:
// every conversation leaves one in the Quick account, and accounts holding
// thousands of them fail to load the client-tool skill far more often
// (docs/internal/preload-miss-investigation.md, sections 16-18). The kinds are
// exclusive: Gateway carry this gateway's connector capability (older ones
// are named "Quick2API ..."), Empty are named after their own id and have no
// tools, Official are Quick's own clients ("device" without that connector),
// Other is the rest. Online counts across the kinds. Removable are the
// records the cleanup may remove now; Removed counts those it removed since
// the gateway started.
type OutpostInfo struct {
	CheckedAt int64 `json:"checked_at"`
	Total     int   `json:"total"`
	Online    int   `json:"online"`
	Gateway   int   `json:"gateway"`
	Empty     int   `json:"empty"`
	Official  int   `json:"official"`
	Other     int   `json:"other"`
	Removable int   `json:"removable"`
	Removed   int   `json:"removed"`
}

// IsolationInfo is what the gateway found an account keeping across
// conversations. Agent files are the model's per-account files, which every
// client of the account could read: FilesRemoved counts those the gateway
// deleted since it started, EmptyFolders the folders left (Quick's API
// deletes files only). MemoriesReset counts the memory resets, each made
// because a memory had come from a conversation.
type IsolationInfo struct {
	CheckedAt     int64 `json:"checked_at"`
	FilesRemoved  int   `json:"files_removed"`
	FilesFailed   int   `json:"files_failed,omitempty"`
	EmptyFolders  int   `json:"empty_folders"`
	MemoriesReset int   `json:"memories_reset"`
}

// SetIsolation records one isolation check of an account.
func (s *Store) SetIsolation(id string, removed, failed, emptyFolders int, memoryReset bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt := s.runtime[id]
	if rt == nil {
		return
	}
	info := IsolationInfo{}
	if rt.isolation != nil {
		info = *rt.isolation
	}
	info.CheckedAt = time.Now().Unix()
	info.FilesRemoved += removed
	info.FilesFailed = failed
	info.EmptyFolders = emptyFolders
	if memoryReset {
		info.MemoriesReset++
	}
	rt.isolation = &info
}

// ReloadResult summarizes what a hot reload of the accounts directory changed.
type ReloadResult struct {
	Total        int      `json:"total"`
	Enabled      int      `json:"enabled"`
	Added        []string `json:"added,omitempty"`
	Removed      []string `json:"removed,omitempty"`
	Disabled     []string `json:"disabled,omitempty"`
	ProxyChanged []string `json:"proxy_changed,omitempty"`
	Updated      []string `json:"updated,omitempty"`
	// Skipped lists the files that could not be used ("name: reason"). An
	// unreadable file keeps the account it held before.
	Skipped []string `json:"skipped,omitempty"`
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
	// activeAt is when the account last ran an attempt (NoteQuotaActivity);
	// it is not persisted.
	activeAt time.Time
	// failures is a decaying count of attempts that failed on the account's
	// connection, as of failedAt.
	failures float64
	failedAt time.Time
	// preloadHits and preloadMisses are decaying counts of first turns whose
	// client-tool skill Quick did or did not load, as of preloadAt.
	preloadHits   float64
	preloadMisses float64
	preloadAt     time.Time
	// outposts is the latest reading of the account's device records and
	// outpostsRemoved how many the gateway has removed since it started.
	outposts        *OutpostInfo
	outpostsRemoved int
	// authStreak counts rejections of a freshly refreshed token since the
	// last clean turn; authAt is when the latest counted one happened.
	authStreak int
	authAt     time.Time
	// dirty marks state that changed since the account's file was written
	// (runtimestate.go); skipNoted that the flush already said the file was
	// edited outside the gateway.
	dirty     bool
	skipNoted bool
	// outpostsBusy marks an account whose device records are being read or
	// cleaned (Manager.lockOutposts); it is not persisted.
	outpostsBusy bool
	// isolation is the latest check of what the account keeps across
	// conversations (quick/isolation.go), totals since the gateway started.
	isolation *IsolationInfo
	// importedAt is when the account was first added to the store (Unix
	// seconds), or 0 when unknown (runtimestate.go's RuntimeState.ImportedAt).
	// It is set once, by UpsertAccounts, and never changed by Load/Reload,
	// which only restore whatever a file already holds.
	importedAt int64
	// firstUsedAt is when a turn first actually ran on the account in this
	// gateway (Unix seconds), or 0 when never used here
	// (runtimestate.go's RuntimeState.FirstUsedAt).
	firstUsedAt int64
	// usageTracked marks an account whose lifecycle has been tracked since
	// it was first added; false with firstUsedAt == 0 means an old account
	// whose usage is unknown (runtimestate.go's RuntimeState.UsageTracked).
	usageTracked bool
}

// Store manages the account pool, quota-weighted selection, cooldowns, per-account proxies, and OIDC refresh.
type Store struct {
	// dir holds one file per account (accountsdir.go).
	dir string
	// refreshLead (a time.Duration) is set by NewStore; globalProxy (a
	// string) changes at runtime: SetGlobalProxy.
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
	// files maps each account ID to the file it was last read from or
	// written to; a rename (a newly learned email) removes the old one.
	files map[string]string
	// stamps maps each account ID to its file's modification time as of the
	// last read or write by this store: a later difference is an outside
	// edit (editedOutsideLocked).
	stamps map[string]time.Time
	// capacity tracks the monthly quota burn seen by this process.
	capacity capacityTracker
	// preloadHalfLife (a time.Duration; 0 = off) is how fast first-turn
	// misses are forgiven: SetPreloadHalfLife.
	preloadHalfLife atomic.Int64
	// quotaObserver is told about each quota reading (SetQuotaObserver).
	quotaObserver atomic.Pointer[QuotaObserver]
	// authLostObserver is told when an account's sign-in is refused for good
	// (SetAuthLostObserver).
	authLostObserver atomic.Pointer[AuthLostObserver]
	// readOnly is set by SetReadOnly once a successor process owns the
	// account files: nothing may write them or rotate a refresh token after.
	readOnly atomic.Bool
	// priority holds the soft scheduling settings and generation (priority.go);
	// nil or mode off keeps the historical weighted draw unchanged.
	priority atomic.Pointer[priorityConfigState]
	// priorityMu guards freshOpenUntil, the hysteresis deadline through
	// which fresh accounts stay open after a capacity trigger (priority.go),
	// and autoReleased, the fresh accounts auto mode has already opened.
	priorityMu     sync.Mutex
	freshOpenUntil time.Time
	autoReleased   map[string]bool
}

// ErrReadOnly is what a change to the account files, or a token refresh,
// returns after SetReadOnly.
var ErrReadOnly = errors.New("account store is read-only: another process has taken over the account files")

// SetReadOnly stops every write to the account files and every token refresh
// from now on, for a process handing the files over to its successor: a
// refresh would rotate the refresh token behind the successor's back, and a
// write would race its own. A refresh that would be needed returns
// ErrReadOnly, except that a proactive one (the token is still valid) serves
// the current token. There is no way back.
//
// The runtime state still unsaved is written first, under the same lock that
// guards every change to it, so none is lost between a last flush and the
// switch. It returns how many files it wrote.
func (s *Store) SetReadOnly() (written int, err error) {
	if s.readOnly.Load() {
		return 0, nil
	}
	// Most of the writing in batches, so selection is not stalled meanwhile.
	written, err = s.FlushState()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.accounts {
		rt := s.runtime[a.ID]
		if rt == nil || !rt.dirty || s.editedOutsideLocked(a) {
			continue
		}
		if perr := s.persistLocked(a); perr != nil {
			if err == nil {
				err = fmt.Errorf("save runtime state of %s: %w", a.ID, perr)
			}
		} else {
			written++
		}
	}
	s.readOnly.Store(true)
	return written, err
}

var regionInHostRe = regexp.MustCompile(`\.([a-z]{2}-[a-z]+-\d+)\.`)

// RefreshLead is how long before expiry the gateway refreshes a token.
const RefreshLead = 10 * time.Minute

// NewStore loads the accounts in dir, creating it if missing, and prepares
// per-proxy OIDC HTTP transports; refreshLead is how long before expiry a
// token is refreshed.
func NewStore(dir string, refreshLead time.Duration, globalProxy string) (*Store, error) {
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
		dir:         dir,
		baseTr:      baseTr,
		httpClients: make(map[string]*http.Client),
		runtime:     make(map[string]*accountRuntime),
		random:      rand.Float64,
		files:       make(map[string]string),
		stamps:      make(map[string]time.Time),
	}
	s.refreshLead.Store(int64(refreshLead))
	s.globalProxy.Store(strings.TrimSpace(globalProxy))
	// Account files are written atomically next to their target; a process
	// killed mid-write leaves one of these temp files behind.
	_, _ = tempfiles.Sweep(dir, ".*.tmp", tempfiles.StaleAge)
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

// ParseAccountsJSONBytes parses and checks pasted or uploaded accounts JSON:
// a single object, an array, or the {"accounts":[...]} envelope; an explicit
// empty list is allowed. An account may leave its ID empty; importing it
// assigns one.
func ParseAccountsJSONBytes(data []byte) ([]*Account, error) {
	trimmed := bytes.TrimSpace(data)
	var list []*Account
	var entries []json.RawMessage
	listErr := "parse accounts array"
	explicitEmpty := false
	switch {
	case len(trimmed) == 0:
		return nil, errors.New("accounts payload is empty")
	case trimmed[0] == '[':
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("%s: %w", listErr, err)
		}
		explicitEmpty = len(entries) == 0
	default:
		var rawMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &rawMap); err != nil {
			return nil, fmt.Errorf("parse accounts JSON: %w", err)
		}
		rawAccts, hasKey := rawMap["accounts"]
		if !hasKey {
			// kuk-888/aws-quick2api exports {"credentials":[...]}.
			rawAccts, hasKey = rawMap["credentials"]
		}
		if hasKey {
			listErr = "parse accounts list"
			if err := json.Unmarshal(rawAccts, &entries); err != nil {
				return nil, fmt.Errorf("%s: %w", listErr, err)
			}
			explicitEmpty = len(entries) == 0
		} else {
			single, err := decodeAccountEntry(trimmed)
			if err != nil {
				return nil, fmt.Errorf("parse account object: %w", err)
			}
			if single != nil && (single.TenantURL != "" || single.ClientID != "") {
				list = []*Account{single}
			}
		}
	}
	for i, raw := range entries {
		a, err := decodeAccountEntry(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: entry %d: %w", listErr, i+1, err)
		}
		if a != nil {
			list = append(list, a)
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
	for _, a := range list {
		if a == nil {
			continue
		}
		if err := normalizeAccount(a); err != nil {
			return nil, fmt.Errorf("account %s: %w", a.Label(), err)
		}
		if a.ID != "" && seenIDs[a.ID] {
			return nil, fmt.Errorf("duplicate account id %q", a.ID)
		}
		seenIDs[a.ID] = true
		clean = append(clean, a)
	}
	return clean, nil
}

// Load reads the accounts directory on startup. Files that cannot be used
// are logged and skipped.
func (s *Store) Load() error {
	found, err := readAccountsDir(s.dir)
	if err != nil {
		return err
	}
	for _, f := range found.skipped {
		log.Printf("[auth] WARNING: skipped account file %s", f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts = found.accounts
	s.files = found.files
	s.stamps = found.stamps
	now := time.Now()
	for _, a := range found.accounts {
		if _, ok := s.runtime[a.ID]; !ok {
			rt := &accountRuntime{}
			rt.restore(found.state[a.ID], now)
			s.runtime[a.ID] = rt
		}
	}
	return nil
}

// Reload re-reads the accounts directory without dropping unchanged accounts'
// runtime state or regressing freshly refreshed in-memory tokens. A file that
// cannot be read keeps the account it held: a half-finished hand edit is not
// a deletion.
func (s *Store) Reload() (ReloadResult, error) {
	found, err := readAccountsDir(s.dir)
	if err != nil {
		return ReloadResult{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var res ReloadResult
	unreadable := make(map[string]bool, len(found.skipped))
	for _, f := range found.skipped {
		unreadable[f.name] = true
		res.Skipped = append(res.Skipped, f.String())
		log.Printf("[auth] WARNING: skipped account file %s", f)
	}
	incoming := found.accounts
	for _, old := range s.accounts {
		if name := s.files[old.ID]; unreadable[name] {
			if _, readable := found.files[old.ID]; !readable {
				incoming = append(incoming, old)
				found.files[old.ID] = name
				found.stamps[old.ID] = s.stamps[old.ID]
			}
		}
	}
	// Keep the pool in file name order, as a fresh start would load it.
	sort.SliceStable(incoming, func(i, j int) bool { return found.files[incoming[i].ID] < found.files[incoming[j].ID] })

	oldByID := make(map[string]*Account, len(s.accounts))
	for _, a := range s.accounts {
		oldByID[a.ID] = a
	}

	newByID := make(map[string]*Account, len(incoming))
	for _, a := range incoming {
		newByID[a.ID] = a
		old, existed := oldByID[a.ID]
		if !existed {
			res.Added = append(res.Added, a.ID)
			rt := &accountRuntime{}
			rt.restore(found.state[a.ID], time.Now())
			s.runtime[a.ID] = rt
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
				if a.Provider == "" && old.Provider != "" {
					a.Provider = old.Provider
				}
				if a.Edition == "" && old.Edition != "" {
					a.Edition = old.Edition
				}
				if a.AuthEndpoint == "" && old.AuthEndpoint != "" {
					a.AuthEndpoint = old.AuthEndpoint
				}
				if a.TokenEndpoint == "" && old.TokenEndpoint != "" {
					a.TokenEndpoint = old.TokenEndpoint
				}
				if a.Namespace == "" && old.Namespace != "" {
					a.Namespace = old.Namespace
				}
				if a.AccountName == "" && old.AccountName != "" {
					a.AccountName = old.AccountName
				}
				if a.UserARN == "" && old.UserARN != "" {
					a.UserARN = old.UserARN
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
				old.ClientID != a.ClientID || old.RefreshToken != a.RefreshToken || old.Provider != a.Provider {
				res.Updated = append(res.Updated, a.ID)
			}
		}
		if a.usable() {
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
	s.files = found.files
	s.stamps = found.stamps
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
	if saveErr := s.persistLocked(target); saveErr != nil {
		target.ProxyURL = oldRaw
		s.mu.Unlock()
		return false, AccountStatus{}, fmt.Errorf("persist account proxy: %w", saveErr)
	}
	st := s.statusLocked(target, time.Now())
	s.mu.Unlock()
	return oldEff != newEff, st, nil
}

// SetAccountDisabled toggles an account's disabled flag and persists it.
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
	oldVal, oldAuth := target.Disabled, target.AuthState
	target.Disabled = disabled
	if !disabled {
		// Enabling an account is how an admin retries one marked revoked.
		target.AuthState = ""
	}
	changed = oldVal != disabled || oldAuth != target.AuthState
	if changed {
		if saveErr := s.persistLocked(target); saveErr != nil {
			target.Disabled, target.AuthState = oldVal, oldAuth
			s.mu.Unlock()
			return false, AccountStatus{}, fmt.Errorf("persist account state: %w", saveErr)
		}
	}
	st := s.statusLocked(target, time.Now())
	s.mu.Unlock()
	return changed, st, nil
}

// DeleteAccount removes an account from the pool and deletes its file.
func (s *Store) DeleteAccount(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := slices.IndexFunc(s.accounts, func(a *Account) bool { return a.ID == id })
	if idx < 0 {
		return false, fmt.Errorf("account %q not found", id)
	}
	if s.readOnly.Load() {
		return false, ErrReadOnly
	}
	name := s.files[id]
	if name == "" {
		name = AccountFileName(s.accounts[idx])
	}
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("persist account deletion: %w", err)
	}
	s.accounts = slices.Delete(s.accounts, idx, idx+1)
	delete(s.files, id)
	delete(s.runtime, id)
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
		if a.usable() {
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
	var quotaAge int64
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
			if qc.UpdatedAt > 0 {
				quotaAge = now.Unix() - qc.UpdatedAt
				if quotaAge < 0 {
					quotaAge = 0
				}
			}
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
		Tags:                 slices.Clone(a.Tags),
		Note:                 a.Note,
		AuthState:            a.AuthState,
		Region:               a.Region,
		Provider:             a.Provider,
		Edition:              a.Edition,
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
		QuotaAgeSec:          quotaAge,
		CloudSkills:          skillsCopy,
	}
	st.CloudSkillsManual = a.CloudSkillsManual
	if r := a.CloudSkillsRestore; r != nil {
		st.CloudSkillsRestorable = len(r.Skills) + len(r.Integrations)
	}
	if rt != nil {
		st.Preload = preloadInfo(rt, time.Duration(s.preloadHalfLife.Load()), now)
		if rt.outposts != nil {
			info := *rt.outposts
			st.Outposts = &info
		}
		st.OutpostsBusy = rt.outpostsBusy
		if rt.isolation != nil {
			info := *rt.isolation
			st.Isolation = &info
		}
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

// HasAvailable reports whether PickAccount could pick an account right now:
// one that is enabled, signed in, out of cooldown and under its quota stop.
func (s *Store) HasAvailable() bool {
	return s.HasAvailableExcluding(nil)
}

// HasAvailableExcluding reports whether any account outside exclude could be
// picked right now.
func (s *Store) HasAvailableExcluding(exclude map[string]bool) bool {
	return s.HasAvailableExcludingSelector(exclude, nil)
}

// HasAvailableExcludingSelector reports whether any usable, available
// account inside exclude and sel exists.
func (s *Store) HasAvailableExcludingSelector(exclude map[string]bool, sel *AccountSelector) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now()
	for _, a := range s.accounts {
		if exclude[a.ID] || !sel.Permits(a.ID) {
			continue
		}
		if a.usable() && s.availableLocked(a, now) {
			return true
		}
	}
	return false
}

// HasAvailableForSelector reports whether any usable, available account
// permitted by sel exists.
func (s *Store) HasAvailableForSelector(sel *AccountSelector) bool {
	return s.HasAvailableExcludingSelector(nil, sel)
}

// AccountCountForSelector counts total usable accounts permitted by sel.
func (s *Store) AccountCountForSelector(sel *AccountSelector) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, a := range s.accounts {
		if a.usable() && sel.Permits(a.ID) {
			n++
		}
	}
	return n
}

// PickAccount selects an available account and ensures its access token is fresh.
func (s *Store) PickAccount(ctx context.Context) (Account, error) {
	return s.PickAccountExcluding(ctx, nil, nil)
}

// LoadFunc reports how many of an account's Quick connections are free and
// how many it may hold.
type LoadFunc func(accountID string) (free, capacity int)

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
// left, so usage evens out across the pool, discounted by recent failures
// and first turns that missed their client tools.
func (s *Store) weightLocked(id string, now time.Time) float64 {
	rt := s.runtime[id]
	if rt == nil {
		return unknownQuotaWeight
	}
	weight := unknownQuotaWeight
	if q := rt.quota; q != nil {
		monthlyShare := 1.0
		if !q.MonthlySoft {
			monthlyShare = quotaLeftAt(q.MonthlyUsed, q.MonthlyLimit, q.MonthlyPercent, q.MonthlyResetsAt, now)
			if monthlyShare <= 0 && overageHasRoom(q) {
				monthlyShare = quotaLeftAt(q.OverageUsed, q.OverageLimit, q.OveragePercent, q.OverageResetsAt, now)
			}
		}
		weight = quotaLeftAt(q.SessionUsed, q.SessionLimit, q.SessionPercent, q.SessionResetsAt, now) * monthlyShare
	}
	weight /= 1 + decayedFailures(rt.failures, rt.failedAt, now)
	weight *= preloadFactor(decayedPreload(rt, time.Duration(s.preloadHalfLife.Load()), now))
	return max(weight, minPickWeight)
}

// quotaLeftAt is quotaLeft for a window whose reset time may have passed: a
// window that has ended counts as unused until the next reading, while a
// cooldown keeps its own expiry.
func quotaLeftAt(used, limit, percent int, resetsAt int64, now time.Time) float64 {
	if resetsAt > 0 && now.Unix() >= resetsAt {
		return 1
	}
	return quotaLeft(used, limit, percent)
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
		rt.dirty = true
	}
}

const (
	// preloadPrior is the number of confirmed first turns every account is
	// assumed to have already, so a lone miss costs little.
	preloadPrior = 4.0
	// minPreloadFactor keeps a demoted account drawable: it still gets the
	// traffic that shows whether it has recovered.
	minPreloadFactor = 0.05
)

// preloadFactor scales an account's weight by the square of the share of its
// recent first turns that did not miss (with preloadPrior confirmed turns
// counted in). Squared, so that an account that mostly misses, whose new
// conversations mostly fail and are retried, gets clearly less than its
// quota alone would give it.
func preloadFactor(hits, misses float64) float64 {
	share := (hits + preloadPrior) / (hits + misses + preloadPrior)
	return max(share*share, minPreloadFactor)
}

// decayedPreload ages an account's first-turn counts to now; both are zero
// when the statistics are off (halfLife <= 0).
func decayedPreload(rt *accountRuntime, halfLife time.Duration, now time.Time) (hits, misses float64) {
	if halfLife <= 0 || rt.preloadAt.IsZero() {
		return 0, 0
	}
	elapsed := max(now.Sub(rt.preloadAt), 0)
	keep := math.Exp2(-elapsed.Seconds() / halfLife.Seconds())
	return rt.preloadHits * keep, rt.preloadMisses * keep
}

func preloadInfo(rt *accountRuntime, halfLife time.Duration, now time.Time) *PreloadInfo {
	hits, misses := decayedPreload(rt, halfLife, now)
	samples := hits + misses
	if samples < 0.05 {
		return nil
	}
	return &PreloadInfo{
		Samples:     math.Round(samples*10) / 10,
		MissPercent: int(math.Round(misses / samples * 100)),
	}
}

// SetPreloadHalfLife sets how long a first turn counts for or against an
// account: the half-life of its recorded outcomes. <= 0 turns the statistics
// off, which also stops them from weighing on account selection.
func (s *Store) SetPreloadHalfLife(d time.Duration) {
	s.preloadHalfLife.Store(int64(max(d, 0)))
}

// NotePreload records a watched first turn: confirmed when Quick loaded the
// client-tool skill before the model started, a miss when it did not.
// Accounts that keep missing get fewer new conversations until the misses
// decay (docs/internal/preload-miss-investigation.md, sections 16-17: on such
// accounts nearly every first turn missed).
func (s *Store) NotePreload(id string, confirmed bool) {
	halfLife := time.Duration(s.preloadHalfLife.Load())
	if halfLife <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runtime[id]
	if !ok {
		return
	}
	now := time.Now()
	rt.preloadHits, rt.preloadMisses = decayedPreload(rt, halfLife, now)
	if confirmed {
		rt.preloadHits++
	} else {
		rt.preloadMisses++
	}
	rt.preloadAt = now
	rt.dirty = true
}

// quotaSettle is how long after an account's last attempt its quota reading
// is complete: Quick posts use minutes late and in batches (a probe saw the
// monthly reading go 2, then 10, then 13 within ten minutes of the traffic).
const quotaSettle = 10 * time.Minute

// NoteQuotaActivity records that an attempt ran on the account, so its quota
// is read again once Quick has posted what the attempt used.
func (s *Store) NoteQuotaActivity(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		rt.activeAt = time.Now()
	}
}

// monthlyReread is how often a monthly-exhausted account is re-read while its
// reset time is still in the future: enough to notice an early reset, rare
// enough not to waste reads on a pool that cannot serve until the new month.
const monthlyReread = 6 * time.Hour

// QuotaDue lists enabled accounts whose quota reading is due: never read,
// older than maxAge, maxTurns turns behind, or taken before a window reset
// that has since passed. A monthly-exhausted account whose reset is still in
// the future is read at most once every monthlyReread; one whose reset has
// passed (the reading predates it) is read at once. A session window whose
// reset has passed is likewise read at once rather than on the periodic
// timer. An account is also due once quotaSettle has passed since its last
// attempt, unless it was read after that: a reading taken during a burst,
// which the turn count asks for, misses what Quick posts late. Never-measured
// accounts come first, then the oldest readings.
func (s *Store) QuotaDue(now time.Time, maxAge time.Duration, maxTurns int) []string {
	type due struct {
		id      string
		updated int64
	}
	s.mu.RLock()
	list := make([]due, 0, len(s.accounts))
	for _, a := range s.accounts {
		if !a.usable() {
			continue
		}
		rt := s.runtime[a.ID]
		if rt == nil || rt.quota == nil {
			list = append(list, due{id: a.ID})
			continue
		}
		q := rt.quota
		updated := q.UpdatedAt
		age := now.Sub(time.Unix(updated, 0))
		monthlyFull := monthlyExhausted(q)
		monthlyReset := q.MonthlyResetsAt > 0 && now.Unix() >= q.MonthlyResetsAt && updated < q.MonthlyResetsAt
		if monthlyFull && !monthlyReset {
			if updated == 0 || age >= monthlyReread {
				list = append(list, due{id: a.ID, updated: updated})
			}
			continue
		}
		sessionReset := q.SessionResetsAt > 0 && now.Unix() >= q.SessionResetsAt && updated < q.SessionResetsAt
		if monthlyReset || sessionReset {
			list = append(list, due{id: a.ID, updated: updated})
			continue
		}
		settled := !rt.activeAt.IsZero() && now.Sub(rt.activeAt) >= quotaSettle &&
			updated < rt.activeAt.Add(quotaSettle).Unix()
		if updated == 0 || age >= maxAge || (maxTurns > 0 && rt.turns >= maxTurns) || settled {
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
	return a.usable() && (rt == nil || !now.Before(rt.cooldownUntil))
}

// NextAvailable reports the earliest moment an enabled account is out of
// cooldown: now or earlier when one is already available. ok is false when no
// account is enabled, so no wait will help.
func (s *Store) NextAvailable() (at time.Time, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		if !a.usable() {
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
	return s.ensureFresh(ctx, id, force, "")
}

// RefreshRejected renews an account's token after Quick refused rejected, the
// access token the failed request carried. When the account already holds a
// newer, still valid token because a concurrent request refreshed it first,
// that token is returned and no second refresh runs: a burst of 401s from one
// stale token costs one sign-in call, not one per request.
func (s *Store) RefreshRejected(ctx context.Context, id, rejected string) (Account, error) {
	return s.ensureFresh(ctx, id, true, rejected)
}

func (s *Store) ensureFresh(ctx context.Context, id string, force bool, rejected string) (Account, error) {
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

	if snap.AuthState != "" {
		return Account{}, authStateError(snap)
	}
	if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(time.Duration(s.refreshLead.Load()))) {
		return snap, nil
	}

	// Serialize refresh per account.
	rt.mu.Lock()
	defer rt.mu.Unlock()

	// Re-check after acquiring per-account refresh lock: a refresh that ran
	// while this call waited may already have renewed the token, or marked
	// the account revoked.
	s.mu.RLock()
	live := s.accountLocked(id)
	if live == nil {
		s.mu.RUnlock()
		return Account{}, fmt.Errorf("account %q removed during refresh", id)
	}
	snap = *live
	s.mu.RUnlock()
	if snap.AuthState != "" {
		return Account{}, authStateError(snap)
	}
	if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(time.Duration(s.refreshLead.Load()))) {
		return snap, nil
	}
	if rejected != "" && snap.AccessToken != "" && snap.AccessToken != rejected &&
		time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(30*time.Second)) {
		return snap, nil
	}

	if snap.RefreshToken == "" || snap.ClientID == "" || (!snap.IsGateway() && snap.ClientSecret == "") || (snap.IsGateway() && snap.TokenEndpoint == "") {
		if snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now()) {
			return snap, nil
		}
		if snap.IsGateway() {
			return Account{}, fmt.Errorf("account %s cannot refresh: missing client_id/token_endpoint/refresh_token", id)
		}
		return Account{}, fmt.Errorf("account %s cannot refresh: missing client_id/client_secret/refresh_token", id)
	}
	if s.readOnly.Load() {
		if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(30*time.Second)) {
			return snap, nil
		}
		return Account{}, fmt.Errorf("refresh account %s: %w", id, ErrReadOnly)
	}

	// The refresh outlives the request that needed it: a client leaving must
	// not fail it (and cool the account down), nor abandon a refresh token
	// AWS may already have rotated.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	refreshed, err := s.doOIDCRefresh(rctx, snap)
	cancel()
	if err != nil {
		var refusal *RefreshError
		state := ""
		if errors.As(err, &refusal) {
			state = refusal.State()
			log.Printf("[auth] token refresh rejected account=%s status=%d code=%q body=%s", id, refusal.Status, refusal.Code, refusal.Body)
		}
		s.mu.Lock()
		if curRT, ok := s.runtime[id]; ok {
			curRT.lastError = err.Error()
		}
		// A refusal of credentials an import replaced meanwhile says nothing
		// about the new ones.
		var lost Account
		lostState, notifyLost := "", false
		if cur := s.accountLocked(id); state != "" && cur != nil && sameCredentials(cur, snap) {
			was := cur.AuthState
			cur.AuthState = state
			if saveErr := s.persistLocked(cur); saveErr != nil {
				log.Printf("[auth] WARNING: %s is %s but the accounts file could not record it: %v", id, state, saveErr)
			}
			log.Printf("[auth] account %s is %s (%v); out of the pool until it is signed in again or re-enabled", id, state, err)
			if was == "" {
				lost, lostState, notifyLost = *cur, state, true
			}
		}
		s.mu.Unlock()
		if notifyLost {
			if obs := s.authLostObserver.Load(); obs != nil {
				(*obs)(lost, lostState)
			}
		}
		// If token isn't actually expired yet and this was a proactive refresh, still serve current token.
		if !force && snap.AccessToken != "" && time.Unix(int64(snap.AccessTokenExpiry), 0).After(time.Now().Add(30*time.Second)) {
			log.Printf("[auth] proactive refresh failed for %s (%v); using existing non-expired token", id, err)
			return snap, nil
		}
		return Account{}, fmt.Errorf("refresh account %s: %w", id, err)
	}

	s.mu.Lock()
	// Re-resolve the account in case Reload replaced the slice while OIDC HTTP was in-flight.
	cur := s.accountLocked(id)
	out := refreshed
	var persistErr error
	replaced := false
	if cur != nil {
		out = *cur
		if sameCredentials(cur, snap) {
			cur.AccessToken = refreshed.AccessToken
			cur.AccessTokenExpiry = refreshed.AccessTokenExpiry
			if refreshed.RefreshToken != "" {
				cur.RefreshToken = refreshed.RefreshToken
			}
			if curRT, ok := s.runtime[id]; ok {
				curRT.lastError = ""
			}
			out = *cur
			persistErr = s.persistLocked(cur)
		} else {
			// An import replaced the credentials during the call; the old
			// refresh token's result must not overwrite the new login.
			replaced = true
		}
	}
	s.mu.Unlock()

	switch {
	case replaced:
		log.Printf("[auth] credentials of %s were replaced while its token refresh ran; dropped the refresh result", id)
	case persistErr != nil:
		log.Printf("[auth] WARNING: refreshed %s in memory but failed to persist accounts file: %v", id, persistErr)
	case cur != nil:
		log.Printf("[auth] refreshed access token for %s (expires_in=%ds, rotated=%v)",
			id, int64(out.AccessTokenExpiry)-time.Now().Unix(), refreshed.RefreshToken != "" && refreshed.RefreshToken != snap.RefreshToken)
	}
	return out, nil
}

// accountLocked finds an account by ID; the caller holds s.mu.
func (s *Store) accountLocked(id string) *Account {
	for _, a := range s.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

// sameCredentials reports whether a still holds the credentials that b was
// read with, that is, no import replaced them since.
func sameCredentials(a *Account, b Account) bool {
	return a.Provider == b.Provider && a.TokenEndpoint == b.TokenEndpoint &&
		a.ClientID == b.ClientID && a.ClientSecret == b.ClientSecret && a.RefreshToken == b.RefreshToken
}

// usable reports whether the pool may route to the account: it is enabled and
// its refresh token has not been refused for good.
func (a *Account) usable() bool { return !a.Disabled && a.AuthState == "" }

func authStateError(a Account) error {
	return fmt.Errorf("account %s is %s and out of the pool: sign it in again or re-enable it", a.ID, a.AuthState)
}

// refreshTimeout bounds one OIDC token refresh, detached from the request
// that asked for it.
const refreshTimeout = 25 * time.Second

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
		rt.dirty = true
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
	rt.dirty = true
	return d
}

// NoteSuccess resets transient rate-limit streaks and clears stale error labels after a clean turn.
func (s *Store) NoteSuccess(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		rt.rateStreak = 0
		rt.authStreak = 0
		if rt.lastError != "" || (!time.Now().Before(rt.cooldownUntil) && rt.cooldownKind != "") {
			rt.dirty = true
		}
		rt.lastError = ""
		rt.turns++
		if !time.Now().Before(rt.cooldownUntil) {
			rt.cooldownKind = ""
		}
	}
}

// authCooldowns is how long an account rests after its first, second and
// further rejections of a freshly refreshed token without a clean turn between.
var authCooldowns = [...]time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute}

// authRejectWindow is the span in which rejections count once: requests that
// were in flight together all see the same refusal.
const authRejectWindow = 5 * time.Second

// NoteAuthRejected records that Quick refused a token that had just been
// refreshed, and cools the account down for longer with each repeat, so one
// that keeps failing stops costing every request a refresh and a retry. It
// returns the cooldown applied.
func (s *Store) NoteAuthRejected(id string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runtime[id]
	if !ok {
		return 0
	}
	now := time.Now()
	if rt.authStreak == 0 || now.Sub(rt.authAt) >= authRejectWindow {
		rt.authStreak++
		rt.authAt = now
	}
	d := authCooldowns[min(rt.authStreak, len(authCooldowns))-1]
	if until := now.Add(d); until.After(rt.cooldownUntil) {
		rt.cooldownUntil = until
		rt.cooldownKind = CooldownAuthFailed
	}
	rt.lastError = "quick rejected the refreshed token"
	rt.dirty = true
	return d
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
			rt.dirty = true
		}
		rt.cooldownUntil = time.Time{}
		rt.cooldownKind = ""
		rt.rateStreak = 0
		rt.lastError = ""
	}
	return cleared
}

// UpdateProfile updates an account's non-secret identity metadata (email, display_name,
// aws_account_id, external_id) learned from Quick's WS connected frame and persists
// it only when a field actually changed; a new email renames the account's file.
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
	if err := s.persistLocked(target); err != nil {
		log.Printf("[auth] warning: failed to persist discovered profile for %s: %v", id, err)
	}
	return true
}

// UpdateEdition records the account's plan edition discovered from
// /identityservice/users/currentUser (for example ENTERPRISE). It only
// fills or refreshes the stored value and persists the account file.
func (s *Store) UpdateEdition(id, edition string) bool {
	edition = strings.TrimSpace(edition)
	if edition == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.findLocked(id)
	if target == nil || target.Edition == edition {
		return false
	}
	target.Edition = edition
	if err := s.persistLocked(target); err != nil {
		log.Printf("[auth] warning: failed to persist discovered edition for %s: %v", id, err)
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

// SetOutposts records a reading of an account's device records. removed is
// how many records the work that made the reading removed; the status shows
// the total since the gateway started.
func (s *Store) SetOutposts(id string, info OutpostInfo, removed int) (AccountStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.findLocked(id)
	if target == nil {
		return AccountStatus{}, fmt.Errorf("account %q not found", id)
	}
	if rt := s.runtime[id]; rt != nil {
		rt.outpostsRemoved += removed
		info.Removed = rt.outpostsRemoved
		rt.outposts = &info
	}
	return s.statusLocked(target, time.Now()), nil
}

// SetOutpostsBusy marks whether an account's device records are being read
// or cleaned right now, which the status shows so the console can wait for
// the work to end. It is not persisted.
func (s *Store) SetOutpostsBusy(id string, busy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt := s.runtime[id]; rt != nil {
		rt.outpostsBusy = busy
	}
}

// SetCloudSkillsState persists what the gateway may switch back on for an
// account (an empty list clears it) and whether automatic switching-off
// leaves the account alone. Both are rolled back in memory if the account's
// file cannot be written, so memory never claims more than the file.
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
	if err := s.persistLocked(target); err != nil {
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

// AuthLostObserver is told once when an account's sign-in is refused for good
// (revoked or suspended). It runs on the caller's goroutine with no store
// lock held.
type AuthLostObserver func(account Account, state string)

// SetAuthLostObserver sets the observer; nil removes it.
func (s *Store) SetAuthLostObserver(obs AuthLostObserver) {
	if obs == nil {
		s.authLostObserver.Store(nil)
		return
	}
	s.authLostObserver.Store(&obs)
}

// QuotaObserver is told about every quota reading UpdateQuota records for an
// account the store holds, with the reading as stored. It runs on the
// caller's goroutine with no store lock held.
type QuotaObserver func(id string, q QuotaInfo)

// SetQuotaObserver sets the observer; nil removes it.
func (s *Store) SetQuotaObserver(obs QuotaObserver) {
	if obs == nil {
		s.quotaObserver.Store(nil)
		return
	}
	s.quotaObserver.Store(&obs)
}

// UpdateQuota records the latest Quick profile/usage snapshot and proactively applies
// quota-appropriate cooldowns when monthly, session, or free-trial limits are exhausted.
func (s *Store) UpdateQuota(id string, q *QuotaInfo) (kind string, dur time.Duration) {
	if q == nil {
		return "", 0
	}
	now := time.Now()
	qc := *q
	if qc.UpdatedAt == 0 {
		qc.UpdatedAt = now.Unix()
	}

	monthlyFull := monthlyExhausted(&qc)
	sessionFull := qc.SessionLimit > 0 && (qc.SessionUsed >= qc.SessionLimit || qc.SessionPercent >= 100)
	var reason string
	switch {
	case qc.TrialStatus != "" && !strings.EqualFold(qc.TrialStatus, "ACTIVE"):
		kind = CooldownSubscriptionExpired
		dur = 24 * time.Hour
		reason = fmt.Sprintf("subscription trial status=%s", qc.TrialStatus)

	case monthlyFull:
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
		reason = fmt.Sprintf("monthly quota exhausted (%d/%d)", qc.MonthlyUsed, qc.MonthlyLimit)

	case sessionFull:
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
		reason = fmt.Sprintf("session quota exhausted (%d/%d)", qc.SessionUsed, qc.SessionLimit)
	}

	known := false
	// Runs after the lock is released: the observer may take its own locks.
	defer func() {
		if obs := s.quotaObserver.Load(); known && obs != nil {
			(*obs)(id, qc)
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	if rt, ok := s.runtime[id]; ok {
		known = true
		if delta := monthlyBurnDelta(rt.quota, &qc); delta > 0 {
			s.capacity.record(now, delta)
		}
		rt.quota = &qc
		rt.turns = 0
		rt.dirty = true
		if kind != "" && dur > 0 {
			until := now.Add(dur)
			if until.After(rt.cooldownUntil) || rt.cooldownKind == kind || rt.cooldownKind == CooldownRateLimited {
				rt.cooldownUntil = until
				rt.cooldownKind = kind
			}
			rt.lastError = reason
		} else if (qc.MonthlyLimit > 0 || qc.SessionLimit > 0) &&
			(rt.cooldownKind == CooldownSessionQuota ||
				(rt.cooldownKind == CooldownMonthlyQuota && !qc.MonthlySoft)) {
			// Quota is left, so the quota cooldown was a guess (a usage
			// notice whose window could not be classified, or a window that
			// reset early). Recheck it soon instead of idling the account
			// for hours; Quick refusing again cools it down again.
			if recheck := now.Add(quotaRecheck); rt.cooldownUntil.After(recheck) {
				rt.cooldownUntil = recheck
			}
		}
	}
	return kind, dur
}

// quotaRecheck is the most a quota cooldown lasts once a usage snapshot shows
// quota left.
const quotaRecheck = 5 * time.Minute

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
					if a.usable() {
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
	if acct.IsGateway() {
		return s.doGatewayRefresh(ctx, acct, effProxy, client)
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
		return Account{}, &RefreshError{Status: resp.StatusCode, Code: parsed.Error, Msg: msg, Body: sanitizeRefreshBody(raw)}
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

// persistLocked writes a's file with the account's runtime state (caller
// holds s.mu for writing).
func (s *Store) persistLocked(a *Account) error {
	if s.readOnly.Load() {
		return ErrReadOnly
	}
	rt := s.runtime[a.ID]
	name, err := writeAccountFile(s.dir, a, rt.state(time.Now()), s.files[a.ID])
	if err != nil {
		return err
	}
	s.files[a.ID] = name
	if stamp, ok := s.fileStamp(name); ok {
		s.stamps[a.ID] = stamp
	}
	if rt != nil {
		rt.dirty = false
		rt.skipNoted = false
	}
	return nil
}

// RefreshError is a token refresh the sign-in service refused.
type RefreshError struct {
	Status int
	// Code is the service's error code ("invalid_grant"), if it sent one.
	Code string
	Msg  string
	// Body is what the service answered, cut to maxRefreshBody and with any
	// token or secret value masked, for the log.
	Body string
}

func (e *RefreshError) Error() string {
	return fmt.Sprintf("token refresh failed (%d): %s", e.Status, e.Msg)
}

// maxRefreshBody bounds the response text a RefreshError keeps.
const maxRefreshBody = 2048

// secretFieldRe matches the JSON fields of a token response that carry a
// credential. An error answer has none, but a log line must not depend on it.
var secretFieldRe = regexp.MustCompile(`(?i)("(?:access_?token|refresh_?token|id_?token|client_?secret)"\s*:\s*")[^"]*(")`)

// sanitizeRefreshBody makes a refresh answer fit for a log line: credential
// values masked, control characters (line breaks included) replaced by
// spaces, and the length bounded.
func sanitizeRefreshBody(raw []byte) string {
	text := secretFieldRe.ReplaceAllString(string(raw), "${1}***${2}")
	text = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, text))
	if len(text) > maxRefreshBody {
		text = strings.ToValidUTF8(text[:maxRefreshBody], "") + "…"
	}
	return text
}

// revokedCodes are the error codes of a refresh token that cannot work again.
var revokedCodes = map[string]bool{
	"invalid_grant": true, "invalid_client": true, "unauthorized_client": true,
	"expired_token": true, "access_denied": true,
}

// State returns the auth state the refusal proves (AuthRevoked or
// AuthSuspended), or "" when it may pass: a throttle, a server error or any
// answer that does not name the credentials.
func (e *RefreshError) State() string {
	if e.Status < 400 || e.Status >= 500 || e.Status == http.StatusTooManyRequests || e.Status == http.StatusRequestTimeout {
		return ""
	}
	text := strings.ToLower(e.Code + " " + e.Msg)
	if e.Status == http.StatusForbidden && (strings.Contains(text, "sso-oauth:createtoken") ||
		strings.Contains(text, "suspended") || strings.Contains(text, "on hold")) {
		return AuthSuspended
	}
	if revokedCodes[strings.ToLower(e.Code)] || strings.Contains(text, "invalid refresh token") {
		return AuthRevoked
	}
	return ""
}
