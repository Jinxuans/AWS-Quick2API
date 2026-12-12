package quick

import (
	"context"
	"testing"
	"time"
)

// The refresher measures an account when it has no snapshot, after
// quotaTurns turns or once the snapshot is older than the interval, and
// leaves an account whose last attempt failed alone for quotaRetry.
func TestQuotaRefresherMeasuresDueAccounts(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	setUsage := func(usage map[string]any) {
		gateway.mu.Lock()
		gateway.usage = usage
		gateway.mu.Unlock()
	}
	fetches := func() int {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return gateway.usageFetches
	}
	ctx := context.Background()
	const interval = 10 * time.Minute
	failed := map[string]time.Time{}
	start := time.Now()
	step := func(label string, now time.Time, want int) {
		t.Helper()
		manager.refreshDueQuotas(ctx, interval, failed, now)
		if got := fetches(); got != want {
			t.Fatalf("%s: %d profile/usage requests, want %d", label, got, want)
		}
	}

	setUsage(map[string]any{
		"monthly": map[string]any{"used": 42, "limit": 100, "percent": 42},
		"session": map[string]any{"used": 5, "limit": 100, "percent": 5},
	})
	step("never measured", start, 1)
	if quota := manager.store.Statuses()[0].Quota; quota == nil || quota.MonthlyPercent != 42 || quota.SessionPercent != 5 {
		t.Fatalf("the snapshot must be recorded, got %+v", quota)
	}
	step("fresh snapshot", start, 1)

	for range quotaTurns {
		manager.store.NoteSuccess("a1")
	}
	step("busy account", start, 2)
	step("old snapshot", start.Add(interval+time.Minute), 3)

	setUsage(nil) // profile/usage without quota numbers
	step("failing account", start.Add(2*interval+time.Minute), 4)
	step("failure backs off", start.Add(2*interval+2*time.Minute), 4)
	step("retry after quotaRetry", start.Add(2*interval+time.Minute+quotaRetry), 5)
}

// One tick's batch spreads a pass over the interval, never more than
// quotaMaxPerMinute and never less than one account.
func TestQuotaBatchSizing(t *testing.T) {
	for _, tc := range []struct {
		due      int
		interval time.Duration
		want     int
	}{
		{0, 10 * time.Minute, 1},
		{1, 10 * time.Minute, 1},
		{30, 10 * time.Minute, 1},
		{60, 10 * time.Minute, 2},
		{300, 10 * time.Minute, 10},
		{6000, 10 * time.Minute, 10}, // capped at 30 reads a minute
		{60, time.Minute, 10},
		{5, time.Second, 5},
	} {
		if got := quotaBatch(tc.due, tc.interval); got != tc.want {
			t.Errorf("quotaBatch(%d, %v) = %d, want %d", tc.due, tc.interval, got, tc.want)
		}
	}
}
