package server

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// poolFixture is a small pool covering every state: a, b available; c, d
// monthly quota; e session quota; f rate limited; g auth failed; h disabled.
func poolFixture(t *testing.T) *Server {
	t.Helper()
	const tenant = "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	accounts := []string{
		skillAccountJSON("a", tenant, "ta", `,"email":"alice@example.com","display_name":"Alice","region":"us-east-1"`),
		skillAccountJSON("b", tenant, "tb", `,"email":"bob@example.com","region":"eu-west-1"`),
		skillAccountJSON("c", tenant, "tc", `,"email":"carol@example.com","region":"us-east-1"`),
		skillAccountJSON("d", tenant, "td", `,"email":"dave@example.com","region":"us-east-1"`),
		skillAccountJSON("e", tenant, "te", `,"email":"eve@example.com","display_name":"=cmd|' /C calc'!A0","region":"us-east-1"`),
		skillAccountJSON("f", tenant, "tf", `,"email":"frank@example.com","region":"us-east-1"`),
		skillAccountJSON("g", tenant, "tg", `,"email":"grace@example.com","region":"us-east-1"`),
		skillAccountJSON("h", tenant, "th", `,"email":"heidi@example.com","region":"us-east-1","disabled":true`),
	}
	dir := newAccountsDir(t, `{"accounts":[`+strings.Join(accounts, ",")+`]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	cfg := config.Default()
	cfg.AdminAPIKeys = []string{"sk-admin"}
	cfg.AccountsDir = dir
	s := New(cfg, store, mgr)

	reset := time.Now().Add(48 * time.Hour).Unix()
	q := func(used int, resetAt int64) *auth.QuotaInfo {
		return &auth.QuotaInfo{MonthlyUsed: used, MonthlyLimit: 600, MonthlyPercent: used * 100 / 600, SessionLimit: 100, MonthlyResetsAt: resetAt}
	}
	store.UpdateQuota("a", q(10, reset))
	store.UpdateQuota("b", q(300, reset))
	store.MarkCooldownWithKind("c", auth.CooldownMonthlyQuota, 3*time.Hour, "monthly quota exhausted")
	store.MarkCooldownWithKind("d", auth.CooldownMonthlyQuota, 5*time.Hour, "monthly quota exhausted")
	store.MarkCooldownWithKind("e", auth.CooldownSessionQuota, time.Hour, "session")
	store.MarkCooldownWithKind("f", auth.CooldownRateLimited, time.Minute, "slow down")
	store.MarkCooldownWithKind("g", auth.CooldownAuthFailed, time.Minute, "auth")
	return s
}

func poolCall(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-admin")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestAccountStatePrecedence(t *testing.T) {
	cases := []struct {
		name string
		st   auth.AccountStatus
		want string
	}{
		{"disabled beats cooldown", auth.AccountStatus{Disabled: true, CooldownRemainingSec: 5, CooldownKind: auth.CooldownMonthlyQuota}, stateDisabled},
		{"revoked beats cooldown", auth.AccountStatus{AuthState: auth.AuthRevoked, CooldownRemainingSec: 5, CooldownKind: auth.CooldownMonthlyQuota}, stateAuth},
		{"auth_failed cooldown", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: auth.CooldownAuthFailed}, stateAuth},
		{"subscription", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: auth.CooldownSubscriptionExpired}, stateSubscriptionExpired},
		{"monthly", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: auth.CooldownMonthlyQuota}, stateMonthlyQuota},
		{"session", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: auth.CooldownSessionQuota}, stateSessionQuota},
		{"rate limited", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: auth.CooldownRateLimited}, stateRateLimited},
		{"unknown kind still cooling", auth.AccountStatus{CooldownRemainingSec: 5, CooldownKind: "weird"}, stateRateLimited},
		{"expired cooldown kind is available", auth.AccountStatus{CooldownKind: auth.CooldownMonthlyQuota}, stateAvailable},
		{"plain", auth.AccountStatus{}, stateAvailable},
	}
	for _, c := range cases {
		if got := accountState(c.st); got != c.want {
			t.Errorf("%s: state = %q, want %q", c.name, got, c.want)
		}
	}
}

type listResp struct {
	Total    int          `json:"total"`
	Matched  int          `json:"matched"`
	Page     int          `json:"page"`
	PageSize int          `json:"page_size"`
	Pages    int          `json:"pages"`
	Items    []accountRow `json:"items"`
	Summary  accountsSummary
}

func getList(t *testing.T, s *Server, query string) listResp {
	t.Helper()
	w := poolCall(s, http.MethodGet, "/admin/accounts"+query, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/accounts%s: %d %s", query, w.Code, w.Body.String())
	}
	var out listResp
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Summary accountsSummary `json:"summary"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	out.Summary = raw.Summary
	return out
}

func rowIDs(rows []accountRow) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.ID)
	}
	return b.String()
}

func TestAccountListFilterSortPaginate(t *testing.T) {
	s := poolFixture(t)

	all := getList(t, s, "")
	if all.Total != 8 || all.Matched != 8 || all.Page != 1 || all.PageSize != 50 || all.Pages != 1 {
		t.Fatalf("defaults = %+v", all)
	}
	if rowIDs(all.Items) != "abcdefgh" {
		t.Fatalf("default order = %s, want by email abcdefgh", rowIDs(all.Items))
	}
	for _, row := range all.Items {
		if row.TenantHost != "" || row.CloudSkills != nil || row.Outposts != nil {
			t.Fatalf("list row %s is not slim: %+v", row.ID, row.AccountStatus)
		}
	}

	if got := getList(t, s, "?state=monthly_quota"); got.Matched != 2 || rowIDs(got.Items) != "cd" || got.Total != 8 {
		t.Fatalf("state filter = %+v ids=%s", got, rowIDs(got.Items))
	}
	if got := getList(t, s, "?state=available,disabled"); rowIDs(got.Items) != "abh" {
		t.Fatalf("state OR filter ids = %s", rowIDs(got.Items))
	}
	if got := getList(t, s, "?region=eu-west-1"); rowIDs(got.Items) != "b" {
		t.Fatalf("region filter ids = %s", rowIDs(got.Items))
	}
	if got := getList(t, s, "?q=ALICE"); rowIDs(got.Items) != "a" {
		t.Fatalf("q is case-insensitive over email: ids = %s", rowIDs(got.Items))
	}
	if got := getList(t, s, "?q=monthly+quota"); rowIDs(got.Items) != "cd" {
		t.Fatalf("q matches last_error: ids = %s", rowIDs(got.Items))
	}

	if got := getList(t, s, "?sort=state"); rowIDs(got.Items) != "abfecdgh" {
		t.Fatalf("sort=state ids = %s, want abfecdgh", rowIDs(got.Items))
	}
	if got := getList(t, s, "?sort=monthly_percent&order=desc"); got.Items[0].ID != "b" {
		t.Fatalf("highest monthly percent first, got %s", got.Items[0].ID)
	}
	if got := getList(t, s, "?sort=cooldown&order=desc"); got.Items[0].ID != "d" {
		t.Fatalf("longest cooldown first, got %s", got.Items[0].ID)
	}

	p1 := getList(t, s, "?page_size=3&page=1")
	p3 := getList(t, s, "?page_size=3&page=3")
	if p1.Pages != 3 || rowIDs(p1.Items) != "abc" || rowIDs(p3.Items) != "gh" {
		t.Fatalf("pages: p1=%s p3=%s pages=%d", rowIDs(p1.Items), rowIDs(p3.Items), p1.Pages)
	}
	if past := getList(t, s, "?page_size=3&page=9"); len(past.Items) != 0 || past.Matched != 8 {
		t.Fatalf("page past the end = %+v", past)
	}
	if big := getList(t, s, "?page_size=99999"); big.PageSize != 500 {
		t.Fatalf("page_size clamp = %d, want 500", big.PageSize)
	}

	for _, bad := range []string{"?sort=nonsense", "?state=nope"} {
		if w := poolCall(s, http.MethodGet, "/admin/accounts"+bad, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, w.Code)
		}
	}

	// The summary describes the pool, not the page.
	if got := getList(t, s, "?state=disabled"); got.Summary.Total != 8 || got.Summary.States[stateAvailable] != 2 {
		t.Fatalf("summary over a filtered list = %+v", got.Summary)
	}
}

func TestAccountDetailKeepsTheFullStatus(t *testing.T) {
	s := poolFixture(t)
	if w := poolCall(s, http.MethodGet, "/admin/accounts/detail", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("no id: %d", w.Code)
	}
	if w := poolCall(s, http.MethodGet, "/admin/accounts/detail?id=zzz", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: %d", w.Code)
	}
	w := poolCall(s, http.MethodGet, "/admin/accounts/detail?id=a", "")
	var out struct {
		Account accountRow `json:"account"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	if out.Account.ID != "a" || out.Account.State != stateAvailable || out.Account.TenantHost == "" {
		t.Fatalf("detail row = %+v", out.Account)
	}
}

func TestPoolSummaryAndAlerts(t *testing.T) {
	s := poolFixture(t)
	w := poolCall(s, http.MethodGet, "/admin/accounts/summary", "")
	if w.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", w.Code, w.Body.String())
	}
	var sum poolSummaryResponse
	if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{stateAvailable: 2, stateMonthlyQuota: 2, stateSessionQuota: 1, stateRateLimited: 1, stateAuth: 1, stateDisabled: 1, stateSubscriptionExpired: 0}
	for state, n := range want {
		if sum.States[state] != n {
			t.Errorf("states[%s] = %d, want %d", state, sum.States[state], n)
		}
	}
	if sum.Total != 8 || sum.Regions["us-east-1"] != 7 || sum.Regions["eu-west-1"] != 1 {
		t.Fatalf("totals = %+v regions=%v", sum.Total, sum.Regions)
	}
	if sum.Quota.AccountsWithQuota != 2 || sum.Quota.MonthlyUsed != 310 || sum.Quota.MonthlyLimit != 1200 {
		t.Fatalf("quota roll-up = %+v", sum.Quota)
	}
	if sum.NextResetAt == 0 {
		t.Fatalf("a monthly-quota account is cooling but next_reset_at is empty")
	}
	var got []string
	for _, a := range sum.Alerts {
		got = append(got, a.ID)
	}
	if strings.Join(got, ",") != "pool_low,quota_exhausted,auth_attention" {
		t.Fatalf("alerts = %v", got)
	}
}

func TestPoolAlertRules(t *testing.T) {
	now := time.Now()
	mk := func(n int, mut func(i int, st *auth.AccountStatus)) []auth.AccountStatus {
		out := make([]auth.AccountStatus, n)
		for i := range out {
			out[i] = auth.AccountStatus{ID: string(rune('a' + i%26)), Region: "us-east-1"}
			mut(i, &out[i])
		}
		return out
	}
	alertIDs := func(sts []auth.AccountStatus) string {
		var ids []string
		var levels []string
		for _, a := range summarize(sts, now).Alerts {
			ids = append(ids, a.ID)
			levels = append(levels, a.Level)
		}
		return strings.Join(ids, ",") + "|" + strings.Join(levels, ",")
	}

	if got := alertIDs(nil); got != "pool_empty_config|info" {
		t.Errorf("empty pool: %s", got)
	}
	healthy := mk(20, func(int, *auth.AccountStatus) {})
	if got := alertIDs(healthy); got != "|" {
		t.Errorf("healthy pool should be silent: %s", got)
	}
	allMonthly := mk(10, func(_ int, st *auth.AccountStatus) {
		st.CooldownRemainingSec, st.CooldownKind = 3600, auth.CooldownMonthlyQuota
	})
	if got := alertIDs(allMonthly); got != "pool_empty,quota_exhausted|critical,warning" {
		t.Errorf("no available accounts: %s", got)
	}
	// 40 of 338, the owner's live pool: 12% available is low, quota exhaustion is a warning beside it.
	low := mk(100, func(i int, st *auth.AccountStatus) {
		if i >= 10 {
			st.CooldownRemainingSec, st.CooldownKind = 3600, auth.CooldownMonthlyQuota
		}
	})
	if got := alertIDs(low); got != "pool_low,quota_exhausted|warning,warning" {
		t.Errorf("low pool: %s", got)
	}
	someQuota := mk(100, func(i int, st *auth.AccountStatus) {
		if i < 3 {
			st.CooldownRemainingSec, st.CooldownKind = 3600, auth.CooldownMonthlyQuota
		}
	})
	if got := alertIDs(someQuota); got != "quota_exhausted|info" {
		t.Errorf("a few exhausted accounts are informational: %s", got)
	}
	misc := mk(30, func(i int, st *auth.AccountStatus) {
		switch i {
		case 0:
			st.AuthState = auth.AuthRevoked
		case 1:
			st.CooldownRemainingSec, st.CooldownKind = 3600, auth.CooldownSubscriptionExpired
		case 2:
			st.RefreshExpiresInSec = 3600
		case 3:
			st.Preload = &auth.PreloadInfo{Samples: 6, MissPercent: 70}
		case 4:
			st.Preload = &auth.PreloadInfo{Samples: 2, MissPercent: 100}
		case 5:
			st.Disabled, st.RefreshExpiresInSec = true, 3600
		}
	})
	if got := alertIDs(misc); got != "auth_attention,subscription_expired,refresh_expiring,preload_misses|warning,warning,info,info" {
		t.Errorf("misc alerts: %s", got)
	}
}

func TestBulkActions(t *testing.T) {
	s := poolFixture(t)
	bulk := func(body string) (int, bulkResult) {
		w := poolCall(s, http.MethodPost, "/admin/accounts/bulk", body)
		var res bulkResult
		_ = json.Unmarshal(w.Body.Bytes(), &res)
		return w.Code, res
	}

	if code, res := bulk(`{"action":"disable","ids":["a","b","nobody"]}`); code != 200 || res.Succeeded != 2 || res.Changed != 2 || len(res.Failed) != 1 || res.Failed[0].ID != "nobody" {
		t.Fatalf("disable by ids: %d %+v", code, res)
	}
	if got := getList(t, s, "?state=disabled"); rowIDs(got.Items) != "abh" {
		t.Fatalf("after disable: %s", rowIDs(got.Items))
	}
	if code, res := bulk(`{"action":"enable","ids":["a","h"]}`); code != 200 || res.Changed != 2 {
		t.Fatalf("enable: %d %+v", code, res)
	}
	if code, res := bulk(`{"action":"enable","ids":["a"]}`); code != 200 || res.Succeeded != 1 || res.Changed != 0 {
		t.Fatalf("enabling an enabled account changes nothing: %d %+v", code, res)
	}

	if code, res := bulk(`{"action":"reset-cooldown","filter":{"state":"monthly_quota"}}`); code != 200 || res.Requested != 2 || res.Changed != 2 {
		t.Fatalf("reset-cooldown by filter: %d %+v", code, res)
	}
	if got := getList(t, s, "?state=monthly_quota"); got.Matched != 0 {
		t.Fatalf("monthly quota accounts after reset: %d", got.Matched)
	}

	if code, res := bulk(`{"action":"set-proxy","ids":["a","b"],"proxy_url":"http://user:pw@127.0.0.1:8080"}`); code != 200 || res.Changed != 2 {
		t.Fatalf("set-proxy: %d %+v", code, res)
	}
	if code, _ := bulk(`{"action":"set-proxy","ids":["a"]}`); code != 400 {
		t.Fatalf("set-proxy without proxy_url: %d, want 400", code)
	}
	if code, _ := bulk(`{"action":"set-proxy","ids":["a"],"proxy_url":"ftp://nope"}`); code != 400 {
		t.Fatalf("set-proxy with a bad url: %d, want 400", code)
	}

	for _, body := range []string{
		`{"action":"disable"}`,
		`{"action":"disable","ids":["a"],"filter":{}}`,
		`{"action":"explode","ids":["a"]}`,
		`{"action":"delete","filter":{}}`,
		`{"action":"disable","ids":[]}`,
	} {
		if code, _ := bulk(body); code != 400 {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if got := getList(t, s, ""); got.Total != 8 {
		t.Fatalf("refused requests must not delete: total %d", got.Total)
	}

	if code, res := bulk(`{"action":"delete","filter":{"q":"heidi"}}`); code != 200 || res.Succeeded != 1 {
		t.Fatalf("delete by filter: %d %+v", code, res)
	}
	if code, res := bulk(`{"action":"delete","ids":["g","nobody"]}`); code != 200 || res.Succeeded != 1 || len(res.Failed) != 1 {
		t.Fatalf("delete by ids: %d %+v", code, res)
	}
	if got := getList(t, s, ""); got.Total != 6 || strings.ContainsAny(rowIDs(got.Items), "gh") {
		t.Fatalf("after deletes: %s", rowIDs(got.Items))
	}

	big := make([]string, bulkMaxRefresh+1)
	for i := range big {
		big[i] = fmt.Sprintf("x%d", i)
	}
	body, _ := json.Marshal(map[string]any{"action": "refresh-usage", "ids": big})
	if w := poolCall(s, http.MethodPost, "/admin/accounts/bulk", string(body)); w.Code != 400 || !strings.Contains(w.Body.String(), "too_many") {
		t.Fatalf("refresh-usage over the cap: %d %s", w.Code, w.Body.String())
	}
	if code, res := bulk(`{"action":"refresh-usage","ids":["nobody"]}`); code != 200 || len(res.Failed) != 1 {
		t.Fatalf("refresh-usage unknown: %d %+v", code, res)
	}
}

func TestAccountExport(t *testing.T) {
	s := poolFixture(t)
	w := poolCall(s, http.MethodGet, "/admin/accounts/export", "")
	if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") ||
		!strings.Contains(w.Header().Get("Content-Disposition"), `attachment; filename="quick2api-accounts-`) {
		t.Fatalf("export headers: %d %v", w.Code, w.Header())
	}
	body := w.Body.String()
	if !strings.HasPrefix(body, "\xEF\xBB\xBFemail,display_name,state,") {
		t.Fatalf("CSV needs a BOM and the header row: %.60q", body)
	}
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	if err != nil || len(rows) != 9 {
		t.Fatalf("csv rows = %d err=%v", len(rows), err)
	}
	if !strings.Contains(body, "'=cmd") {
		t.Fatal("a formula in a display name must be neutralized with a leading quote")
	}
	for _, row := range rows[1:] {
		for _, cell := range row {
			if strings.HasPrefix(cell, "=") {
				t.Fatalf("unescaped formula cell %q", cell)
			}
		}
	}
	for _, secret := range []string{"access_token", "refresh_token", "client_secret", `"ta"`} {
		if strings.Contains(strings.ReplaceAll(body, "has_refresh_token", ""), secret) {
			t.Fatalf("export leaks %q", secret)
		}
	}

	w = poolCall(s, http.MethodGet, "/admin/accounts/export?format=json&state=disabled", "")
	var out []accountRow
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out) != 1 || out[0].ID != "h" || out[0].State != stateDisabled {
		t.Fatalf("json export: %d %s", w.Code, w.Body.String())
	}
	if w := poolCall(s, http.MethodGet, "/admin/accounts/export?format=xml", ""); w.Code != 400 {
		t.Fatalf("bad format: %d", w.Code)
	}
}

func TestAccountsAPIRequiresAdminAuth(t *testing.T) {
	s := poolFixture(t)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/admin/accounts"},
		{http.MethodGet, "/admin/accounts/detail?id=a"},
		{http.MethodGet, "/admin/accounts/summary"},
		{http.MethodPost, "/admin/accounts/bulk"},
		{http.MethodGet, "/admin/accounts/export"},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without credentials: %d, want 401", c.method, c.path, w.Code)
		}
		req = httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer sk-inference-not-admin")
		w = httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a non-admin key: %d, want 401", c.method, c.path, w.Code)
		}
	}
	if w := poolCall(s, http.MethodPost, "/admin/accounts", `{}`); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST list: %d, want 405", w.Code)
	}
	if w := poolCall(s, http.MethodGet, "/admin/accounts/bulk", ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET bulk: %d, want 405", w.Code)
	}
}

func TestAdminInfoIsConstantAndLight(t *testing.T) {
	s := poolFixture(t)
	w := poolCall(s, http.MethodGet, "/admin/info", "")
	var out map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("info: %d %s", w.Code, w.Body.String())
	}
	for _, key := range []string{"version", "request_log", "request_log_content", "request_log_content_days", "admin_session", "cloud_skills_auto_disable"} {
		if _, ok := out[key]; !ok {
			t.Errorf("info lacks %q: %v", key, out)
		}
	}
	if _, ok := out["accounts"]; ok {
		t.Error("info must not carry the account list")
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/info", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("info without credentials: %d, want 401", rec.Code)
	}
}
