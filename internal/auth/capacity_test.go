package auth

import (
	"math"
	"testing"
	"time"
)

func almost(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// A burn delta only counts growth inside one monthly window; a decrease or a
// new reset time is a reset, not negative burn.
func TestMonthlyBurnDeltaIgnoresResetsAndDecreases(t *testing.T) {
	prev := &QuotaInfo{MonthlyUsed: 100, MonthlyResetsAt: 1000}
	if got := monthlyBurnDelta(prev, &QuotaInfo{MonthlyUsed: 150, MonthlyResetsAt: 1000}); got != 50 {
		t.Fatalf("increase = %d, want 50", got)
	}
	if got := monthlyBurnDelta(prev, &QuotaInfo{MonthlyUsed: 90, MonthlyResetsAt: 1000}); got != 0 {
		t.Fatalf("decrease = %d, want 0", got)
	}
	if got := monthlyBurnDelta(prev, &QuotaInfo{MonthlyUsed: 150, MonthlyResetsAt: 2000}); got != 0 {
		t.Fatalf("reset window = %d, want 0", got)
	}
	if got := monthlyBurnDelta(nil, prev); got != 0 {
		t.Fatalf("first reading = %d, want 0", got)
	}
}

// Increases land in hourly buckets over the rolling window; a pass over the
// tracker sums them until the history is long enough for a rate.
func TestCapacityBurnBucketsAndWindow(t *testing.T) {
	var tr capacityTracker
	// Aligned to the hour so the bucket edges do not depend on the test's
	// wall-clock minute.
	start := time.Now().Truncate(time.Hour).Add(-3 * time.Hour)
	tr.record(start, 100)
	tr.record(start.Add(10*time.Minute), 50) // same hour
	tr.record(start.Add(80*time.Minute), 30) // next hour
	units, window := tr.burn(start.Add(90 * time.Minute))
	if units != 180 || !almost(window.Hours(), 1.5) {
		t.Fatalf("burn = %d units over %v, want 180 over 1.5h", units, window)
	}
	if units, _ := tr.burn(start.Add(8 * time.Hour)); units != 0 {
		t.Fatalf("old buckets = %d units, want them outside the rolling window", units)
	}
}

// Remaining quota counts enabled accounts with a reading that are not in a
// monthly cooldown; unread accounts are counted separately.
func TestCapacityRemainingSkipsMonthlyCooldownAndUnread(t *testing.T) {
	store := newPickStore(t, "active", "stopped", "unread")
	now := time.Now()
	reset := now.Add(24 * time.Hour).Unix()
	store.UpdateQuota("active", &QuotaInfo{MonthlyLimit: 100, MonthlyUsed: 40, MonthlyPercent: 40, MonthlyResetsAt: reset, UpdatedAt: now.Unix()})
	// A monthly cooldown (here from Quick refusing turns) freezes the 20
	// units its reading still shows.
	store.UpdateQuota("stopped", &QuotaInfo{MonthlyLimit: 100, MonthlyUsed: 80, MonthlyPercent: 80, MonthlyResetsAt: reset, UpdatedAt: now.Unix()})
	store.MarkCooldownWithKind("stopped", CooldownMonthlyQuota, time.Hour, "monthly usage limit")

	capacity := store.Capacity(now)
	if capacity.MonthlyUnitsLeft != 60 {
		t.Fatalf("monthly units left = %d, want 60 (the cooldown's 20 excluded)", capacity.MonthlyUnitsLeft)
	}
	if capacity.AccountsWithoutReading != 1 {
		t.Fatalf("accounts without reading = %d, want 1", capacity.AccountsWithoutReading)
	}
	if capacity.NextResetAt != reset || capacity.NextResetUnits != 100 {
		t.Fatalf("next restore = %d (+%d), want %d (+100)", capacity.NextResetAt, capacity.NextResetUnits, reset)
	}
}

// Runway is left divided by the observed hourly burn; the next restore sums
// the limits of the accounts resetting in the same clock hour.
func TestCapacityRunwayAndNextRestore(t *testing.T) {
	store := newPickStore(t, "active", "full-a", "full-b")
	now := time.Now()
	reset := now.Add(10 * time.Hour).Truncate(time.Hour)
	store.UpdateQuota("active", &QuotaInfo{MonthlyLimit: 1000, MonthlyUsed: 900, MonthlyPercent: 90, MonthlyResetsAt: reset.Unix(), UpdatedAt: now.Unix()})
	store.UpdateQuota("full-a", &QuotaInfo{MonthlyLimit: 500, MonthlyUsed: 500, MonthlyPercent: 100, MonthlyResetsAt: reset.Unix(), UpdatedAt: now.Unix()})
	store.UpdateQuota("full-b", &QuotaInfo{MonthlyLimit: 300, MonthlyUsed: 300, MonthlyPercent: 100, MonthlyResetsAt: reset.Add(10 * time.Minute).Unix(), UpdatedAt: now.Unix()})

	store.mu.Lock()
	store.capacity.since = now.Add(-2 * time.Hour)
	store.capacity.buckets = []burnBucket{
		{hour: now.Add(-2 * time.Hour).Truncate(time.Hour).Unix(), units: 200},
		{hour: now.Add(-time.Hour).Truncate(time.Hour).Unix(), units: 200},
	}
	store.mu.Unlock()

	capacity := store.Capacity(now)
	if capacity.MonthlyUnitsLeft != 100 {
		t.Fatalf("monthly units left = %d, want 100", capacity.MonthlyUnitsLeft)
	}
	if !almost(capacity.BurnWindowHours, 2) || !almost(capacity.BurnPerHour, 200) {
		t.Fatalf("burn = %v/h over %v, want 200/h over 2h", capacity.BurnPerHour, capacity.BurnWindowHours)
	}
	if capacity.RunwayHours == nil || !almost(*capacity.RunwayHours, 0.5) {
		t.Fatalf("runway = %v, want 0.5h", capacity.RunwayHours)
	}
	if capacity.NextResetAt != reset.Unix() || capacity.NextResetUnits != 800 {
		t.Fatalf("next restore = %d (+%d), want %d (+800)", capacity.NextResetAt, capacity.NextResetUnits, reset.Unix())
	}
}

// Less than an hour of history reports the window but no rate or runway.
func TestCapacityNeedsAnHourOfBurn(t *testing.T) {
	store := newPickStore(t, "a")
	now := time.Now()
	store.UpdateQuota("a", &QuotaInfo{MonthlyLimit: 1000, MonthlyUsed: 100, MonthlyPercent: 10, UpdatedAt: now.Unix()})
	store.mu.Lock()
	store.capacity.since = now.Add(-30 * time.Minute)
	store.capacity.buckets = []burnBucket{{hour: now.Add(-30 * time.Minute).Truncate(time.Hour).Unix(), units: 75}}
	store.mu.Unlock()

	capacity := store.Capacity(now)
	if !almost(capacity.BurnWindowHours, 0.5) {
		t.Fatalf("window = %v, want 0.5h", capacity.BurnWindowHours)
	}
	if capacity.BurnPerHour != 0 || capacity.RunwayHours != nil {
		t.Fatalf("rate = %v, runway = %v; want no rate before an hour", capacity.BurnPerHour, capacity.RunwayHours)
	}
}
