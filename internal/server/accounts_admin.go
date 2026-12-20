package server

import (
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/telemetry"
)

// Account states the console filters by. One account is in exactly one,
// chosen by accountState's precedence, so the counts add up to the pool size.
const (
	stateAvailable           = "available"
	stateRateLimited         = "rate_limited"
	stateSessionQuota        = "session_quota"
	stateMonthlyQuota        = "monthly_quota"
	stateSubscriptionExpired = "subscription_expired"
	stateAuth                = "auth"
	stateDisabled            = "disabled"
)

// stateOrder is both the list of valid states and the "state" sort order.
var stateOrder = []string{
	stateAvailable, stateRateLimited, stateSessionQuota, stateMonthlyQuota,
	stateSubscriptionExpired, stateAuth, stateDisabled,
}

func stateRank(state string) int {
	for i, s := range stateOrder {
		if s == state {
			return i
		}
	}
	return len(stateOrder)
}

// accountState reduces an account's status to the one state the console shows.
func accountState(st auth.AccountStatus) string {
	cooling := st.CooldownRemainingSec > 0
	switch {
	case st.Disabled:
		return stateDisabled
	case st.AuthState != "" || (cooling && st.CooldownKind == auth.CooldownAuthFailed):
		return stateAuth
	case !cooling:
		return stateAvailable
	case st.CooldownKind == auth.CooldownSubscriptionExpired:
		return stateSubscriptionExpired
	case st.CooldownKind == auth.CooldownMonthlyQuota:
		return stateMonthlyQuota
	case st.CooldownKind == auth.CooldownSessionQuota:
		return stateSessionQuota
	default:
		return stateRateLimited
	}
}

// accountRow is the list's slim view of an account: AccountStatus without the
// parts that need a second request (tenant host, built-in skills, device
// records), plus the derived state.
type accountRow struct {
	auth.AccountStatus
	State    string         `json:"state"`
	BoundKey *keyBindingRef `json:"bound_key,omitempty"`
}

func (s *Server) newAccountRow(st auth.AccountStatus, slim bool) accountRow {
	if slim {
		st.TenantHost = ""
		st.CloudSkills = nil
		st.Outposts = nil
	}
	return accountRow{AccountStatus: st, State: accountState(st)}
}

// accountFilter selects accounts by free text, state, region and tag. Empty
// fields match everything; list fields match any of their entries.
type accountFilter struct {
	Q      string `json:"q"`
	State  string `json:"state"`
	Region string `json:"region"`
	Tag    string `json:"tag"`
}

func (f accountFilter) empty() bool {
	return strings.TrimSpace(f.Q) == "" && strings.TrimSpace(f.State) == "" && strings.TrimSpace(f.Region) == "" &&
		strings.TrimSpace(f.Tag) == ""
}

type compiledFilter struct {
	q       string
	states  map[string]bool
	regions map[string]bool
	// tags holds the lowercased tags an account must have one of.
	tags map[string]bool
}

// compile validates the filter. A state the console does not know is an
// error rather than a filter that silently matches nothing.
func (f accountFilter) compile() (compiledFilter, error) {
	c := compiledFilter{q: strings.ToLower(strings.TrimSpace(f.Q))}
	for _, s := range splitList(f.State) {
		if stateRank(s) == len(stateOrder) {
			return c, badRequest("unknown state " + strconv.Quote(s))
		}
		if c.states == nil {
			c.states = map[string]bool{}
		}
		c.states[s] = true
	}
	for _, r := range splitList(f.Region) {
		if c.regions == nil {
			c.regions = map[string]bool{}
		}
		c.regions[r] = true
	}
	for _, tag := range splitList(f.Tag) {
		if c.tags == nil {
			c.tags = map[string]bool{}
		}
		c.tags[strings.ToLower(tag)] = true
	}
	return c, nil
}

func (c compiledFilter) matchTags(tags []string) bool {
	for _, tag := range tags {
		if c.tags[strings.ToLower(tag)] {
			return true
		}
	}
	return false
}

func (c compiledFilter) match(row accountRow) bool {
	if c.states != nil && !c.states[row.State] {
		return false
	}
	if c.regions != nil && !c.regions[row.Region] {
		return false
	}
	if c.tags != nil && !c.matchTags(row.Tags) {
		return false
	}
	if c.q == "" {
		return true
	}
	for _, field := range [...]string{row.Email, row.DisplayName, row.ID, row.Proxy, row.Region, row.LastError, row.Note} {
		if strings.Contains(strings.ToLower(field), c.q) {
			return true
		}
	}
	for _, tag := range row.Tags {
		if strings.Contains(strings.ToLower(tag), c.q) {
			return true
		}
	}
	return false
}

func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

type badRequest string

func (e badRequest) Error() string { return string(e) }

// handleAdminAccountMeta replaces an account's tags and note.
func (s *Server) handleAdminAccountMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID   string   `json:"id"`
		Tags []string `json:"tags"`
		Note string   `json:"note"`
	}
	if err := decodeStrictJSON(r, 16<<10, &req); err != nil {
		writeBadRequest(w, err)
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Account `id` is required.")
		return
	}
	st, err := s.store.SetAccountMeta(req.ID, req.Tags, req.Note)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			code = http.StatusNotFound
		}
		writeOpenAIError(w, code, "meta_failed", "invalid_request_error", err.Error())
		return
	}
	log.Printf("[admin] set account=%s tags=%v note=%d chars", req.ID, st.Tags, len([]rune(st.Note)))
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "account": s.accountRowWithBinding(st, false)})
}

func filterFromQuery(r *http.Request) accountFilter {
	q := r.URL.Query()
	return accountFilter{Q: q.Get("q"), State: q.Get("state"), Region: q.Get("region"), Tag: q.Get("tag")}
}

// selectRows returns the filtered rows in the requested order.
func (s *Server) selectRows(statuses []auth.AccountStatus, f accountFilter, sortKey string, desc bool, slim bool) ([]accountRow, error) {
	c, err := f.compile()
	if err != nil {
		return nil, err
	}
	less, err := rowLess(sortKey)
	if err != nil {
		return nil, err
	}
	rows := make([]accountRow, 0, len(statuses))
	for _, st := range statuses {
		row := s.newAccountRow(st, slim)
		if c.match(row) {
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if cmp := less(a, b); cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return a.ID < b.ID
	})
	return rows, nil
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func rowLess(key string) (func(a, b accountRow) int, error) {
	name := func(r accountRow) string {
		if r.Email != "" {
			return strings.ToLower(r.Email)
		}
		return strings.ToLower(r.ID)
	}
	quotaPct := func(r accountRow, session bool) int64 {
		if r.Quota == nil {
			return -1
		}
		if session {
			return int64(r.Quota.SessionPercent)
		}
		return int64(r.Quota.MonthlyPercent)
	}
	switch key {
	case "", "email":
		return func(a, b accountRow) int { return strings.Compare(name(a), name(b)) }, nil
	case "state":
		return func(a, b accountRow) int { return cmpInt(int64(stateRank(a.State)), int64(stateRank(b.State))) }, nil
	case "monthly_percent":
		return func(a, b accountRow) int { return cmpInt(quotaPct(a, false), quotaPct(b, false)) }, nil
	case "session_percent":
		return func(a, b accountRow) int { return cmpInt(quotaPct(a, true), quotaPct(b, true)) }, nil
	case "cooldown":
		return func(a, b accountRow) int { return cmpInt(a.CooldownRemainingSec, b.CooldownRemainingSec) }, nil
	case "access_expires":
		return func(a, b accountRow) int { return cmpInt(a.AccessExpiresInSec, b.AccessExpiresInSec) }, nil
	case "preload_miss":
		miss := func(r accountRow) int64 {
			if r.Preload == nil {
				return -1
			}
			return int64(r.Preload.MissPercent)
		}
		return func(a, b accountRow) int { return cmpInt(miss(a), miss(b)) }, nil
	}
	return nil, badRequest("unknown sort " + strconv.Quote(key))
}

type quotaSummary struct {
	MonthlyUsed       int64 `json:"monthly_used"`
	MonthlyLimit      int64 `json:"monthly_limit"`
	SessionUsed       int64 `json:"session_used"`
	SessionLimit      int64 `json:"session_limit"`
	AccountsWithQuota int   `json:"accounts_with_quota"`
}

type poolAlert struct {
	ID     string `json:"id"`
	Level  string `json:"level"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Count  int    `json:"count"`
	// State is the account state the console filters to when the alert is clicked.
	State string `json:"state,omitempty"`
	// Served-model drift fields let the console localize the alert.
	Mode          string `json:"mode,omitempty"`
	RecentModel   string `json:"recent_model,omitempty"`
	MajorityModel string `json:"majority_model,omitempty"`
}

// accountsSummary describes the whole pool, not the filtered page.
type accountsSummary struct {
	Total   int            `json:"total"`
	States  map[string]int `json:"states"`
	Quota   quotaSummary   `json:"quota"`
	Regions map[string]int `json:"regions"`
	// Tags counts the accounts carrying each tag, for the console's filter.
	Tags                map[string]int `json:"tags"`
	NextResetAt         int64          `json:"next_reset_at,omitempty"`
	NextRetryAt         int64          `json:"next_retry_at,omitempty"`
	RefreshExpiringSoon int            `json:"refresh_expiring_soon"`
	// TrialEndingSoon counts the enabled accounts whose free trial ends
	// within trialEndingWindow; TrialEndsAt is the earliest of those ends.
	TrialEndingSoon int   `json:"trial_ending_soon"`
	TrialEndsAt     int64 `json:"trial_ends_at,omitempty"`
	// OutpostsBusy counts accounts whose device records are being read or
	// cleaned right now (queued bulk cleanups included).
	OutpostsBusy int         `json:"outposts_busy,omitempty"`
	Alerts       []poolAlert `json:"alerts"`
	GeneratedAt  int64       `json:"generated_at"`
}

// poolSummaryResponse is what /admin/accounts/summary returns: the pool
// summary plus the live gateway counters the overview shows beside it.
type poolSummaryResponse struct {
	accountsSummary
	ActiveConnections int                    `json:"active_connections"`
	ActiveSessions    int                    `json:"active_sessions"`
	Upstream          telemetry.HealthReport `json:"upstream"`
}

const refreshExpiringWindow = 72 * 3600

// trialEndingWindow is how far ahead the console counts trials that end:
// after a trial ends the account has no quota and no monthly reset.
const trialEndingWindow = 7 * 24 * 3600

// summarize counts the pool at now; loc is the zone of the times in alert texts.
func summarize(statuses []auth.AccountStatus, now time.Time, loc *time.Location) accountsSummary {
	sum := accountsSummary{
		Total:       len(statuses),
		States:      make(map[string]int, len(stateOrder)),
		Regions:     map[string]int{},
		Tags:        map[string]int{},
		GeneratedAt: now.Unix(),
	}
	for _, s := range stateOrder {
		sum.States[s] = 0
	}
	// nextReset is the earliest real monthly reset among accounts out of
	// quota; quotaRetry (the earliest end of a quota cooldown) only stands in
	// when no account reports one, and a rate-limit retry never counts.
	var nextReset, quotaRetry, nextRetry int64
	earliest := func(cur, v int64) int64 {
		if v > now.Unix() && (cur == 0 || v < cur) {
			return v
		}
		return cur
	}
	preloadMisses := 0
	for _, st := range statuses {
		state := accountState(st)
		sum.States[state]++
		if st.OutpostsBusy {
			sum.OutpostsBusy++
		}
		if st.Region != "" {
			sum.Regions[st.Region]++
		}
		for _, tag := range st.Tags {
			sum.Tags[tag]++
		}
		if st.Disabled {
			continue
		}
		if q := st.Quota; q != nil {
			sum.Quota.AccountsWithQuota++
			sum.Quota.MonthlyUsed += int64(q.MonthlyUsed)
			sum.Quota.MonthlyLimit += int64(q.MonthlyLimit)
			sum.Quota.SessionUsed += int64(q.SessionUsed)
			sum.Quota.SessionLimit += int64(q.SessionLimit)
			if state == stateMonthlyQuota {
				nextReset = earliest(nextReset, q.MonthlyResetsAt)
			}
			if ends := q.TrialExpiresAt; ends > now.Unix() && ends <= now.Unix()+trialEndingWindow {
				sum.TrialEndingSoon++
				sum.TrialEndsAt = earliest(sum.TrialEndsAt, ends)
			}
		}
		if st.CooldownUntil != "" {
			if until, err := time.Parse(time.RFC3339, st.CooldownUntil); err == nil {
				nextRetry = earliest(nextRetry, until.Unix())
				if state == stateMonthlyQuota || state == stateSessionQuota || state == stateSubscriptionExpired {
					quotaRetry = earliest(quotaRetry, until.Unix())
				}
			}
		}
		if st.RefreshExpiresInSec > 0 && st.RefreshExpiresInSec < refreshExpiringWindow {
			sum.RefreshExpiringSoon++
		}
		if p := st.Preload; p != nil && p.Samples >= 4 && p.MissPercent >= 50 {
			preloadMisses++
		}
	}
	sum.NextResetAt = nextReset
	if nextReset == 0 {
		sum.NextResetAt = quotaRetry
	}
	sum.NextRetryAt = nextRetry
	sum.Alerts = poolAlerts(sum, preloadMisses, loc)
	return sum
}

func formatUTC(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04")
}

// formatIn writes unix in loc with its offset, e.g. "2026-12-18 03:42 UTC+08:00".
func formatIn(unix int64, loc *time.Location) string {
	return time.Unix(unix, 0).In(loc).Format("2006-01-02 15:04 UTC-07:00")
}

func poolAlerts(sum accountsSummary, preloadMisses int, loc *time.Location) []poolAlert {
	// An empty slice, so a healthy pool encodes "alerts": [] and not null.
	alerts := []poolAlert{}
	add := func(a poolAlert) { alerts = append(alerts, a) }
	avail := sum.States[stateAvailable]
	live := sum.Total - sum.States[stateDisabled]

	if sum.Total == 0 {
		add(poolAlert{ID: "pool_empty_config", Level: "info", Title: "还没有账号", Detail: "用「添加账号」登录或导入账号"})
		return alerts
	}

	low := false
	switch {
	case live > 0 && avail == 0:
		state := stateRateLimited
		if sum.States[stateMonthlyQuota] >= sum.States[stateRateLimited] && sum.States[stateMonthlyQuota] > 0 {
			state = stateMonthlyQuota
		}
		add(poolAlert{
			ID: "pool_empty", Level: "critical", Title: "没有可用账号", State: state, Count: live,
			Detail: blockedDetail(sum),
		})
		low = true
	case avail > 0 && avail < live && avail <= max(3, int(math.Ceil(0.15*float64(live)))):
		add(poolAlert{
			ID: "pool_low", Level: "warning", Title: "可用账号偏低", State: stateAvailable, Count: avail,
			Detail: strconv.Itoa(live) + " 个账号中只有 " + strconv.Itoa(avail) + " 个可用（" + strconv.Itoa(avail*100/live) + "%）",
		})
		low = true
	}
	if n := sum.States[stateMonthlyQuota]; n > 0 {
		level := "info"
		if low {
			level = "warning"
		}
		detail := ""
		if sum.NextResetAt > 0 {
			detail = "最早 " + formatIn(sum.NextResetAt, loc) + " 恢复"
		}
		add(poolAlert{ID: "quota_exhausted", Level: level, Title: strconv.Itoa(n) + " 个账号月度配额已用尽", Detail: detail, Count: n, State: stateMonthlyQuota})
	}
	if n := sum.States[stateAuth]; n > 0 {
		add(poolAlert{ID: "auth_attention", Level: "warning", Title: strconv.Itoa(n) + " 个账号需要重新登录", Count: n, State: stateAuth})
	}
	if n := sum.States[stateSubscriptionExpired]; n > 0 {
		add(poolAlert{ID: "subscription_expired", Level: "warning", Title: strconv.Itoa(n) + " 个账号试用/订阅已过期", Count: n, State: stateSubscriptionExpired})
	}
	if n := sum.RefreshExpiringSoon; n > 0 {
		add(poolAlert{ID: "refresh_expiring", Level: "info", Title: strconv.Itoa(n) + " 个账号的刷新令牌 72 小时内到期", Count: n})
	}
	if n := sum.TrialEndingSoon; n > 0 {
		add(poolAlert{ID: "trial_ending", Level: "info", Title: strconv.Itoa(n) + " 个账号的免费试用 7 天内到期",
			Detail: "最早 " + formatIn(sum.TrialEndsAt, loc) + " 到期，到期后不再有额度，月度重置也不恢复", Count: n})
	}
	if preloadMisses > 0 {
		add(poolAlert{ID: "preload_misses", Level: "info", Title: strconv.Itoa(preloadMisses) + " 个账号首轮技能装载经常落空", Count: preloadMisses})
	}
	return sortAlerts(alerts)
}

func blockedDetail(sum accountsSummary) string {
	labels := []struct{ state, label string }{
		{stateMonthlyQuota, "月度配额用尽"}, {stateSessionQuota, "会话配额冷却"}, {stateRateLimited, "限流退避"},
		{stateSubscriptionExpired, "订阅过期"}, {stateAuth, "需重新登录"},
	}
	var parts []string
	for _, l := range labels {
		if n := sum.States[l.state]; n > 0 {
			parts = append(parts, l.label+" "+strconv.Itoa(n))
		}
	}
	return strings.Join(parts, " · ")
}

var alertRank = map[string]int{"critical": 0, "warning": 1, "info": 2}

func sortAlerts(alerts []poolAlert) []poolAlert {
	sort.SliceStable(alerts, func(i, j int) bool { return alertRank[alerts[i].Level] < alertRank[alerts[j].Level] })
	return alerts
}

func parsePage(r *http.Request) (page, size int) {
	q := r.URL.Query()
	page, _ = strconv.Atoi(q.Get("page"))
	size, _ = strconv.Atoi(q.Get("page_size"))
	if page < 1 {
		page = 1
	}
	switch {
	case size < 1:
		size = 50
	case size > 500:
		size = 500
	}
	return page, size
}

func writeBadRequest(w http.ResponseWriter, err error) {
	writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
}

func (s *Server) handleAdminAccountList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	q := r.URL.Query()
	statuses := s.store.Statuses()
	rows, err := s.selectRows(statuses, filterFromQuery(r), q.Get("sort"), q.Get("order") == "desc", true)
	if err != nil {
		writeBadRequest(w, err)
		return
	}
	page, size := parsePage(r)
	pages := (len(rows) + size - 1) / size
	items := []accountRow{}
	if start := (page - 1) * size; start < len(rows) {
		items = rows[start:min(start+size, len(rows))]
	}
	s.attachAccountBindings(items)
	sum := summarize(statuses, time.Now(), s.conf().Location())
	sum.Alerts = sortAlerts(append(sum.Alerts, s.served.driftAlerts()...))
	writeJSON(w, http.StatusOK, map[string]any{
		"total":     len(statuses),
		"matched":   len(rows),
		"page":      page,
		"page_size": size,
		"pages":     pages,
		"items":     items,
		"summary":   sum,
	})
}

func (s *Server) handleAdminAccountDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Query parameter id is required.")
		return
	}
	for _, st := range s.store.Statuses() {
		if st.ID == id {
			writeJSON(w, http.StatusOK, map[string]any{"account": s.accountRowWithBinding(st, false)})
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
}

func (s *Server) handleAdminAccountSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	sum := summarize(s.store.Statuses(), time.Now(), s.conf().Location())
	sum.Alerts = append(sum.Alerts, s.served.driftAlerts()...)
	up := s.health.Report()
	if up.Status == "degraded" {
		sum.Alerts = append(sum.Alerts, poolAlert{
			ID: "upstream_degraded", Level: "warning", Title: "上游近期请求异常率偏高",
			Detail: "近 " + strconv.Itoa(up.WindowSec/60) + " 分钟 5xx " + strconv.Itoa(int(up.ErrorRate*100)) + "%",
		})
	}
	sum.Alerts = sortAlerts(sum.Alerts)
	writeJSON(w, http.StatusOK, poolSummaryResponse{
		accountsSummary:   sum,
		ActiveConnections: s.manager.ActiveConnections(),
		ActiveSessions:    s.manager.Sessions(),
		Upstream:          up,
	})
}

// handleAdminInfo is the console's constant facts: what /admin/status carries
// besides the account list, so the page need not poll the whole pool for them.
func (s *Server) handleAdminInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	bi := buildinfo.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":                  bi.Version,
		"commit":                   bi.Commit,
		"request_log":              s.convlog != nil,
		"request_log_content":      s.contentLogMode(),
		"request_log_content_days": s.contentDays(),
		"admin_session":            s.isAdminSession(r),
	})
}
