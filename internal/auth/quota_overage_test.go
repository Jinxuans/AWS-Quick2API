package auth

import (
	"testing"
	"time"
)

func TestMonthlyExhaustedHonorsSoftAndOverage(t *testing.T) {
	// A soft monthly window (enterprise overage_monthly entitlement) is never
	// a hard stop, even past its displayed allowance.
	soft := &QuotaInfo{MonthlyUsed: 2000, MonthlyLimit: 1080, MonthlyPercent: 185, MonthlySoft: true}
	if monthlyExhausted(soft) {
		t.Fatal("soft monthly window reported exhausted")
	}
	// Base monthly full with a separate overage window still has room.
	dual := &QuotaInfo{
		MonthlyUsed: 600, MonthlyLimit: 600, MonthlyPercent: 100,
		OverageUsed: 10, OverageLimit: 200, OveragePercent: 5,
	}
	if monthlyExhausted(dual) {
		t.Fatal("monthly full with overage room reported exhausted")
	}
	dual.OverageUsed = 200
	dual.OveragePercent = 100
	if !monthlyExhausted(dual) {
		t.Fatal("both monthly and overage full not reported exhausted")
	}
	// No overage room falls back to the base monthly window.
	base := &QuotaInfo{MonthlyUsed: 600, MonthlyLimit: 600, MonthlyPercent: 100}
	if !monthlyExhausted(base) {
		t.Fatal("full base monthly window not reported exhausted")
	}
}

func TestUpdateQuotaSoftMonthlyAndOverageCooldowns(t *testing.T) {
	s, _ := stateStore(t)
	now := time.Now()
	reset := now.Add(12 * time.Hour).Unix()

	// Enterprise overage-only account past its 1080 minute entitlement must
	// stay available: exceeding the allowance is billable overage.
	kind, dur := s.UpdateQuota("a1", &QuotaInfo{
		MonthlyUsed: 1081, MonthlyLimit: 1080, MonthlyPercent: 100, MonthlyResetsAt: reset,
		MonthlySoft: true, SessionUsed: 0, SessionLimit: 100, SessionPercent: 0, UpdatedAt: now.Unix(),
	})
	if kind != "" || dur != 0 {
		t.Fatalf("soft monthly update returned cooldown %q/%s", kind, dur)
	}
	if st := statusOf(t, s, "a1"); st.CooldownRemainingSec != 0 || st.CooldownKind != "" {
		t.Fatalf("soft monthly account cooled down: %+v", st)
	}

	// Base monthly full but overage room remains: no monthly cooldown.
	kind, _ = s.UpdateQuota("a2", &QuotaInfo{
		MonthlyUsed: 600, MonthlyLimit: 600, MonthlyPercent: 100, MonthlyResetsAt: reset,
		OverageUsed: 10, OverageLimit: 200, OveragePercent: 5,
		SessionUsed: 0, SessionLimit: 100, UpdatedAt: now.Unix(),
	})
	if kind != "" {
		t.Fatalf("overage room produced cooldown %q", kind)
	}
	// Overage exhausted too: the monthly window is full.
	kind, _ = s.UpdateQuota("a2", &QuotaInfo{
		MonthlyUsed: 600, MonthlyLimit: 600, MonthlyPercent: 100, MonthlyResetsAt: reset,
		OverageUsed: 200, OverageLimit: 200, OveragePercent: 100,
		SessionUsed: 0, SessionLimit: 100, UpdatedAt: now.Unix(),
	})
	if kind != CooldownMonthlyQuota {
		t.Fatalf("exhausted overage cooldown kind = %q, want %q", kind, CooldownMonthlyQuota)
	}
	if st := statusOf(t, s, "a2"); st.CooldownRemainingSec <= 0 || st.CooldownKind != CooldownMonthlyQuota {
		t.Fatalf("exhausted overage status: %+v", st)
	}
}

func TestCapacityIncludesRemainingOverageWindow(t *testing.T) {
	s, _ := statePickStore(t)
	now := time.Now()
	reset := now.Add(12 * time.Hour).Unix()
	s.UpdateQuota("a", &QuotaInfo{
		MonthlyUsed: 600, MonthlyLimit: 600, MonthlyPercent: 100, MonthlyResetsAt: reset,
		OverageUsed: 40, OverageLimit: 200, OveragePercent: 20,
		SessionUsed: 0, SessionLimit: 100, UpdatedAt: now.Unix(),
	})
	if cap := s.Capacity(now); cap.MonthlyUnitsLeft != 160 {
		t.Fatalf("monthly units left = %d, want overage remainder 160", cap.MonthlyUnitsLeft)
	}
}

func statePickStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"a","tenant_url":"`+testTenant+`","access_token":"t","access_token_expiry":2000000000}]}`)
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}
