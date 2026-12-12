package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestStoreConcurrentRefreshAndPersist(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accessToken":  "aoa_new_access_token",
			"refreshToken": "aor_rotated_refresh_token",
			"expiresIn":    3600,
			"tokenType":    "Bearer",
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	initial := map[string]any{
		"accounts": []map[string]any{{
			"id":                  "acc-1",
			"tenant_url":          "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
			"client_id":           "cid",
			"client_secret":       "csec",
			"access_token":        "aoa_expired",
			"access_token_expiry": float64(time.Now().Unix() - 10),
			"refresh_token":       "aor_old",
		}},
	}
	b, _ := json.Marshal(initial)
	writeAccountFiles(t, dir, string(b))

	store, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.oidcBaseURL = srv.URL

	// Fire 8 concurrent EnsureFresh calls; only 1 OIDC HTTP call should execute.
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acct, err := store.EnsureFresh(context.Background(), "acc-1", false)
			if err != nil {
				errs <- err
				return
			}
			if acct.AccessToken != "aoa_new_access_token" {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("expected single-flight 1 refresh call, got %d", calls.Load())
	}

	// Verify rotated refresh token was atomically persisted to disk.
	store2, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	acct2, err := store2.PickAccount(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if acct2.AccessToken != "aoa_new_access_token" || acct2.RefreshToken != "aor_rotated_refresh_token" {
		t.Fatalf("persisted tokens mismatch: access=%q refresh=%q", acct2.AccessToken, acct2.RefreshToken)
	}
}

// A forced refresh finishes even when the request that asked for it is
// cancelled mid-refresh: a departing client must not fail it.
func TestStoreRefreshSurvivesCancelledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "aoa_fresh", "refreshToken": "aor_rotated", "expiresIn": 3600})
	}))
	defer srv.Close()
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"acc-1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",`+
		`"client_id":"cid","client_secret":"csec","access_token":"aoa_old","access_token_expiry":2000000000,"refresh_token":"aor_old"}]}`)
	store, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.oidcBaseURL = srv.URL
	acct, err := store.EnsureFresh(ctx, "acc-1", true)
	if err != nil || acct.AccessToken != "aoa_fresh" || acct.RefreshToken != "aor_rotated" {
		t.Fatalf("refresh = %+v, %v; want the new tokens despite the cancelled request", acct, err)
	}
}

func TestStorePerAccountProxyIsolationAndValidation(t *testing.T) {
	dir := t.TempDir()

	// 1. An invalid proxy_url on disk keeps the account out of the pool: it
	// must never fall back to a direct connection.
	badDir := filepath.Join(dir, "bad")
	writeAccountFiles(t, badDir, `{"accounts":[{"id":"bad","proxy_url":"ftp://127.0.0.1:21","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at","access_token_expiry":2000000000}]}`)
	if bad, err := NewStore(badDir, 5*time.Minute, ""); err != nil || len(bad.Statuses()) != 0 {
		t.Fatalf("an account with an unsupported proxy scheme must be skipped: err=%v", err)
	}

	// 2. Per-account HTTP proxy isolation during OIDC refresh (account A -> proxyA, account B -> direct).
	var proxyAHits atomic.Int32
	var directHits atomic.Int32
	oidcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "direct-tok", "expiresIn": 3600})
	}))
	defer oidcSrv.Close()

	proxyASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyAHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "proxied-tok", "expiresIn": 3600})
	}))
	defer proxyASrv.Close()

	accDir := filepath.Join(dir, "accounts")
	payload := map[string]any{
		"accounts": []map[string]any{
			{
				"id":                  "acc-proxied",
				"proxy_url":           proxyASrv.URL,
				"tenant_url":          "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
				"client_id":           "cid",
				"client_secret":       "csec",
				"access_token":        "old-a",
				"access_token_expiry": 1,
				"refresh_token":       "rt-a",
			},
			{
				"id":                  "acc-direct",
				"proxy_url":           "direct",
				"tenant_url":          "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
				"client_id":           "cid",
				"client_secret":       "csec",
				"access_token":        "old-b",
				"access_token_expiry": 1,
				"refresh_token":       "rt-b",
			},
		},
	}
	b, _ := json.Marshal(payload)
	writeAccountFiles(t, accDir, string(b))

	// Global proxy points to proxyA, yet acc-direct explicitly sets "direct" and must bypass it.
	store, err := NewStore(accDir, 5*time.Minute, proxyASrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	store.oidcBaseURL = oidcSrv.URL

	a1, err := store.EnsureFresh(context.Background(), "acc-proxied", true)
	if err != nil || a1.AccessToken != "proxied-tok" {
		t.Fatalf("expected proxied refresh, got acct=%+v err=%v", a1, err)
	}
	a2, err := store.EnsureFresh(context.Background(), "acc-direct", true)
	if err != nil || a2.AccessToken != "direct-tok" {
		t.Fatalf("expected direct refresh, got acct=%+v err=%v", a2, err)
	}
	if proxyAHits.Load() != 1 || directHits.Load() != 1 {
		t.Fatalf("expected proxyA=1 direct=1, got proxyA=%d direct=%d", proxyAHits.Load(), directHits.Load())
	}

	// 3. SetAccountProxy updates, persists, and redacts credentials in returned status.
	changed, st, err := store.SetAccountProxy("acc-direct", "socks5h://alice:supersecret@127.0.0.1:1080")
	if err != nil || !changed {
		t.Fatalf("SetAccountProxy failed: changed=%v err=%v", changed, err)
	}
	if strings.Contains(st.Proxy, "supersecret") || !strings.Contains(st.Proxy, "socks5h://127.0.0.1:1080") {
		t.Fatalf("expected redacted proxy in status, got %q", st.Proxy)
	}
	if _, _, err := store.SetAccountProxy("acc-direct", "bad://host"); err == nil {
		t.Fatal("expected SetAccountProxy to reject invalid scheme")
	}
}

func TestStoreDifferentiatedCooldownsAndQuota(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at2","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}

	// Exponential rate-limit backoff: 1m -> 2m -> 4m -> 8m -> 15m -> 15m
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for i, w := range want {
		got := store.MarkRateLimited("a1", "throttled")
		if got != w {
			t.Fatalf("step %d: want backoff %v, got %v", i, w, got)
		}
	}
	store.NoteSuccess("a1")
	if got := store.MarkRateLimited("a1", "throttled"); got != time.Minute {
		t.Fatalf("after NoteSuccess expected backoff reset to 1m, got %v", got)
	}

	// Interim 30m session cooldown refined by exact resume_in_minutes=12 -> 12m.
	store.MarkCooldownWithKind("a1", CooldownSessionQuota, 30*time.Minute, "interim")
	kind, dur := store.UpdateQuota("a1", &QuotaInfo{
		MonthlyUsed:      50,
		MonthlyLimit:     600,
		SessionUsed:      100,
		SessionLimit:     100,
		SessionPercent:   100,
		SessionResumeMin: 12,
	})
	if kind != CooldownSessionQuota || dur != 12*time.Minute {
		t.Fatalf("expected session_quota 12m, got kind=%q dur=%v", kind, dur)
	}
	for _, st := range store.Statuses() {
		if st.ID == "a1" {
			if st.CooldownKind != CooldownSessionQuota || st.CooldownRemainingSec > 12*60+5 || st.CooldownRemainingSec < 11*60 {
				t.Fatalf("expected refined ~12m session cooldown in status, got %+v", st)
			}
		}
	}

	// Monthly quota exhausted -> monthly_quota clamped up to 72h.
	kind, dur = store.UpdateQuota("a2", &QuotaInfo{
		MonthlyUsed:     600,
		MonthlyLimit:    600,
		MonthlyPercent:  100,
		MonthlyResetsAt: time.Now().Add(200 * time.Hour).Unix(),
	})
	if kind != CooldownMonthlyQuota || dur != 72*time.Hour {
		t.Fatalf("expected monthly_quota clamped to 72h, got kind=%q dur=%v", kind, dur)
	}

	// Expired free trial -> subscription_expired 24h.
	kind, dur = store.UpdateQuota("a2", &QuotaInfo{TrialStatus: "EXPIRED"})
	if kind != CooldownSubscriptionExpired || dur != 24*time.Hour {
		t.Fatalf("expected subscription_expired 24h, got kind=%q dur=%v", kind, dur)
	}

	// ResetCooldown clears one or all accounts.
	if n := store.ResetCooldown("a1"); n != 1 {
		t.Fatalf("expected 1 cleared for a1, got %d", n)
	}
	if n := store.ResetCooldown(""); n != 1 {
		t.Fatalf("expected 1 remaining cleared for all, got %d", n)
	}
}

// A quota cooldown the next usage snapshot contradicts (quota left in every
// window) shrinks to a short recheck; other cooldowns stay as they are.
func TestStoreQuotaLeftShortensQuotaCooldown(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at2","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.MarkCooldownWithKind("a1", CooldownMonthlyQuota, 6*time.Hour, "usage limit")
	store.MarkCooldownWithKind("a2", CooldownAuthFailed, time.Hour, "refresh failed")
	left := &QuotaInfo{MonthlyUsed: 50, MonthlyLimit: 600, SessionUsed: 10, SessionLimit: 100}
	for _, id := range []string{"a1", "a2"} {
		if kind, _ := store.UpdateQuota(id, left); kind != "" {
			t.Fatalf("%s: quota left must not set a cooldown, got %q", id, kind)
		}
	}
	for _, st := range store.Statuses() {
		switch st.ID {
		case "a1":
			if st.CooldownRemainingSec > int64(quotaRecheck/time.Second) {
				t.Fatalf("a1: quota cooldown left = %ds, want at most the recheck", st.CooldownRemainingSec)
			}
		case "a2":
			if st.CooldownRemainingSec < 59*60 {
				t.Fatalf("a2: auth cooldown left = %ds, want it untouched", st.CooldownRemainingSec)
			}
		}
	}
}

// Quota left keeps an account in the pool however much is used; only an
// exhausted window cools it down, for as long as Quick says.
func TestStoreQuotaCoolsDownOnlyWhenExhausted(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at1","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	nearlyFull := &QuotaInfo{MonthlyUsed: 552, MonthlyLimit: 600, MonthlyPercent: 92, SessionUsed: 10, SessionLimit: 100, SessionPercent: 10}
	cooling := func() int64 { return store.Statuses()[0].CooldownRemainingSec }

	if kind, _ := store.UpdateQuota("a1", nearlyFull); kind != "" || cooling() != 0 {
		t.Fatalf("92%% usage must leave the account available: kind=%q cooldown=%ds", kind, cooling())
	}

	full := &QuotaInfo{MonthlyUsed: 600, MonthlyLimit: 600, SessionUsed: 10, SessionLimit: 100, SessionPercent: 10}
	if kind, dur := store.UpdateQuota("a1", full); kind != CooldownMonthlyQuota || dur != 6*time.Hour || cooling() <= 0 {
		t.Fatalf("expected a 6h monthly cooldown at 600/600, got kind=%q dur=%v cooldown=%ds", kind, dur, cooling())
	}

	store.ResetCooldown("a1")
	session := &QuotaInfo{MonthlyUsed: 10, MonthlyLimit: 600, SessionUsed: 100, SessionLimit: 100, SessionResumeMin: 20}
	if kind, dur := store.UpdateQuota("a1", session); kind != CooldownSessionQuota || dur != 20*time.Minute {
		t.Fatalf("expected a session cooldown from used/limit when Quick omits the percentage, got kind=%q dur=%v", kind, dur)
	}
}

func TestStoreHotReloadPreservesStateAndUpsert(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"keep","tenant_url":"https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c1","access_token":"fresh-mem","access_token_expiry":2000009999,"refresh_token":"rt-fresh"},
		{"id":"drop","tenant_url":"https://c2.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c2","access_token":"at2","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.MarkRateLimited("keep", "brief throttle")

	// An unusable new file is reported and leaves the pool as it was.
	badFile := filepath.Join(dir, "bad.json")
	_ = os.WriteFile(badFile, []byte(`{"id":"bad","proxy_url":"ftp://bad","tenant_url":"https://x"}`), 0o600)
	res, err := store.Reload()
	if err != nil || len(res.Skipped) != 1 || !strings.HasPrefix(res.Skipped[0], "bad.json: ") {
		t.Fatalf("expected bad.json reported as skipped, got %+v err=%v", res, err)
	}
	if store.AccountCount() != 2 || len(res.Added)+len(res.Removed) != 0 {
		t.Fatalf("a skipped file changed the pool: count=%d res=%+v", store.AccountCount(), res)
	}
	_ = os.Remove(badFile)

	// Valid reload: keep gets proxy changed (with older disk token -> must keep newer in-memory token),
	// drop is removed, added is new.
	_ = os.Remove(filepath.Join(dir, "02.json"))
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"keep","proxy_url":"socks5h://127.0.0.1:1080","tenant_url":"https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c1","access_token":"stale-disk","access_token_expiry":2000001000,"refresh_token":"rt-old"}
	]}`)
	_ = os.WriteFile(filepath.Join(dir, "added.json"), []byte(`{"id":"added","tenant_url":"https://c3.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c3","access_token":"at3","access_token_expiry":2000000000}`), 0o600)

	res, err = store.Reload()
	if err != nil {
		t.Fatalf("Reload failed: %v", err)
	}
	if len(res.Added) != 1 || res.Added[0] != "added" || len(res.Removed) != 1 || res.Removed[0] != "drop" || len(res.ProxyChanged) != 1 || res.ProxyChanged[0] != "keep" {
		t.Fatalf("unexpected ReloadResult: %+v", res)
	}
	kept, ok := store.GetAccount("keep")
	if !ok || kept.AccessToken != "fresh-mem" || kept.RefreshToken != "rt-fresh" {
		t.Fatalf("expected newer in-memory tokens preserved, got %+v", kept)
	}

	// UpsertAccounts preserves existing proxy_url when incoming leaves proxy_url empty.
	addIDs, updIDs, err := UpsertAccounts(dir, []Account{
		{ID: "keep", TenantURL: "https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev", AccessToken: "newest"},
		{ID: "third", TenantURL: "https://c4.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev", AccessToken: "at4"},
	})
	if err != nil || len(addIDs) != 1 || addIDs[0] != "third" || len(updIDs) != 1 || updIDs[0] != "keep" {
		t.Fatalf("unexpected UpsertAccounts result: add=%v upd=%v err=%v", addIDs, updIDs, err)
	}
	reloaded, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := reloaded.GetAccount("keep")
	if k2.ProxyURL != "socks5h://127.0.0.1:1080" || k2.AccessToken != "newest" {
		t.Fatalf("expected UpsertAccounts to preserve proxy_url and update token, got %+v", k2)
	}
}

func TestParseAccountsEmptyAndToggleDelete(t *testing.T) {
	// Explicit empty list forms succeed; empty object without accounts key fails.
	if list, err := ParseAccountsJSONBytes([]byte(`{"accounts":[]}`)); err != nil || len(list) != 0 {
		t.Fatalf("expected empty envelope to succeed, got len=%d err=%v", len(list), err)
	}
	if list, err := ParseAccountsJSONBytes([]byte(`[]`)); err != nil || len(list) != 0 {
		t.Fatalf("expected empty array to succeed, got len=%d err=%v", len(list), err)
	}
	if _, err := ParseAccountsJSONBytes([]byte(`{}`)); err == nil {
		t.Fatalf("expected bare empty object to fail")
	}

	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"t1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"https://c2.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"t2","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}

	// Toggle disable -> persists and lowers AccountCount.
	changed, st, err := store.SetAccountDisabled("a1", true)
	if err != nil || !changed || !st.Disabled {
		t.Fatalf("expected a1 disabled, changed=%v st=%+v err=%v", changed, st, err)
	}
	if store.AccountCount() != 1 {
		t.Fatalf("expected 1 enabled account, got %d", store.AccountCount())
	}
	// Idempotent second call reports changed=false.
	if changed2, _, err := store.SetAccountDisabled("a1", true); err != nil || changed2 {
		t.Fatalf("expected idempotent disable, changed=%v err=%v", changed2, err)
	}
	// Not found returns error.
	if _, _, err := store.SetAccountDisabled("missing", true); err == nil {
		t.Fatalf("expected not found error")
	}
	// Re-enable persists across fresh store reload.
	if changed, st, err = store.SetAccountDisabled("a1", false); err != nil || !changed || st.Disabled {
		t.Fatalf("expected a1 re-enabled, changed=%v st=%+v err=%v", changed, st, err)
	}

	// Deleting each account removes its file; the directory reads back empty.
	if ok, err := store.DeleteAccount("a1"); err != nil || !ok {
		t.Fatalf("delete a1 failed: ok=%v err=%v", ok, err)
	}
	if _, err := store.DeleteAccount("a1"); err == nil {
		t.Fatalf("expected second delete of a1 to fail")
	}
	if ok, err := store.DeleteAccount("a2"); err != nil || !ok {
		t.Fatalf("delete last account a2 failed: ok=%v err=%v", ok, err)
	}
	reloaded, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatalf("reloading the emptied directory failed: %v", err)
	}
	if len(reloaded.Statuses()) != 0 {
		t.Fatalf("expected 0 accounts after reload, got %d", len(reloaded.Statuses()))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("deleted accounts left files behind: %v", entries)
	}
}

func TestStoreUpdateProfileAndPreservation(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"social-1","tenant_url":"https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"cid-1","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}

	if !store.UpdateProfile("social-1", "alice@example.com", "Alice Chen", "123456789012", "ext-1") {
		t.Fatal("expected UpdateProfile to report change")
	}
	if store.UpdateProfile("social-1", "alice@example.com", "Alice Chen", "123456789012", "ext-1") {
		t.Fatal("expected idempotent second UpdateProfile to return false")
	}

	// Verify Statuses() exposes Email & DisplayName and disk persisted them.
	sts := store.Statuses()
	if len(sts) != 1 || sts[0].Email != "alice@example.com" || sts[0].DisplayName != "Alice Chen" {
		t.Fatalf("unexpected status after UpdateProfile: %+v", sts)
	}
	reloaded, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if acct, ok := reloaded.GetAccount("social-1"); !ok || acct.Email != "alice@example.com" || acct.DisplayName != "Alice Chen" || acct.ExternalID != "ext-1" {
		t.Fatalf("profile did not persist across reload: ok=%v acct=%+v", ok, acct)
	}
	// The learned email renames the file.
	if names := dirNames(t, dir); strings.Join(names, ",") != "alice@example.com__social-1.json" {
		t.Fatalf("files after the email was learned = %v", names)
	}

	// Upsert matching by email+tenant_url updates existing account ID and preserves display_name.
	added, updated, err := UpsertAccounts(dir, []Account{{
		ID:          "social-new-temp",
		Email:       "ALICE@example.com",
		TenantURL:   "https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		AccessToken: "at-new",
	}})
	if err != nil || len(added) != 0 || len(updated) != 1 || updated[0] != "social-1" {
		t.Fatalf("expected email match update on social-1, got added=%v updated=%v err=%v", added, updated, err)
	}
	reloaded2, _ := NewStore(dir, 5*time.Minute, "")
	if acct, ok := reloaded2.GetAccount("social-1"); !ok || acct.DisplayName != "Alice Chen" || acct.AccessToken != "at-new" {
		t.Fatalf("expected preserved display_name and updated token, got ok=%v acct=%+v", ok, acct)
	}
}

// The server writes only the files of the accounts it changes: an account a
// CLI login adds meanwhile is neither overwritten nor loaded, and a deleted
// account's file stays deleted.
func TestStoreWritesOnlyItsOwnAccountFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "aoa_refreshed", "expiresIn": 3600})
	}))
	defer srv.Close()

	dir := t.TempDir()
	tenant := "https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"`+tenant+`","client_id":"cid","client_secret":"csec","refresh_token":"aor","access_token":"t1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"https://c2.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"t2","access_token_expiry":2000000000}
	]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.oidcBaseURL = srv.URL

	fileIDs := func() map[string]Account {
		t.Helper()
		list, err := LoadAccountsDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]Account, len(list))
		for _, a := range list {
			out[a.ID] = *a
		}
		return out
	}
	refresh := func() {
		t.Helper()
		if _, err := store.EnsureFresh(context.Background(), "a1", true); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := UpsertAccounts(dir, []Account{{ID: "a3", TenantURL: "https://c3.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev", AccessToken: "t3"}}); err != nil {
		t.Fatal(err)
	}
	refresh()
	got := fileIDs()
	if len(got) != 3 || got["a1"].AccessToken != "aoa_refreshed" || got["a3"].AccessToken != "t3" {
		t.Fatalf("refresh lost the CLI account or the new token: %+v", got)
	}
	if _, held := store.GetAccount("a3"); held {
		t.Fatal("a save must not load other files into the pool")
	}

	if ok, err := store.DeleteAccount("a2"); err != nil || !ok {
		t.Fatalf("delete a2: ok=%v err=%v", ok, err)
	}
	refresh()
	if got = fileIDs(); len(got) != 2 || got["a2"].ID != "" {
		t.Fatalf("after delete and refresh want a1+a3, got %+v", got)
	}
}

func TestCloudSkillsStateSurvivesRestartReloginAndClears(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"a1","tenant_url":"https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"t1","access_token_expiry":2000000000}]}`)
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	first := &CloudSkillsRestore{Skills: []string{"a", "b"}}
	second := &CloudSkillsRestore{Skills: []string{"b", "c"}, Integrations: []string{"skill:kb"}}
	if _, err := store.SetCloudSkillsState("a1", first.Merge(second), true); err != nil {
		t.Fatal(err)
	}

	reloaded, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	acct, _ := reloaded.GetAccount("a1")
	if r := acct.CloudSkillsRestore; r == nil || strings.Join(r.Skills, ",") != "a,b,c" || strings.Join(r.Integrations, ",") != "skill:kb" {
		t.Fatalf("restore list after restart = %+v", acct.CloudSkillsRestore)
	}
	if st := reloaded.Statuses()[0]; st.CloudSkillsRestorable != 4 || !st.CloudSkillsManual {
		t.Fatalf("restorable = %d manual = %v, want 4 and true", st.CloudSkillsRestorable, st.CloudSkillsManual)
	}

	// Logging the account in again carries no skill state and must keep it.
	if _, _, err := UpsertAccounts(dir, []Account{{ID: "a1", TenantURL: acct.TenantURL, AccessToken: "t2", AccessTokenExpiry: 2000000000}}); err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.Reload(); err != nil {
		t.Fatal(err)
	}
	if acct, _ := reloaded.GetAccount("a1"); acct.CloudSkillsRestore.Empty() || !acct.CloudSkillsManual {
		t.Fatalf("re-login dropped the skill state: %+v manual=%v", acct.CloudSkillsRestore, acct.CloudSkillsManual)
	}

	if _, err := reloaded.SetCloudSkillsState("a1", &CloudSkillsRestore{}, false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "a1.json"))
	if !strings.Contains(string(data), `"id": "a1"`) || strings.Contains(string(data), "cloud_skills_restore") || strings.Contains(string(data), "cloud_skills_manual") {
		t.Fatalf("an emptied restore list stays in the account file:\n%s", data)
	}
}
