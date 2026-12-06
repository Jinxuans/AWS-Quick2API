package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// stateStore opens a store over two accounts, a1 and a2, that need no token
// refresh.
func stateStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"`+testTenant+`","access_token":"t1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"`+testTenant+`","access_token":"t2","access_token_expiry":2000000000}
	]}`)
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	s.SetPreloadHalfLife(time.Hour)
	return s, dir
}

func reopen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	s.SetPreloadHalfLife(time.Hour)
	return s
}

func statusOf(t *testing.T, s *Store, id string) AccountStatus {
	t.Helper()
	for _, st := range s.Statuses() {
		if st.ID == id {
			return st
		}
	}
	t.Fatalf("no account %q", id)
	return AccountStatus{}
}

func readFileJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}

// A restart must bring back what the pool had learned: an account in
// cooldown stays out, its quota reading and its failure and first-turn
// counts are still there.
func TestRuntimeStateSurvivesRestart(t *testing.T) {
	s, dir := stateStore(t)
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 100, MonthlyLimit: 100, MonthlyPercent: 100})
	s.NoteFailure("a1")
	s.NotePreload("a1", false)
	s.MarkRateLimited("a2", "slow down")
	if n, err := s.FlushState(); err != nil || n != 2 {
		t.Fatalf("FlushState = %d, %v; want 2 files", n, err)
	}

	doc := readFileJSON(t, filepath.Join(dir, s.files["a1"]))
	if _, ok := doc["runtime"]; !ok {
		t.Fatalf("a1's file has no runtime state: %v", doc)
	}
	if doc["access_token"] != "t1" {
		t.Fatalf("credentials changed: %v", doc)
	}

	s2 := reopen(t, dir)
	a1 := statusOf(t, s2, "a1")
	if a1.CooldownKind != CooldownMonthlyQuota || a1.CooldownRemainingSec < 3600 {
		t.Errorf("a1 cooldown = %q for %ds, want monthly_quota for hours", a1.CooldownKind, a1.CooldownRemainingSec)
	}
	if a1.Quota == nil || a1.Quota.MonthlyUsed != 100 {
		t.Errorf("a1 quota = %+v", a1.Quota)
	}
	if rt := s2.runtime["a1"]; rt.failures < 0.9 || rt.preloadMisses < 0.9 {
		t.Errorf("a1 failures=%v preload misses=%v, want about 1 each", rt.failures, rt.preloadMisses)
	}
	if s2.isAvailable("a1") {
		t.Error("a1 is available despite its restored cooldown")
	}
	a2 := statusOf(t, s2, "a2")
	if a2.CooldownKind != CooldownRateLimited || a2.LastError != "slow down" {
		t.Errorf("a2 = %q / %q", a2.CooldownKind, a2.LastError)
	}
	if s2.runtime["a1"].dirty {
		t.Error("restored state counts as unsaved")
	}
}

// A cooldown that ended while the gateway was down must not come back; the
// quota reading may, it is replaced at the next measurement.
func TestEndedCooldownIsNotRestored(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"`+testTenant+`","access_token":"t1","access_token_expiry":2000000000,
		 "runtime":{"saved_at":1000,"cooldown_until":1100,"cooldown_kind":"rate_limited","last_error":"old",
		            "quota":{"monthly_used":3,"monthly_limit":10,"monthly_percent":30,"updated_at":1000}}}
	]}`)
	st := statusOf(t, reopen(t, dir), "a1")
	if st.CooldownRemainingSec != 0 || st.CooldownKind != "" || st.LastError != "" {
		t.Errorf("ended cooldown restored: %+v", st)
	}
	if st.Quota == nil || st.Quota.MonthlyUsed != 3 {
		t.Errorf("quota = %+v", st.Quota)
	}
}

// The state is a file detail: account snapshots (the console's export and
// status) never carry it.
func TestRuntimeStateIsNotPartOfAccount(t *testing.T) {
	s, _ := stateStore(t)
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 1, MonthlyLimit: 10})
	if _, err := s.FlushState(); err != nil {
		t.Fatal(err)
	}
	for _, a := range s.AccountsSnapshot() {
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		if _, ok := doc["runtime"]; ok {
			t.Errorf("account %s carries runtime state: %s", a.ID, raw)
		}
	}
}

func TestFlushStateWritesOnlyChangedAccounts(t *testing.T) {
	s, _ := stateStore(t)
	if n, _ := s.FlushState(); n != 0 {
		t.Fatalf("nothing changed, FlushState wrote %d", n)
	}
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 1, MonthlyLimit: 10})
	if n, err := s.FlushState(); err != nil || n != 1 {
		t.Fatalf("FlushState = %d, %v; want 1", n, err)
	}
	if n, _ := s.FlushState(); n != 0 {
		t.Fatalf("second FlushState wrote %d", n)
	}
	// A clean turn on an account with nothing to clear changes nothing.
	s.NoteSuccess("a2")
	if n, _ := s.FlushState(); n != 0 {
		t.Fatalf("NoteSuccess alone made %d files dirty", n)
	}
	// A clean turn that clears an error label does.
	s.MarkCooldown("a2", time.Minute, "boom")
	_, _ = s.FlushState()
	s.NoteSuccess("a2")
	if n, _ := s.FlushState(); n != 1 {
		t.Fatalf("clearing the error label wrote %d files, want 1", n)
	}
}

// Any other write of an account's file carries the current state, and leaves
// nothing unsaved behind.
func TestCredentialWriteCarriesRuntimeState(t *testing.T) {
	s, dir := stateStore(t)
	s.MarkCooldownWithKind("a1", CooldownSessionQuota, time.Hour, "session quota")
	if _, _, err := s.SetAccountProxy("a1", ""); err != nil {
		t.Fatal(err)
	}
	doc := readFileJSON(t, filepath.Join(dir, s.files["a1"]))
	rs, _ := doc["runtime"].(map[string]any)
	if rs == nil || rs["cooldown_kind"] != CooldownSessionQuota {
		t.Fatalf("runtime = %v", doc["runtime"])
	}
	if n, _ := s.FlushState(); n != 0 {
		t.Fatalf("state was already written, FlushState wrote %d", n)
	}
}

// A state flush must not undo a hand edit that no reload has picked up yet;
// after the reload it is written, on top of the edit.
func TestFlushStateWaitsForReloadAfterOutsideEdit(t *testing.T) {
	s, dir := stateStore(t)
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 1, MonthlyLimit: 10})
	if _, err := s.FlushState(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, s.files["a1"])
	doc := readFileJSON(t, path)
	doc["disabled"] = true
	edited, _ := json.Marshal(doc)
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(10 * time.Second)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}

	s.NoteFailure("a1")
	if n, err := s.FlushState(); err != nil || n != 0 {
		t.Fatalf("FlushState over an outside edit = %d, %v; want it skipped", n, err)
	}
	if got := readFileJSON(t, path); got["disabled"] != true {
		t.Fatalf("the hand edit was overwritten: %v", got)
	}

	if _, err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if n, err := s.FlushState(); err != nil || n != 1 {
		t.Fatalf("FlushState after the reload = %d, %v; want 1", n, err)
	}
	got := readFileJSON(t, filepath.Join(dir, s.files["a1"]))
	if got["disabled"] != true {
		t.Errorf("the edit was lost: %v", got)
	}
	if rs, _ := got["runtime"].(map[string]any); rs == nil || rs["failures"] == nil {
		t.Errorf("failure count not saved: %v", got["runtime"])
	}
}

// A reload keeps what the running pool knows about its accounts, and gives
// an account that was only just added the state its file carries.
func TestReloadKeepsRunningStateAndRestoresNewAccounts(t *testing.T) {
	s, dir := stateStore(t)
	s.MarkCooldownWithKind("a1", CooldownSessionQuota, time.Hour, "session quota")
	until := time.Now().Add(2 * time.Hour).Unix()
	extra := `{"id":"a3","tenant_url":"` + testTenant + `","access_token":"t3","access_token_expiry":2000000000,
		"runtime":{"saved_at":1,"cooldown_until":` + itoa(until) + `,"cooldown_kind":"monthly_quota"}}`
	if err := os.WriteFile(filepath.Join(dir, "03.json"), []byte(extra), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := s.Reload()
	if err != nil || len(res.Added) != 1 {
		t.Fatalf("Reload = %+v, %v", res, err)
	}
	if st := statusOf(t, s, "a1"); st.CooldownKind != CooldownSessionQuota {
		t.Errorf("a1 lost its cooldown on reload: %+v", st)
	}
	if st := statusOf(t, s, "a3"); st.CooldownKind != CooldownMonthlyQuota || st.CooldownRemainingSec < 3600 {
		t.Errorf("a3 = %+v, want its file's cooldown", st)
	}
}

// Signing an account in again keeps what is true of the account (its quota)
// and drops the cooldown the old token earned.
func TestSigningInAgainKeepsQuotaButNotAuthCooldown(t *testing.T) {
	s, dir := stateStore(t)
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 5, MonthlyLimit: 10})
	s.NoteAuthRejected("a1")
	if _, err := s.FlushState(); err != nil {
		t.Fatal(err)
	}
	fresh := Account{ID: "a1", TenantURL: testTenant, AccessToken: "new", AccessTokenExpiry: 2000000000}
	if _, updated, err := UpsertAccounts(dir, []Account{fresh}); err != nil || len(updated) != 1 {
		t.Fatalf("UpsertAccounts = %v, %v", updated, err)
	}
	st := statusOf(t, reopen(t, dir), "a1")
	if st.CooldownKind != "" || st.CooldownRemainingSec != 0 {
		t.Errorf("the old token's cooldown survived the login: %+v", st)
	}
	if st.Quota == nil || st.Quota.MonthlyUsed != 5 {
		t.Errorf("quota lost on login: %+v", st.Quota)
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
