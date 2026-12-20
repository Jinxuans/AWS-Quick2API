package auth

import "time"

// Capacity estimates how long the pool's monthly quota lasts: the units the
// readings say are left, the burn the gateway has observed since it started,
// and the next monthly reset that returns quota.
type Capacity struct {
	MonthlyUnitsLeft       int64    `json:"monthly_units_left"`
	BurnPerHour            float64  `json:"burn_per_hour"`
	BurnWindowHours        float64  `json:"burn_window_hours"`
	RunwayHours            *float64 `json:"runway_hours"`
	NextResetAt            int64    `json:"next_reset_at,omitempty"`
	NextResetUnits         int64    `json:"next_reset_units"`
	AccountsWithoutReading int      `json:"accounts_without_reading"`
}

const (
	// capacityWindow is how far back the burn is kept.
	capacityWindow = 6 * time.Hour
	// capacityMinWindow is the history needed before a burn rate is reported.
	capacityMinWindow = time.Hour
)

type burnBucket struct {
	hour  int64 // unix seconds of the hour's start
	units int64
}

// capacityTracker keeps the monthly-quota increases seen by this process, in
// hourly buckets over a rolling window. It is in memory only.
type capacityTracker struct {
	// since is when the first increase was recorded; a burn rate needs at
	// least capacityMinWindow of it.
	since   time.Time
	buckets []burnBucket
}

func (t *capacityTracker) record(now time.Time, units int64) {
	if units <= 0 {
		return
	}
	if t.since.IsZero() {
		t.since = now
	}
	hour := now.Truncate(time.Hour).Unix()
	if n := len(t.buckets); n > 0 && t.buckets[n-1].hour == hour {
		t.buckets[n-1].units += units
	} else {
		t.buckets = append(t.buckets, burnBucket{hour: hour, units: units})
	}
	cutoff := now.Add(-capacityWindow).Unix()
	drop := 0
	for drop < len(t.buckets) && t.buckets[drop].hour+3600 <= cutoff {
		drop++
	}
	if drop > 0 {
		t.buckets = t.buckets[drop:]
	}
}

// burn reports the units in the rolling window and how much history exists.
func (t *capacityTracker) burn(now time.Time) (units int64, window time.Duration) {
	if t.since.IsZero() {
		return 0, 0
	}
	window = now.Sub(t.since)
	if window > capacityWindow {
		window = capacityWindow
	}
	if window < 0 {
		window = 0
	}
	cutoff := now.Add(-capacityWindow).Unix()
	for _, b := range t.buckets {
		if b.hour+3600 <= cutoff {
			continue
		}
		units += b.units
	}
	return units, window
}

// monthlyBurnDelta is one account's monthly consumption between two readings
// of the same window. A decrease or a different reset time is a new window,
// not negative burn.
func monthlyBurnDelta(prev, next *QuotaInfo) int64 {
	if prev == nil || next == nil || prev.MonthlyResetsAt != next.MonthlyResetsAt {
		return 0
	}
	if next.MonthlyUsed <= prev.MonthlyUsed {
		return 0
	}
	return int64(next.MonthlyUsed - prev.MonthlyUsed)
}

// TrialsEnding describes the usable accounts whose free trial ends within
// the window: how many, the earliest end, and the monthly units left on them,
// which are lost unless used before then.
type TrialsEnding struct {
	Accounts  int   `json:"accounts"`
	FirstEnds int64 `json:"first_ends,omitempty"`
	UnitsLeft int64 `json:"units_left"`
}

// TrialsEndingWithin reports the accounts whose trial ends in (now, now+window].
func (s *Store) TrialsEndingWithin(now time.Time, window time.Duration) TrialsEnding {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out TrialsEnding
	from, until := now.Unix(), now.Add(window).Unix()
	for _, a := range s.accounts {
		if !a.usable() {
			continue
		}
		rt := s.runtime[a.ID]
		if rt == nil || rt.quota == nil || !rt.quota.trialEndsBy(until) || rt.quota.trialEndsBy(from) {
			continue
		}
		out.Accounts++
		if ends := rt.quota.TrialExpiresAt; out.FirstEnds == 0 || ends < out.FirstEnds {
			out.FirstEnds = ends
		}
		if left := int64(rt.quota.MonthlyLimit) - int64(rt.quota.MonthlyUsed); left > 0 && !monthlyExhausted(rt.quota) {
			out.UnitsLeft += left
		}
	}
	return out
}

// Capacity reports the pool's monthly runway as of now.
func (s *Store) Capacity(now time.Time) Capacity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.capacityLocked(now)
}

func monthlyExhausted(q *QuotaInfo) bool {
	if q == nil || q.MonthlySoft {
		return false
	}
	if q.MonthlyLimit <= 0 || !(q.MonthlyUsed >= q.MonthlyLimit || q.MonthlyPercent >= 100) {
		return false
	}
	return !overageHasRoom(q)
}

// overageHasRoom reports a separate overage_monthly window with room left.
func overageHasRoom(q *QuotaInfo) bool {
	return q != nil && q.OverageLimit > 0 &&
		q.OverageUsed < q.OverageLimit && q.OveragePercent < 100
}

func (s *Store) capacityLocked(now time.Time) Capacity {
	out := Capacity{}
	exhausted := func(rt *accountRuntime) bool {
		return rt != nil && rt.quota != nil &&
			(monthlyExhausted(rt.quota) ||
				(now.Before(rt.cooldownUntil) && rt.cooldownKind == CooldownMonthlyQuota))
	}
	// An account whose trial has ended keeps no quota, and one whose trial
	// ends before its monthly reset gets nothing back from the reset.
	restores := func(rt *accountRuntime) bool {
		return exhausted(rt) && !rt.quota.trialEndsBy(rt.quota.MonthlyResetsAt)
	}
	for _, a := range s.accounts {
		if !a.usable() {
			continue
		}
		rt := s.runtime[a.ID]
		if rt == nil || rt.quota == nil {
			out.AccountsWithoutReading++
			continue
		}
		if rt.quota.trialEndsBy(now.Unix()) {
			continue
		}
		if !exhausted(rt) {
			if left := int64(rt.quota.MonthlyLimit) - int64(rt.quota.MonthlyUsed); left > 0 {
				out.MonthlyUnitsLeft += left
			} else if !rt.quota.MonthlySoft && overageHasRoom(rt.quota) {
				if left := int64(rt.quota.OverageLimit) - int64(rt.quota.OverageUsed); left > 0 {
					out.MonthlyUnitsLeft += left
				}
			}
		}
		if restores(rt) && rt.quota.MonthlyResetsAt > now.Unix() {
			at := rt.quota.MonthlyResetsAt
			if out.NextResetAt == 0 || at < out.NextResetAt {
				out.NextResetAt = at
			}
		}
	}
	if out.NextResetAt > 0 {
		// "The same hour" is the clock hour the earliest reset falls in.
		hourStart := out.NextResetAt - out.NextResetAt%3600
		for _, a := range s.accounts {
			if !a.usable() {
				continue
			}
			rt := s.runtime[a.ID]
			if !restores(rt) {
				continue
			}
			at := rt.quota.MonthlyResetsAt
			if at >= hourStart && at < hourStart+3600 {
				out.NextResetUnits += int64(rt.quota.MonthlyLimit)
			}
		}
	}
	units, window := s.capacity.burn(now)
	out.BurnWindowHours = window.Hours()
	if window >= capacityMinWindow && units > 0 {
		out.BurnPerHour = float64(units) / window.Hours()
		runway := float64(out.MonthlyUnitsLeft) / out.BurnPerHour
		out.RunwayHours = &runway
	}
	return out
}
