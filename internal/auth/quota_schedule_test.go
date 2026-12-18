package auth

import (
	"math"
	"slices"
	"testing"
	"time"
)

// A due list is ordered never-measured first, then oldest reading; a monthly
// exhausted account is left alone until its six-hour reread or its reset.
func TestQuotaDueOrderAndResetReads(t *testing.T) {
	store := newPickStore(t, "never", "old", "fresh", "monthly", "session")
	now := time.Now()
	store.UpdateQuota("old", &QuotaInfo{MonthlyPercent: 10, UpdatedAt: now.Add(-30 * time.Minute).Unix()})
	store.UpdateQuota("fresh", &QuotaInfo{MonthlyPercent: 10, UpdatedAt: now.Add(-time.Minute).Unix()})
	store.UpdateQuota("monthly", &QuotaInfo{
		MonthlyLimit: 100, MonthlyUsed: 100, MonthlyPercent: 100,
		MonthlyResetsAt: now.Add(2 * time.Hour).Unix(),
		UpdatedAt:       now.Add(-time.Hour).Unix(),
	})
	// The session window ended a minute ago; the reading is older than that.
	store.UpdateQuota("session", &QuotaInfo{
		SessionLimit: 100, SessionUsed: 100, SessionPercent: 100,
		SessionResetsAt: now.Add(-time.Minute).Unix(),
		MonthlyPercent:  10,
		UpdatedAt:       now.Add(-2 * time.Minute).Unix(),
	})

	if due, want := store.QuotaDue(now, 10*time.Minute, 0), []string{"never", "old", "session"}; !slices.Equal(due, want) {
		t.Fatalf("due = %v, want %v (the monthly-exhausted account waits for its six-hour reread)", due, want)
	}

	// Its reset has passed, and the reading predates it: due at once.
	due := store.QuotaDue(now.Add(2*time.Hour+time.Minute), 10*time.Minute, 0)
	if !slices.Contains(due, "monthly") {
		t.Fatalf("due = %v, want the monthly account after its reset passed", due)
	}
}

// A reading taken during a burst misses the use Quick posts late, so the
// account is read once more after quotaSettle, and only once.
func TestQuotaDueReadsAgainOnceTheBurstSettles(t *testing.T) {
	store := newPickStore(t, "busy")
	now := time.Now()
	store.NoteQuotaActivity("busy")
	store.UpdateQuota("busy", &QuotaInfo{MonthlyPercent: 10, UpdatedAt: now.Unix()})
	if due := store.QuotaDue(now.Add(5*time.Minute), time.Hour, 0); len(due) != 0 {
		t.Fatalf("due = %v: the burst has not settled yet", due)
	}
	settled := now.Add(quotaSettle + time.Second)
	if due := store.QuotaDue(settled, time.Hour, 0); !slices.Equal(due, []string{"busy"}) {
		t.Fatalf("due = %v, want the account read once its late use is posted", due)
	}
	store.UpdateQuota("busy", &QuotaInfo{MonthlyPercent: 12, UpdatedAt: settled.Unix()})
	if due := store.QuotaDue(settled.Add(time.Minute), time.Hour, 0); len(due) != 0 {
		t.Fatalf("due = %v: the settled reading is taken, nothing more to wait for", due)
	}
}

// An exhausted monthly account is read at most every six hours while the
// reset is in the future, even when it is far past the refresh interval.
func TestQuotaDueMonthlyExhaustedReread(t *testing.T) {
	store := newPickStore(t, "a")
	now := time.Now()
	q := &QuotaInfo{
		MonthlyLimit: 100, MonthlyUsed: 100, MonthlyPercent: 100,
		MonthlyResetsAt: now.Add(48 * time.Hour).Unix(),
		UpdatedAt:       now.Add(-time.Hour).Unix(),
	}
	store.UpdateQuota("a", q)
	if due := store.QuotaDue(now, 10*time.Minute, 100); len(due) != 0 {
		t.Fatalf("due = %v, want none an hour into a six-hour reread window", due)
	}
	q.UpdatedAt = now.Add(-monthlyReread - time.Minute).Unix()
	store.UpdateQuota("a", q)
	if due := store.QuotaDue(now, 10*time.Minute, 100); !slices.Equal(due, []string{"a"}) {
		t.Fatalf("due = %v, want the account after monthlyReread", due)
	}
}

// A session window that has just reset is read at once, not on the periodic
// timer; a reset still in the future waits for the refresh interval.
func TestQuotaDueReadsSessionAfterReset(t *testing.T) {
	store := newPickStore(t, "a")
	now := time.Now()
	store.UpdateQuota("a", &QuotaInfo{
		SessionLimit: 100, SessionUsed: 100, SessionPercent: 100,
		SessionResetsAt: now.Add(-30 * time.Second).Unix(),
		MonthlyPercent:  10,
		UpdatedAt:       now.Add(-2 * time.Minute).Unix(),
	})
	if due := store.QuotaDue(now, 10*time.Minute, 0); !slices.Equal(due, []string{"a"}) {
		t.Fatalf("due = %v, want the account right after its session reset", due)
	}

	store.UpdateQuota("a", &QuotaInfo{
		SessionLimit: 100, SessionUsed: 100, SessionPercent: 100,
		SessionResetsAt: now.Add(time.Hour).Unix(),
		MonthlyPercent:  10,
		UpdatedAt:       now.Add(-2 * time.Minute).Unix(),
	})
	if due := store.QuotaDue(now, 10*time.Minute, 0); len(due) != 0 {
		t.Fatalf("due = %v, want none before the reset when the reading is fresh", due)
	}
}

// A window whose reset time has passed counts as unused in the selection
// weight until the next reading; a cooldown still keeps its own expiry.
func TestWeightCountsResetWindowsUnused(t *testing.T) {
	store := newPickStore(t, "a")
	now := time.Now()
	store.UpdateQuota("a", &QuotaInfo{
		SessionLimit: 100, SessionUsed: 100, SessionPercent: 100,
		SessionResetsAt: now.Add(time.Hour).Unix(),
		MonthlyLimit:    100, MonthlyUsed: 50, MonthlyPercent: 50,
		UpdatedAt: now.Unix(),
	})
	if got := store.weightLocked("a", now); got != minPickWeight {
		t.Fatalf("weight with a spent session window = %v, want the drawable floor %v", got, minPickWeight)
	}

	store.UpdateQuota("a", &QuotaInfo{
		SessionLimit: 100, SessionUsed: 100, SessionPercent: 100,
		SessionResetsAt: now.Add(-time.Minute).Unix(),
		MonthlyLimit:    100, MonthlyUsed: 50, MonthlyPercent: 50,
		UpdatedAt: now.Unix(),
	})
	if got := store.weightLocked("a", now); math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("weight after the session reset = %v, want 0.5", got)
	}

	store.UpdateQuota("a", &QuotaInfo{
		SessionPercent: 0,
		MonthlyLimit:   100, MonthlyUsed: 100, MonthlyPercent: 100,
		MonthlyResetsAt: now.Add(-time.Minute).Unix(),
		UpdatedAt:       now.Unix(),
	})
	if got := store.weightLocked("a", now); got != 1 {
		t.Fatalf("weight after the monthly reset = %v, want 1", got)
	}
}

// The admin status carries how long ago the quota reading was taken.
func TestStatusReportsQuotaAge(t *testing.T) {
	store := newPickStore(t, "a")
	store.UpdateQuota("a", &QuotaInfo{MonthlyPercent: 1, UpdatedAt: time.Now().Add(-5 * time.Minute).Unix()})
	st := store.Statuses()[0]
	if st.QuotaAgeSec < 290 || st.QuotaAgeSec > 320 {
		t.Fatalf("quota_age_sec = %d, want about 300", st.QuotaAgeSec)
	}
}
