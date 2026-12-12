package auth

import (
	"math"
	"testing"
	"time"
)

// Stagger mode prefers a started session window scaled by monthly quota left,
// keeps unstarted windows as a small reserve, and stops preferring a window
// at the stop percentage (95% when quota_stop_percent is off).
func TestStaggerWeights(t *testing.T) {
	store := newPickStore(t, "started", "reserve", "stopped")
	store.SetQuotaWeighting("stagger")
	now := time.Now()
	store.UpdateQuota("started", &QuotaInfo{SessionUsed: 10, SessionPercent: 10, MonthlyPercent: 50, UpdatedAt: now.Unix()})
	store.UpdateQuota("reserve", &QuotaInfo{SessionUsed: 0, MonthlyPercent: 50, UpdatedAt: now.Unix()})
	store.UpdateQuota("stopped", &QuotaInfo{SessionUsed: 96, SessionPercent: 96, MonthlyPercent: 50, UpdatedAt: now.Unix()})

	if got := store.weightLocked("started", now); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("started weight = %v, want monthly left 0.5", got)
	}
	if got := store.weightLocked("reserve", now); got >= minPickWeight*10 {
		t.Fatalf("reserve weight = %v, want it held far below a started account", got)
	}
	if got := store.weightLocked("stopped", now); got != 0 {
		t.Fatalf("weight above the 95%% stagger stop = %v, want 0", got)
	}

	store.SetQuotaStopPercent(99)
	if got := store.weightLocked("stopped", now); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("weight at 96%% with quota_stop_percent=99 = %v, want 0.5", got)
	}
}

// Unstarted session windows are held back only while a started, preferred
// account has a free connection; the hold disappears in even mode.
func TestStaggerReserve(t *testing.T) {
	store := newPickStore(t, "started", "reserve")
	store.SetQuotaWeighting("stagger")
	now := time.Now()
	store.UpdateQuota("started", &QuotaInfo{SessionUsed: 5, SessionPercent: 5, MonthlyPercent: 10, UpdatedAt: now.Unix()})
	store.UpdateQuota("reserve", &QuotaInfo{MonthlyPercent: 10, UpdatedAt: now.Unix()})
	free := func(n int) LoadFunc {
		return func(id string) (int, int) {
			if id == "started" {
				return n, 5
			}
			return 1, 5
		}
	}

	reserve := store.StaggerReserve(free(1), now)
	if !reserve["reserve"] || reserve["started"] {
		t.Fatalf("reserve = %v, want only the unstarted account held", reserve)
	}
	if got := store.StaggerReserve(free(0), now); got != nil {
		t.Fatalf("reserve = %v, want none when no started account can serve", got)
	}
	store.SetQuotaWeighting("even")
	if got := store.StaggerReserve(free(1), now); got != nil {
		t.Fatalf("reserve = %v, want none in even mode", got)
	}
}
