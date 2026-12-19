package auth

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func priorityMarkProven(store *Store, id string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if rt := store.runtime[id]; rt != nil {
		rt.firstUsedAt = 1
		rt.usageTracked = true
	}
}

func priorityMarkFresh(store *Store, id string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if rt := store.runtime[id]; rt != nil {
		rt.firstUsedAt = 0
		rt.usageTracked = true
	}
}

// priorityQuota gives an account a fresh quota reading with the requested
// monthly and session units left (limit 600/100).
func priorityQuota(store *Store, id string, monthlyLeft, sessionLeft int, updated time.Time) {
	monthlyUsed := max(600-monthlyLeft, 0)
	sessionUsed := max(100-sessionLeft, 0)
	store.UpdateQuota(id, &QuotaInfo{
		MonthlyLimit:    600,
		MonthlyUsed:     monthlyUsed,
		MonthlyPercent:  monthlyUsed * 100 / 600,
		MonthlyResetsAt: time.Now().Add(24 * time.Hour).Unix(),
		SessionLimit:    100,
		SessionUsed:     sessionUsed,
		SessionPercent:  sessionUsed,
		SessionResetsAt: time.Now().Add(time.Hour).Unix(),
		UpdatedAt:       updated.Unix(),
	})
}

// prioritySeedCapacity seeds two hourly burn buckets in the last two hours,
// so Capacity reports burnPerHour over a two-hour window.
func prioritySeedCapacity(store *Store, burnPerHour int) {
	now := time.Now()
	h := now.Add(-2 * time.Hour).Truncate(time.Hour)
	store.mu.Lock()
	store.capacity.since = now.Add(-2 * time.Hour)
	store.capacity.buckets = []burnBucket{
		{hour: h.Unix(), units: int64(burnPerHour)},
		{hour: h.Add(time.Hour).Unix(), units: int64(burnPerHour)},
	}
	store.mu.Unlock()
}

func priorityLoad(free, capacity int) LoadFunc {
	return func(string) (int, int) { return free, capacity }
}

func priorityDraw(t *testing.T, store *Store, opts PickOptions, n int) []PickResult {
	t.Helper()
	out := make([]PickResult, 0, n)
	for range n {
		res, err := store.PickAccountPolicy(context.Background(), opts)
		if err != nil {
			t.Fatalf("pick %d: %v", len(out), err)
		}
		out = append(out, res)
	}
	return out
}

// off keeps the historical draw, and observe changes nothing about which
// account is picked: same candidates, same weights, same random sequence.
func TestPriorityOffAndObserveKeepHistoricalDraw(t *testing.T) {
	build := func() *Store {
		store := newPickStore(t, "drain", "proven", "fresh", "unknown")
		priorityMarkProven(store, "drain")
		priorityMarkProven(store, "proven")
		priorityMarkFresh(store, "fresh")
		now := time.Now()
		priorityQuota(store, "drain", 100, 50, now)
		priorityQuota(store, "proven", 500, 90, now)
		priorityQuota(store, "fresh", 500, 90, now)
		priorityQuota(store, "unknown", 500, 90, now)
		prioritySeedCapacity(store, 100)
		return store
	}
	off := build()
	observe := build()
	off.SetAccountPriority(PrioritySettings{Mode: PriorityOff, ReserveFresh: true, DrainSimple: true,
		MinRunwaySec: 1800, MinFreeConnections: 1, DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10,
		HysteresisSec: 60})
	observe.SetAccountPriority(PrioritySettings{Mode: PriorityObserve, ReserveFresh: true, DrainSimple: true,
		MinRunwaySec: 1800, MinFreeConnections: 1, DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10,
		HysteresisSec: 60})
	load := priorityLoad(5, 5)
	offPicks := priorityDraw(t, off, PickOptions{Load: load}, 200)
	observePicks := priorityDraw(t, observe, PickOptions{Load: load}, 200)
	seen := map[string]bool{}
	for i := range offPicks {
		seen[offPicks[i].Account.ID] = true
		if offPicks[i].Account.ID != observePicks[i].Account.ID {
			t.Fatalf("pick %d differs: off=%s observe=%s", i, offPicks[i].Account.ID, observePicks[i].Account.ID)
		}
		if observePicks[i].Mode != PriorityObserve || observePicks[i].Tier == "" {
			t.Fatalf("observe pick %d lacks observation: %+v", i, observePicks[i])
		}
	}
	if len(seen) < 3 {
		t.Fatalf("off draw should still include the historical pool, saw %v", seen)
	}
}

// soft + reserve holds fresh accounts back while stock has enough free
// connections and runway, opens them under capacity pressure, keeps them open
// for the hysteresis window, and closes them again when it expires.
func TestPriorityReserveFreshCapacityAndHysteresis(t *testing.T) {
	store := newPickStore(t, "proven", "fresh")
	priorityMarkProven(store, "proven")
	priorityMarkFresh(store, "fresh")
	now := time.Now()
	priorityQuota(store, "proven", 500, 90, now)
	priorityQuota(store, "fresh", 500, 90, now)
	prioritySeedCapacity(store, 100)
	settings := PrioritySettings{
		Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 60,
	}
	store.SetAccountPriority(settings)

	plenty := priorityLoad(5, 5)
	main := PickOptions{Load: plenty, CommitHysteresis: true}
	picks := priorityDraw(t, store, main, 100)
	for _, res := range picks {
		if res.Account.ID == "fresh" || res.Tier != PriorityTierProven || !res.FreshReserveBlocked || res.FreshReserveTriggered {
			t.Fatalf("adequate stock must hold fresh back: %+v", res)
		}
	}

	// Free connections exhausted on stock: fresh opens and gets selected.
	busy := func(id string) (int, int) {
		if id == "proven" {
			return 0, 5
		}
		return 5, 5
	}
	picks = priorityDraw(t, store, PickOptions{Load: busy, CommitHysteresis: true}, 100)
	freshSeen := false
	for _, res := range picks {
		if !res.FreshReserveTriggered {
			t.Fatalf("busy stock must open fresh: %+v", res)
		}
		if res.Account.ID == "fresh" {
			freshSeen = true
		}
	}
	if !freshSeen {
		t.Fatal("fresh account was never drawn after capacity opened it")
	}

	// Capacity recovered, but hysteresis keeps fresh open for the window.
	picks = priorityDraw(t, store, main, 50)
	for _, res := range picks {
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackHysteresisFresh {
			t.Fatalf("hysteresis must keep fresh open: %+v", res)
		}
	}

	// Once the hold expires, adequate stock blocks fresh again.
	store.priorityMu.Lock()
	store.freshOpenUntil = time.Now().Add(-time.Second)
	store.priorityMu.Unlock()
	picks = priorityDraw(t, store, main, 50)
	for _, res := range picks {
		if res.Account.ID == "fresh" || !res.FreshReserveBlocked {
			t.Fatalf("expired hysteresis must block fresh again: %+v", res)
		}
	}

	// Hysteresis 0 never holds fresh open after pressure recovers.
	settings.HysteresisSec = 0
	store.SetAccountPriority(settings)
	_ = priorityDraw(t, store, PickOptions{Load: busy, CommitHysteresis: true}, 1)
	res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: plenty, CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID == "fresh" || !res.FreshReserveBlocked || res.FreshReserveTriggered {
		t.Fatalf("hysteresis 0 must not hold fresh open: %+v", res)
	}
}

// Low or unknown runway and unknown connection load fall back to allowing
// fresh accounts; with stock empty fresh is the floor that prevents a false
// pool exhaustion.
func TestPriorityReserveFreshPressureTriggers(t *testing.T) {
	base := func(ids ...string) *Store {
		store := newPickStore(t, ids...)
		for _, id := range ids {
			priorityMarkProven(store, id)
			priorityQuota(store, id, 500, 90, time.Now())
		}
		priorityMarkFresh(store, "fresh")
		priorityQuota(store, "fresh", 500, 90, time.Now())
		return store
	}

	t.Run("low runway", func(t *testing.T) {
		store := base("proven", "fresh")
		prioritySeedCapacity(store, 5000)
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayFresh {
			t.Fatalf("low runway must open fresh: %+v", res)
		}
	})

	t.Run("unknown runway", func(t *testing.T) {
		store := base("proven", "fresh")
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayUnknown {
			t.Fatalf("unknown runway must conservatively open fresh: %+v", res)
		}
	})

	t.Run("unknown connection load", func(t *testing.T) {
		store := base("proven", "fresh")
		prioritySeedCapacity(store, 100)
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinFreeConnections: 1,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackCapacityUnknown {
			t.Fatalf("unknown load must conservatively open fresh: %+v", res)
		}
	})

	t.Run("no stock falls back to fresh", func(t *testing.T) {
		store := newPickStore(t, "fresh")
		priorityMarkFresh(store, "fresh")
		priorityQuota(store, "fresh", 500, 90, time.Now())
		prioritySeedCapacity(store, 100)
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatalf("fresh must not cause a false exhaustion: %v", err)
		}
		if res.Account.ID != "fresh" || res.Tier != PriorityTierFresh || res.Fallback != PriorityFallbackNoStockFresh {
			t.Fatalf("res = %+v, want fresh fallback", res)
		}
	})
}

// Simple one-shot requests prefer the low-balance drain pool; ordinary
// requests avoid it when another candidate exists and fall back to it rather
// than reporting a false pool exhaustion when nothing else is available.
func TestPriorityDrainPoolSelectionAndFallback(t *testing.T) {
	store := newPickStore(t, "drain-a", "drain-b", "normal")
	now := time.Now()
	for _, id := range []string{"drain-a", "drain-b", "normal"} {
		priorityMarkProven(store, id)
	}
	priorityQuota(store, "drain-a", 100, 50, now)
	priorityQuota(store, "drain-b", 120, 80, now)
	priorityQuota(store, "normal", 500, 90, now)
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, DrainSimple: true,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
	load := priorityLoad(5, 5)

	simple := priorityDraw(t, store, PickOptions{Simple: true, Load: load}, 200)
	seenDrain := map[string]bool{}
	for _, res := range simple {
		if res.Tier != PriorityTierDrain || res.Account.ID == "normal" || res.Fallback != PriorityFallbackDrain || !res.DrainSelected {
			t.Fatalf("simple request must use drain pool: %+v", res)
		}
		seenDrain[res.Account.ID] = true
	}
	if !seenDrain["drain-a"] || !seenDrain["drain-b"] {
		t.Fatalf("drain pool must stay weighted random across accounts, saw %v", seenDrain)
	}

	ordinary := priorityDraw(t, store, PickOptions{Simple: false, Load: load}, 200)
	for _, res := range ordinary {
		if res.Account.ID == "drain-a" || res.Account.ID == "drain-b" || res.Tier != PriorityTierProven || res.DrainSelected {
			t.Fatalf("ordinary request must not pick a drain account: %+v", res)
		}
	}

	// Only drain accounts exist: ordinary requests fall back instead of a
	// false exhaustion.
	only := newPickStore(t, "drain")
	priorityMarkProven(only, "drain")
	priorityQuota(only, "drain", 100, 50, now)
	only.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, DrainSimple: true,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
	res, err := only.PickAccountPolicy(context.Background(), PickOptions{Simple: false, Load: load})
	if err != nil {
		t.Fatalf("only-drain pool must fall back, not fail: %v", err)
	}
	if res.Account.ID != "drain" || res.Fallback != PriorityFallbackDrainFallback || !res.DrainSelected {
		t.Fatalf("fallback res = %+v", res)
	}
}

// Any uncertain, unsafe or unhealthy account stays out of the drain pool.
func TestPriorityDrainEligibilitySafety(t *testing.T) {
	now := time.Now()
	settings := PrioritySettings{Mode: PrioritySoft, DrainSimple: true,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0}

	quotaCases := []struct {
		name  string
		setup func(store *Store, id string)
	}{
		{"monthly left below margin", func(s *Store, id string) { priorityQuota(s, id, 5, 50, now) }},
		{"session left below margin", func(s *Store, id string) { priorityQuota(s, id, 100, 5, now) }},
		{"monthly left above drain ceiling", func(s *Store, id string) { priorityQuota(s, id, 200, 50, now) }},
		{"stale reading", func(s *Store, id string) { priorityQuota(s, id, 100, 50, now.Add(-16*time.Minute)) }},
		{"missing reading", func(s *Store, id string) {}},
		{"limits unknown", func(s *Store, id string) {
			s.UpdateQuota(id, &QuotaInfo{MonthlyPercent: 10, SessionPercent: 10, UpdatedAt: now.Unix()})
		}},
		{"reset crossed", func(s *Store, id string) {
			s.UpdateQuota(id, &QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 500, MonthlyPercent: 83,
				MonthlyResetsAt: now.Add(-5 * time.Minute).Unix(),
				SessionLimit:    100, SessionUsed: 50, SessionPercent: 50,
				SessionResetsAt: now.Add(time.Hour).Unix(),
				UpdatedAt:       now.Add(-10 * time.Minute).Unix(),
			})
		}},
		{"trial expired", func(s *Store, id string) {
			s.UpdateQuota(id, &QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 500, MonthlyPercent: 83,
				MonthlyResetsAt: now.Add(24 * time.Hour).Unix(),
				SessionLimit:    100, SessionUsed: 50, SessionPercent: 50,
				SessionResetsAt: now.Add(time.Hour).Unix(),
				TrialExpiresAt:  now.Add(-time.Minute).Unix(),
				UpdatedAt:       now.Unix(),
			})
		}},
		{"trial status expired", func(s *Store, id string) {
			s.UpdateQuota(id, &QuotaInfo{
				MonthlyLimit: 600, MonthlyUsed: 500, MonthlyPercent: 83,
				MonthlyResetsAt: now.Add(24 * time.Hour).Unix(),
				SessionLimit:    100, SessionUsed: 50, SessionPercent: 50,
				SessionResetsAt: now.Add(time.Hour).Unix(),
				TrialStatus:     "EXPIRED",
				UpdatedAt:       now.Unix(),
			})
		}},
	}
	for _, tc := range quotaCases {
		t.Run(tc.name, func(t *testing.T) {
			store := newPickStore(t, "candidate", "normal")
			priorityMarkProven(store, "candidate")
			priorityMarkProven(store, "normal")
			priorityQuota(store, "normal", 500, 90, now)
			tc.setup(store, "candidate")
			store.SetAccountPriority(settings)
			if tier := store.AccountPriorityTier("candidate"); tier == PriorityTierDrain {
				t.Fatalf("candidate classified as drain under %s", tc.name)
			}
			res, err := store.PickAccountPolicy(context.Background(), PickOptions{Simple: true, Load: priorityLoad(5, 5)})
			if err != nil {
				t.Fatal(err)
			}
			if res.Account.ID != "normal" {
				t.Fatalf("pick = %s (%+v), want normal", res.Account.ID, res)
			}
		})
	}

	// Boundary values: both left exactly at the safety margin qualify.
	store := newPickStore(t, "candidate")
	priorityMarkProven(store, "candidate")
	priorityQuota(store, "candidate", 150, 10, now)
	store.SetAccountPriority(settings)
	if tier := store.AccountPriorityTier("candidate"); tier != PriorityTierDrain {
		t.Fatalf("boundary candidate tier = %s, want drain", tier)
	}

	t.Run("suspended, disabled and cooling are not selected", func(t *testing.T) {
		for _, broken := range []string{"suspended", "disabled", "cooling"} {
			t.Run(broken, func(t *testing.T) {
				store := newPickStore(t, "candidate", "normal")
				priorityMarkProven(store, "candidate")
				priorityMarkProven(store, "normal")
				priorityQuota(store, "candidate", 100, 50, now)
				priorityQuota(store, "normal", 500, 90, now)
				store.SetAccountPriority(settings)
				switch broken {
				case "suspended":
					store.mu.Lock()
					for _, a := range store.accounts {
						if a.ID == "candidate" {
							a.AuthState = AuthSuspended
						}
					}
					store.mu.Unlock()
				case "disabled":
					if _, _, err := store.SetAccountDisabled("candidate", true); err != nil {
						t.Fatal(err)
					}
				case "cooling":
					store.MarkCooldown("candidate", time.Hour, "usage_blocked")
				}
				if tier := store.AccountPriorityTier("candidate"); tier == PriorityTierDrain {
					t.Fatalf("%s candidate still classified drain", broken)
				}
				res, err := store.PickAccountPolicy(context.Background(), PickOptions{Simple: true, Load: priorityLoad(5, 5)})
				if err != nil {
					t.Fatal(err)
				}
				if res.Account.ID != "normal" {
					t.Fatalf("%s candidate selected: %+v", broken, res)
				}
			})
		}
	})
}

// Old accounts without lifecycle tracking are unknown (ordinary candidates,
// never fresh); newly imported accounts are tracked fresh; FirstUsedAt is
// written once and survives a restart without appearing in status/export.
func TestPriorityLifecycleTracking(t *testing.T) {
	store := newPickStore(t, "old", "fresh")
	priorityMarkFresh(store, "fresh")
	priorityQuota(store, "old", 500, 90, time.Now())
	priorityQuota(store, "fresh", 500, 90, time.Now())
	prioritySeedCapacity(store, 100)
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})

	res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID != "old" || res.Tier != PriorityTierUnknown || !res.FreshReserveBlocked {
		t.Fatalf("unknown stock must be ordinary and hold fresh back: %+v", res)
	}
	if tier := store.AccountPriorityTier("fresh"); tier != PriorityTierFresh {
		t.Fatalf("fresh tier = %s", tier)
	}

	if !store.NoteFirstUse("fresh") {
		t.Fatal("first use was not recorded")
	}
	store.mu.RLock()
	first := store.runtime["fresh"].firstUsedAt
	store.mu.RUnlock()
	if first <= 0 {
		t.Fatal("FirstUsedAt was not set")
	}
	if store.NoteFirstUse("fresh") {
		t.Fatal("second use must not report a new first use")
	}
	store.mu.RLock()
	again := store.runtime["fresh"].firstUsedAt
	store.mu.RUnlock()
	if again != first {
		t.Fatalf("FirstUsedAt changed on a later use: %d -> %d", first, again)
	}

	if _, err := store.FlushState(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(store.dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	reopened.mu.RLock()
	restored := reopened.runtime["fresh"]
	gotFirst, gotTracked := restored.firstUsedAt, restored.usageTracked
	reopened.mu.RUnlock()
	if gotFirst != first || !gotTracked {
		t.Fatalf("restored first_used_at=%d tracked=%v, want %d true", gotFirst, gotTracked, first)
	}
	for _, a := range reopened.AccountsSnapshot() {
		raw, _ := json.Marshal(a)
		if strings.Contains(string(raw), "first_used_at") || strings.Contains(string(raw), "usage_tracked") {
			t.Fatalf("account snapshot leaks hidden lifecycle state: %s", raw)
		}
	}
	for _, st := range reopened.Statuses() {
		raw, _ := json.Marshal(st)
		if strings.Contains(string(raw), "first_used_at") || strings.Contains(string(raw), "usage_tracked") {
			t.Fatalf("account status leaks hidden lifecycle state: %s", raw)
		}
	}

	// A newly imported account is marked tracked fresh; updating an existing
	// older account preserves its missing marker (still unknown).
	dir := t.TempDir()
	added, _, err := UpsertAccounts(dir, []Account{{ID: "new", TenantURL: testTenant, AccessToken: "t", AccessTokenExpiry: 2000000000}})
	if err != nil || len(added) != 1 {
		t.Fatalf("upsert new: %v, %v", added, err)
	}
	freshStore, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if tier := freshStore.AccountPriorityTier("new"); tier != PriorityTierFresh {
		t.Fatalf("new imported account tier = %s, want fresh", tier)
	}

	// Re-importing an older account keeps its runtime state (unknown usage
	// stays unknown; it must not be relabelled fresh by an update).
	oldDir := t.TempDir()
	writeAccountFiles(t, oldDir, `{"accounts":[{"id":"old","tenant_url":"`+testTenant+
		`","access_token":"t1","access_token_expiry":2000000000}]}`)
	if _, updated, err := UpsertAccounts(oldDir, []Account{{ID: "old", TenantURL: testTenant, AccessToken: "t2", AccessTokenExpiry: 2000000000}}); err != nil || len(updated) != 1 {
		t.Fatalf("upsert update: %v, %v", updated, err)
	}
	oldStore, err := NewStore(oldDir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if tier := oldStore.AccountPriorityTier("old"); tier != PriorityTierUnknown {
		t.Fatalf("updated old account tier = %s, want unknown", tier)
	}
}

// off mode reproduces the historical draw exactly: quota-left weight times
// the load factor, failure decay and preload factor, drawn from the seeded
// deterministic random value. This is not a comparison against observe (which
// shares the same implementation), but against the formula's expected
// candidate boundaries.
func TestPriorityOffMatchesWeightedFormula(t *testing.T) {
	store := newPickStore(t, "a", "b", "c")
	now := time.Now()
	// a: 50% session and monthly left -> 0.25; load 0/5 -> 1/6.
	store.UpdateQuota("a", &QuotaInfo{MonthlyPercent: 50, SessionPercent: 50, UpdatedAt: now.Unix()})
	// b: unmeasured -> 0.5; one failure -> /2; load 5/5 -> 1.
	store.NoteFailure("b")
	// c: 80% monthly and 40% session left -> 0.32; one preload miss -> 0.64;
	// load 2/4 -> 3/5.
	store.SetPreloadHalfLife(time.Hour)
	store.NotePreload("c", false)
	store.UpdateQuota("c", &QuotaInfo{MonthlyPercent: 20, SessionPercent: 60, UpdatedAt: now.Unix()})
	load := func(id string) (int, int) {
		switch id {
		case "a":
			return 0, 5
		case "b":
			return 5, 5
		case "c":
			return 2, 4
		}
		return 0, 0
	}
	const (
		wa = 0.25 * (1.0 / 6.0)
		wb = 0.5 * 0.5
		wc = 0.32 * 0.64 * (3.0 / 5.0)
	)
	total := wa + wb + wc
	cases := []struct {
		draw float64
		want string
	}{
		{0.01, "a"},
		{(wa + wb/2) / total, "b"},
		{(wa + wb + wc/2) / total, "c"},
	}
	for _, tc := range cases {
		store.random = func() float64 { return tc.draw }
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: load})
		if err != nil {
			t.Fatal(err)
		}
		if res.Account.ID != tc.want || res.Fallback != PriorityFallbackOff {
			t.Fatalf("draw %.4f picked %s (%+v), want %s", tc.draw, res.Account.ID, res, tc.want)
		}
	}
}

// Observe reports what soft would do under pressure but never writes the
// global fresh-open hysteresis state.
func TestPriorityObserveDoesNotCommitHysteresis(t *testing.T) {
	store := newPickStore(t, "proven", "fresh")
	priorityMarkProven(store, "proven")
	priorityMarkFresh(store, "fresh")
	priorityQuota(store, "proven", 500, 90, time.Now())
	priorityQuota(store, "fresh", 500, 90, time.Now())
	prioritySeedCapacity(store, 100)
	store.SetAccountPriority(PrioritySettings{Mode: PriorityObserve, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 60})
	busy := func(id string) (int, int) {
		if id == "proven" {
			return 0, 5
		}
		return 5, 5
	}
	res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: busy, CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.FreshReserveTriggered || res.Mode != PriorityObserve {
		t.Fatalf("observe pressure not reported: %+v", res)
	}
	store.priorityMu.Lock()
	until := store.freshOpenUntil
	store.priorityMu.Unlock()
	if !until.IsZero() {
		t.Fatalf("observe wrote fresh hysteresis state: %v", until)
	}
}

// Only the main first-attempt selection may commit hysteresis: request-level
// Exclude and PickAccountExcluding (warm-spare draws) never do.
func TestPriorityHysteresisCommitRules(t *testing.T) {
	newStore := func() *Store {
		store := newPickStore(t, "proven", "fresh")
		priorityMarkProven(store, "proven")
		priorityMarkFresh(store, "fresh")
		priorityQuota(store, "proven", 500, 90, time.Now())
		priorityQuota(store, "fresh", 500, 90, time.Now())
		prioritySeedCapacity(store, 100)
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 60})
		return store
	}
	busy := func(id string) (int, int) {
		if id == "proven" {
			return 0, 5
		}
		return 5, 5
	}
	untilOf := func(store *Store) time.Time {
		store.priorityMu.Lock()
		defer store.priorityMu.Unlock()
		return store.freshOpenUntil
	}

	store := newStore()
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: busy, CommitHysteresis: false}); err != nil {
		t.Fatal(err)
	}
	if !untilOf(store).IsZero() {
		t.Fatal("CommitHysteresis=false wrote hysteresis")
	}

	// CommitHysteresis=false with an empty Exclude must not extend an
	// existing hold either.
	existing := time.Now().Add(10 * time.Second)
	store = newStore()
	store.priorityMu.Lock()
	store.freshOpenUntil = existing
	store.priorityMu.Unlock()
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(0, 5), CommitHysteresis: false}); err != nil {
		t.Fatal(err)
	}
	if got := untilOf(store); !got.Equal(existing) {
		t.Fatalf("CommitHysteresis=false changed hysteresis: %v -> %v", existing, got)
	}

	store = newStore()
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{Exclude: map[string]bool{"other": true}, Load: busy, CommitHysteresis: true}); err != nil {
		t.Fatal(err)
	}
	if !untilOf(store).IsZero() {
		t.Fatal("a request-level Exclude wrote hysteresis")
	}

	store = newStore()
	if _, err := store.PickAccountExcluding(context.Background(), nil, busy); err != nil {
		t.Fatal(err)
	}
	if !untilOf(store).IsZero() {
		t.Fatal("PickAccountExcluding (warm spare) wrote hysteresis")
	}

	store = newStore()
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: busy, CommitHysteresis: true}); err != nil {
		t.Fatal(err)
	}
	if !untilOf(store).After(time.Now()) {
		t.Fatal("main selection under pressure did not commit hysteresis")
	}

	// A commit from an older settings generation cannot write after the
	// configuration changed (for example soft switched off).
	store = newStore()
	_, oldGen := store.prioritySnapshot()
	store.SetAccountPriority(PrioritySettings{Mode: PriorityOff, ReserveFresh: true, MinRunwaySec: 1800,
		MinFreeConnections: 1, HysteresisSec: 60})
	store.setFreshHysteresis(time.Now(), oldGen)
	if !untilOf(store).IsZero() {
		t.Fatal("stale priority generation wrote hysteresis after config change")
	}
}

// Fresh reserve runway counts stock candidates only: a large fresh quota or
// a drain account's quota cannot mask a stock runway shortage. A trial ending
// soon or before the monthly reset also pressures the reserve open.
func TestPriorityReserveStockOnlyRunway(t *testing.T) {
	t.Run("fresh quota is not counted", func(t *testing.T) {
		store := newPickStore(t, "proven", "fresh")
		priorityMarkProven(store, "proven")
		priorityMarkFresh(store, "fresh")
		priorityQuota(store, "proven", 100, 90, time.Now())
		priorityQuota(store, "fresh", 600, 90, time.Now())
		prioritySeedCapacity(store, 300) // stock runway 100/300h = 1200s < 1800s
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 0,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayFresh {
			t.Fatalf("fresh quota masked stock runway: %+v", res)
		}
	})

	t.Run("drain quota is not counted", func(t *testing.T) {
		store := newPickStore(t, "normal", "drain", "fresh")
		now := time.Now()
		for _, id := range []string{"normal", "drain"} {
			priorityMarkProven(store, id)
		}
		priorityMarkFresh(store, "fresh")
		priorityQuota(store, "normal", 200, 90, now) // not drain (above 150)
		priorityQuota(store, "drain", 100, 50, now)
		priorityQuota(store, "fresh", 600, 90, now)
		prioritySeedCapacity(store, 500) // stock-only 200/500h = 1440s < 1800s; with drain 2160s
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, DrainSimple: true,
			MinRunwaySec: 1800, MinFreeConnections: 0, DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayFresh {
			t.Fatalf("drain quota masked stock runway: %+v", res)
		}
	})

	t.Run("percent mismatch uses more exhausted side", func(t *testing.T) {
		store := newPickStore(t, "proven", "fresh")
		priorityMarkProven(store, "proven")
		priorityMarkFresh(store, "fresh")
		now := time.Now()
		// used=0/limit=600 says 600 left, but percent=90 says only 60.
		store.UpdateQuota("proven", &QuotaInfo{
			MonthlyLimit: 600, MonthlyUsed: 0, MonthlyPercent: 90,
			MonthlyResetsAt: now.Add(24 * time.Hour).Unix(),
			SessionLimit:    100, SessionUsed: 10, SessionPercent: 10,
			UpdatedAt: now.Unix(),
		})
		priorityQuota(store, "fresh", 600, 90, now)
		prioritySeedCapacity(store, 200) // 60/200h = 1080s < 1800s; limit-used would be 3h
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 0,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayFresh {
			t.Fatalf("percent mismatch runway = %+v, want runway_fresh", res)
		}
	})

	t.Run("stale or reset-crossed stock reading is unknown", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			updated time.Time
			resetAt int64
		}{
			{"stale", time.Now().Add(-16 * time.Minute), time.Now().Add(24 * time.Hour).Unix()},
			{"reset crossed", time.Now().Add(-10 * time.Minute), time.Now().Add(-5 * time.Minute).Unix()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newPickStore(t, "proven", "fresh")
				priorityMarkProven(store, "proven")
				priorityMarkFresh(store, "fresh")
				now := time.Now()
				store.UpdateQuota("proven", &QuotaInfo{
					MonthlyLimit: 600, MonthlyUsed: 100, MonthlyPercent: 16,
					MonthlyResetsAt: tc.resetAt,
					SessionLimit:    100, SessionUsed: 10, SessionPercent: 10,
					UpdatedAt: tc.updated.Unix(),
				})
				priorityQuota(store, "fresh", 600, 90, now)
				prioritySeedCapacity(store, 100)
				store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 0,
					DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
				res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
				if err != nil {
					t.Fatal(err)
				}
				if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackRunwayUnknown {
					t.Fatalf("%s runway = %+v, want runway_unknown_fresh", tc.name, res)
				}
			})
		}
	})

	t.Run("trial ending soon triggers fresh", func(t *testing.T) {
		store := newPickStore(t, "proven", "fresh")
		priorityMarkProven(store, "proven")
		priorityMarkFresh(store, "fresh")
		now := time.Now()
		store.UpdateQuota("proven", &QuotaInfo{
			MonthlyLimit: 600, MonthlyUsed: 100, MonthlyPercent: 16,
			MonthlyResetsAt: now.Add(24 * time.Hour).Unix(),
			SessionLimit:    100, SessionUsed: 10, SessionPercent: 10,
			TrialExpiresAt: now.Add(600 * time.Second).Unix(),
			UpdatedAt:      now.Unix(),
		})
		priorityQuota(store, "fresh", 600, 90, now)
		prioritySeedCapacity(store, 100)
		store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 0,
			DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.FreshReserveTriggered || res.Fallback != PriorityFallbackTrialFresh {
			t.Fatalf("trial ending did not trigger fresh: %+v", res)
		}
	})
}

// With drain_min_remaining_units=0 the drain pool still rejects exhausted or
// percent-100 readings, and percent/used disagreement uses the more exhausted
// side; positive boundaries keep working.
func TestPriorityDrainMinZeroAndPercent(t *testing.T) {
	now := time.Now()
	settings := PrioritySettings{Mode: PrioritySoft, DrainSimple: true,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 0, HysteresisSec: 0}
	mk := func(used, limit, percent, sUsed, sLimit, sPercent int) *accountRuntime {
		return &accountRuntime{firstUsedAt: 1, usageTracked: true, quota: &QuotaInfo{
			MonthlyUsed: used, MonthlyLimit: limit, MonthlyPercent: percent,
			MonthlyResetsAt: now.Add(24 * time.Hour).Unix(),
			SessionUsed:     sUsed, SessionLimit: sLimit, SessionPercent: sPercent,
			SessionResetsAt: now.Add(time.Hour).Unix(),
			UpdatedAt:       now.Unix(),
		}}
	}
	if drainEligible(mk(600, 600, 100, 50, 100, 50), now, settings) {
		t.Fatal("exhausted monthly account must not be drain with min=0")
	}
	if drainEligible(mk(0, 600, 100, 50, 100, 50), now, settings) {
		t.Fatal("percent=100 monthly reading must not be drain even when used=0")
	}
	if drainEligible(mk(600, 600, 0, 50, 100, 50), now, settings) {
		t.Fatal("used>=limit must not be drain even when percent=0")
	}
	if drainEligible(mk(50, 600, 0, 100, 100, 100), now, settings) {
		t.Fatal("exhausted session account must not be drain with min=0")
	}
	if !drainEligible(mk(599, 600, 99, 99, 100, 99), now, settings) {
		t.Fatal("min=0 should accept a positive remaining quota within the ceiling")
	}
	// percent says more used than used/limit: remaining is the smaller side.
	// limit 600, used 100, percent 99 -> 6 units left; below min 10.
	strict := settings
	strict.DrainMinRemainingUnits = 10
	if drainEligible(mk(100, 600, 99, 50, 100, 50), now, strict) {
		t.Fatal("percent-exhausted side must enforce the safety margin")
	}
	if !drainEligible(mk(100, 600, 90, 50, 100, 50), now, strict) {
		t.Fatal("limit 600, used 100, percent 90 leaves 60 units; should qualify")
	}
}

// off/observe never report drain from AccountPriorityTier; sticky/pending/
// warm-spare routes use lifecycle tiers only.
func TestPriorityTierModesAndLifecycleRoutes(t *testing.T) {
	store := newPickStore(t, "low")
	priorityMarkProven(store, "low")
	priorityQuota(store, "low", 100, 50, time.Now())
	settings := PrioritySettings{Mode: PriorityOff, DrainSimple: true, DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10}
	store.SetAccountPriority(settings)
	if tier := store.AccountPriorityTier("low"); tier != PriorityTierProven {
		t.Fatalf("off tier = %s, want proven", tier)
	}
	settings.Mode = PriorityObserve
	store.SetAccountPriority(settings)
	if tier := store.AccountPriorityTier("low"); tier != PriorityTierProven {
		t.Fatalf("observe AccountPriorityTier = %s, want proven", tier)
	}
	res, err := store.PickAccountPolicy(context.Background(), PickOptions{Simple: true, Load: priorityLoad(5, 5)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tier == PriorityTierDrain || res.Tier != PriorityTierProven || res.DrainSelected {
		t.Fatalf("observe pick must report lifecycle tier and no drain selection: %+v", res)
	}
	settings.Mode = PrioritySoft
	store.SetAccountPriority(settings)
	if tier := store.AccountPriorityTier("low"); tier != PriorityTierDrain {
		t.Fatalf("soft tier = %s, want drain", tier)
	}
	res, err = store.PickAccountPolicy(context.Background(), PickOptions{Simple: true, Load: priorityLoad(5, 5)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Tier != PriorityTierDrain || !res.DrainSelected || res.Fallback != PriorityFallbackDrain {
		t.Fatalf("soft drain pick = %+v", res)
	}
	if tier := store.AccountLifecycleTier("low"); tier != PriorityTierProven {
		t.Fatalf("lifecycle tier = %s, want proven", tier)
	}
}

// A saturated non-drain stock account keeps an ordinary request from falling
// back to drain: the first pick reports ErrAllCoolingDown (caller then queues
// for the saturated account), while a pool with only drain still falls back.
func TestPrioritySaturatedStockDoesNotFallbackToDrain(t *testing.T) {
	store := newPickStore(t, "normal-a", "normal-b", "drain")
	now := time.Now()
	for _, id := range []string{"normal-a", "normal-b", "drain"} {
		priorityMarkProven(store, id)
	}
	priorityQuota(store, "normal-a", 500, 90, now)
	priorityQuota(store, "normal-b", 500, 90, now)
	priorityQuota(store, "drain", 100, 50, now)
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, DrainSimple: true,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
	saturated := map[string]bool{"normal-a": true, "normal-b": true}
	opts := PickOptions{Exclude: map[string]bool{}, Saturated: saturated, Load: priorityLoad(5, 5)}
	if res, err := store.PickAccountPolicy(context.Background(), opts); err == nil || err != ErrAllCoolingDown {
		t.Fatalf("ordinary pick with saturated stock = %+v, %v; want ErrAllCoolingDown", res, err)
	}
	// The caller's second pick without saturation sees the stock account and
	// reports PoolSaturated instead of dialing drain.
	opts.Saturated = nil
	res, err := store.PickAccountPolicy(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID != "normal-a" && res.Account.ID != "normal-b" {
		t.Fatalf("second pick chose %s, want a saturated normal account", res.Account.ID)
	}
}

// Warm-spare eligibility follows the same soft priority as a new selection:
// ordinary requests prefer stock over drain, simple requests prefer an
// eligible drain, and reserve blocks fresh while stock capacity is adequate.
func TestPriorityWarmSpareEligibility(t *testing.T) {
	store := newPickStore(t, "normal", "drain", "fresh")
	now := time.Now()
	for _, id := range []string{"normal", "drain"} {
		priorityMarkProven(store, id)
	}
	priorityMarkFresh(store, "fresh")
	priorityQuota(store, "normal", 500, 90, now)
	priorityQuota(store, "drain", 100, 50, now)
	priorityQuota(store, "fresh", 500, 90, now)
	prioritySeedCapacity(store, 100)
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, DrainSimple: true,
		MinRunwaySec: 1800, MinFreeConnections: 1, DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 0})
	load := priorityLoad(5, 5)
	if allowed, drain := store.AccountAllowedForNewTurn("normal", PickOptions{Load: load}); !allowed || drain {
		t.Fatalf("ordinary request warm spare normal = allowed %v drain %v, want true false", allowed, drain)
	}
	if allowed, _ := store.AccountAllowedForNewTurn("drain", PickOptions{Load: load}); allowed {
		t.Fatal("ordinary request must not allow drain warm spare")
	}
	if allowed, _ := store.AccountAllowedForNewTurn("fresh", PickOptions{Load: load}); allowed {
		t.Fatal("reserve must hold fresh warm spare back when stock is adequate")
	}
	if allowed, drain := store.AccountAllowedForNewTurn("drain", PickOptions{Load: load, Simple: true}); !allowed || !drain {
		t.Fatalf("simple drain warm spare = allowed %v drain %v, want true true", allowed, drain)
	}
	if allowed, _ := store.AccountAllowedForNewTurn("normal", PickOptions{Load: load, Simple: true}); allowed {
		t.Fatal("simple request must prefer drain over normal warm spare")
	}
}

func TestPriorityOnlyAccountRestrictsPick(t *testing.T) {
	store := newPickStore(t, "a", "b")
	now := time.Now()
	for _, id := range []string{"a", "b"} {
		priorityMarkProven(store, id)
		priorityQuota(store, id, 500, 90, now)
	}
	res, err := store.PickAccountPolicy(context.Background(), PickOptions{OnlyAccount: "b", Load: priorityLoad(5, 5)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID != "b" {
		t.Fatalf("OnlyAccount pick = %s, want b", res.Account.ID)
	}
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{OnlyAccount: "missing"}); err == nil || err != ErrAllCoolingDown {
		t.Fatalf("OnlyAccount missing = %v, want ErrAllCoolingDown", err)
	}
	if allowed, _ := store.AccountAllowedForNewTurn("a", PickOptions{OnlyAccount: "b"}); allowed {
		t.Fatal("AccountAllowedForNewTurn allowed an account outside OnlyAccount")
	}
}

func TestPriorityFreshOverflowOpensWithConnectionTriggerDisabled(t *testing.T) {
	store := newPickStore(t, "proven", "fresh")
	priorityMarkProven(store, "proven")
	priorityMarkFresh(store, "fresh")
	now := time.Now()
	priorityQuota(store, "proven", 500, 90, now)
	priorityQuota(store, "fresh", 500, 90, now)
	prioritySeedCapacity(store, 100) // 500 units left at 100/h leaves ample runway
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true,
		MinRunwaySec: 1800, MinFreeConnections: 0, HysteresisSec: 0})
	load := func(id string) (int, int) {
		if id == "proven" {
			return 0, 5 // existing stock is saturated
		}
		return 5, 5
	}
	opts := PickOptions{Saturated: map[string]bool{"proven": true}, Load: load, CommitHysteresis: true}
	res, err := store.PickAccountPolicy(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID != "fresh" || !res.FreshReserveTriggered || res.Fallback != PriorityFallbackFreeFresh {
		t.Fatalf("saturated stock with disabled free-connection trigger did not open fresh: %+v", res)
	}
}

// A fully saturated fresh pool is not a fresh trigger: it must not report
// FreshReserveTriggered or commit the global hysteresis hold, and once fresh
// recovers it is still held back while stock capacity is adequate.
func TestPrioritySaturatedFreshDoesNotTriggerHysteresis(t *testing.T) {
	store := newPickStore(t, "proven", "fresh")
	priorityMarkProven(store, "proven")
	priorityMarkFresh(store, "fresh")
	now := time.Now()
	priorityQuota(store, "proven", 500, 90, now)
	priorityQuota(store, "fresh", 500, 90, now)
	prioritySeedCapacity(store, 100)
	store.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 60})
	busyStock := func(id string) (int, int) {
		if id == "proven" {
			return 0, 5
		}
		return 5, 5
	}
	res, err := store.PickAccountPolicy(context.Background(), PickOptions{
		Saturated: map[string]bool{"fresh": true}, Load: busyStock, CommitHysteresis: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.FreshReserveTriggered {
		t.Fatalf("saturated fresh pool reported FreshReserveTriggered: %+v", res)
	}
	if res.Account.ID != "proven" {
		t.Fatalf("pick = %s, want proven while fresh is saturated", res.Account.ID)
	}
	store.priorityMu.Lock()
	until := store.freshOpenUntil
	store.priorityMu.Unlock()
	if !until.IsZero() {
		t.Fatalf("saturated fresh pool committed hysteresis until %v", until)
	}

	// Fresh recovered and stock has ample capacity: no residual hysteresis
	// may open fresh.
	plenty := priorityLoad(5, 5)
	for range 20 {
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: plenty, CommitHysteresis: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.Account.ID == "fresh" || res.FreshReserveTriggered || !res.FreshReserveBlocked {
			t.Fatalf("recovered fresh leaked through residual hysteresis: %+v", res)
		}
	}

	// With no stock at all, fresh saturated still yields ErrAllCoolingDown
	// and no trigger or hysteresis commit.
	onlyFresh := newPickStore(t, "fresh")
	priorityMarkFresh(onlyFresh, "fresh")
	priorityQuota(onlyFresh, "fresh", 500, 90, now)
	onlyFresh.SetAccountPriority(PrioritySettings{Mode: PrioritySoft, ReserveFresh: true, MinRunwaySec: 1800, MinFreeConnections: 1,
		DrainMaxMonthlyLeft: 150, DrainMinRemainingUnits: 10, HysteresisSec: 60})
	res, err = onlyFresh.PickAccountPolicy(context.Background(), PickOptions{
		Saturated: map[string]bool{"fresh": true}, Load: priorityLoad(5, 5), CommitHysteresis: true,
	})
	if err != ErrAllCoolingDown {
		t.Fatalf("saturated only-fresh pick = %+v, %v; want ErrAllCoolingDown", res, err)
	}
	if res.FreshReserveTriggered {
		t.Fatalf("saturated only-fresh reported FreshReserveTriggered: %+v", res)
	}
	onlyFresh.priorityMu.Lock()
	until = onlyFresh.freshOpenUntil
	onlyFresh.priorityMu.Unlock()
	if !until.IsZero() {
		t.Fatalf("saturated only-fresh committed hysteresis until %v", until)
	}
}

// Allowed restricts selection inside the store lock, so a Reload that adds a
// new account while a request is capped can never select it.
func TestPriorityAllowedRestrictsPickAcrossReload(t *testing.T) {
	store := newPickStore(t, "a", "b")
	now := time.Now()
	for _, id := range []string{"a", "b"} {
		priorityMarkProven(store, id)
		priorityQuota(store, id, 500, 90, now)
	}
	allowed := map[string]bool{"a": true}
	for range 20 {
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Allowed: allowed, Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if res.Account.ID != "a" {
			t.Fatalf("Allowed pick = %s, want a", res.Account.ID)
		}
	}
	if _, err := store.PickAccountPolicy(context.Background(), PickOptions{Allowed: map[string]bool{"missing": true}}); err != ErrAllCoolingDown {
		t.Fatalf("Allowed missing pick error = %v, want ErrAllCoolingDown", err)
	}
	if ok, _ := store.AccountAllowedForNewTurn("b", PickOptions{Allowed: allowed}); ok {
		t.Fatal("AccountAllowedForNewTurn allowed an account outside Allowed")
	}

	// Concurrently keep reloading the directory with a newly added account
	// while draws are restricted to the original account.
	writeAccountFiles(t, store.dir, `{"accounts":[
		{"id":"a","tenant_url":"`+testTenant+`","access_token":"at","access_token_expiry":2000000000},
		{"id":"b","tenant_url":"`+testTenant+`","access_token":"at","access_token_expiry":2000000000},
		{"id":"c","tenant_url":"`+testTenant+`","access_token":"at","access_token_expiry":2000000000}]}`)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			_, _ = store.Reload()
		}
	}()
	for range 200 {
		res, err := store.PickAccountPolicy(context.Background(), PickOptions{Allowed: allowed, Load: priorityLoad(5, 5)})
		if err != nil {
			t.Fatal(err)
		}
		if res.Account.ID != "a" {
			t.Fatalf("Allowed pick during Reload = %s, want a", res.Account.ID)
		}
	}
	<-done
}
