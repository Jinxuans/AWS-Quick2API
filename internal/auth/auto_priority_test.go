package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func autoReleasedIDs(store *Store) map[string]bool {
	store.priorityMu.Lock()
	defer store.priorityMu.Unlock()
	out := make(map[string]bool, len(store.autoReleased))
	for id := range store.autoReleased {
		out[id] = true
	}
	return out
}

func autoLoadState(state map[string][2]int) (LoadFunc, func() map[string]bool) {
	load := func(id string) (int, int) {
		if v, ok := state[id]; ok {
			return v[0], v[1]
		}
		return 5, 5
	}
	saturated := func() map[string]bool {
		out := make(map[string]bool)
		for id, v := range state {
			if v[0] == 0 {
				out[id] = true
			}
		}
		return out
	}
	return load, saturated
}

// Auto mode opens fresh accounts one small capacity deficit at a time instead
// of making every fresh candidate selectable as soon as pressure appears.
func TestPriorityAutoReleasesFreshGradually(t *testing.T) {
	store := newPickStore(t, "stock", "f1", "f2", "f3", "f4", "f5")
	priorityMarkProven(store, "stock")
	for _, id := range []string{"f1", "f2", "f3", "f4", "f5"} {
		priorityMarkFresh(store, id)
	}
	for _, id := range []string{"stock", "f1", "f2", "f3", "f4", "f5"} {
		priorityQuota(store, id, 500, 90, time.Now())
	}
	store.SetAccountPriority(PrioritySettings{Mode: PriorityAuto})

	loadState := map[string][2]int{"stock": {0, 5}}
	load, saturated := autoLoadState(loadState)
	pick := func() PickResult {
		t.Helper()
		opts := PickOptions{Load: load, Saturated: saturated(), CommitHysteresis: true}
		res, err := store.PickAccountPolicy(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Only stock exists, and it is saturated. Auto opens exactly one fresh
	// account (capacity 5) to cover the current deficit.
	res1 := pick()
	if res1.Account.ID != "f1" || res1.FreshReleased != 1 || res1.Fallback != PriorityFallbackAutoFresh {
		t.Fatalf("first auto pick = %+v, want f1 released with auto_step_fresh", res1)
	}
	released := autoReleasedIDs(store)
	if len(released) != 1 || !released["f1"] {
		t.Fatalf("first auto release = %v, want only f1", released)
	}

	// f1 becomes proven and still has free capacity. f2.. must stay reserved.
	store.NoteFirstUse("f1")
	loadState["f1"] = [2]int{4, 5}
	res2 := pick()
	if res2.Account.ID != "f1" || res2.FreshReleased != 0 || !res2.FreshReserveBlocked || res2.Fallback != PriorityFallbackFreshBlocked {
		t.Fatalf("second auto pick = %+v, want f1 stock and fresh blocked", res2)
	}
	if got := autoReleasedIDs(store); len(got) != 1 || !got["f1"] {
		t.Fatalf("second pick released extra fresh accounts: %v", got)
	}

	// f1 saturates as load grows; auto opens one more account (f2), not all.
	loadState["f1"] = [2]int{0, 5}
	res3 := pick()
	if res3.Account.ID != "f2" || res3.FreshReleased != 1 || res3.Fallback != PriorityFallbackAutoFresh {
		t.Fatalf("third auto pick = %+v, want f2 released", res3)
	}
	got := autoReleasedIDs(store)
	if len(got) != 2 || !got["f1"] || !got["f2"] {
		t.Fatalf("gradual releases = %v, want f1 and f2 only", got)
	}
}

// A larger live deficit opens only enough fresh accounts to cover that
// deficit (here 80 active connections -> headroom 8 -> two 5-connection
// accounts), never the whole fresh pool.
func TestPriorityAutoReleasesOnlyDeficitBatch(t *testing.T) {
	ids := make([]string, 0, 26)
	stock := make([]string, 0, 16)
	for i := range 16 {
		id := fmt.Sprintf("stock%02d", i)
		ids = append(ids, id)
		stock = append(stock, id)
	}
	fresh := make([]string, 0, 10)
	for i := range 10 {
		id := fmt.Sprintf("fresh%02d", i)
		ids = append(ids, id)
		fresh = append(fresh, id)
	}
	store := newPickStore(t, ids...)
	for _, id := range stock {
		priorityMarkProven(store, id)
		priorityQuota(store, id, 500, 90, time.Now())
	}
	for _, id := range fresh {
		priorityMarkFresh(store, id)
		priorityQuota(store, id, 500, 90, time.Now())
	}
	store.SetAccountPriority(PrioritySettings{Mode: PriorityAuto})

	loadState := make(map[string][2]int, len(stock))
	for _, id := range stock {
		loadState[id] = [2]int{0, 5} // 80 active connections, all stock saturated
	}
	load, saturated := autoLoadState(loadState)
	res, err := store.PickAccountPolicy(context.Background(),
		PickOptions{Load: load, Saturated: saturated(), CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.FreshReleased != 2 || res.Fallback != PriorityFallbackAutoFresh {
		t.Fatalf("deficit batch = %+v, want 2 fresh released", res)
	}
	if got := autoReleasedIDs(store); len(got) != 2 {
		t.Fatalf("released %d fresh accounts, want 2 (%v)", len(got), got)
	}
}

// Missing load readings must not make auto dump every fresh account after a
// restart; while selectable stock exists it simply holds fresh.
func TestPriorityAutoUnknownLoadHoldsFresh(t *testing.T) {
	store := newPickStore(t, "stock", "f1", "f2")
	priorityMarkProven(store, "stock")
	priorityMarkFresh(store, "f1")
	priorityMarkFresh(store, "f2")
	for _, id := range []string{"stock", "f1", "f2"} {
		priorityQuota(store, id, 500, 90, time.Now())
	}
	store.SetAccountPriority(PrioritySettings{Mode: PriorityAuto, ReserveFresh: true, MinRunwaySec: 3200, MinFreeConnections: 50})

	res, err := store.PickAccountPolicy(context.Background(), PickOptions{CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Account.ID != "stock" || res.FreshReleased != 0 || !res.FreshReserveBlocked {
		t.Fatalf("unknown-load pick = %+v, want stock and fresh blocked", res)
	}
	if got := autoReleasedIDs(store); len(got) != 0 {
		t.Fatalf("unknown load released fresh accounts: %v", got)
	}
}

// Auto mode ignores the legacy reserve/drain switches and static thresholds:
// reserve is always active and drain eligibility always uses the automatic
// monthly-limit tail (60 units for a 600-unit limit).
func TestPriorityAutoIgnoresLegacySwitchesAndUsesAdaptiveDrain(t *testing.T) {
	store := newPickStore(t, "normal", "tail", "fresh")
	priorityMarkProven(store, "normal")
	priorityMarkProven(store, "tail")
	priorityMarkFresh(store, "fresh")
	now := time.Now()
	priorityQuota(store, "normal", 500, 90, now)
	priorityQuota(store, "tail", 50, 50, now) // <= 60: auto drain, > 10 margin
	priorityQuota(store, "fresh", 500, 90, now)
	store.SetAccountPriority(PrioritySettings{
		Mode: PriorityAuto, ReserveFresh: false, DrainSimple: false,
		DrainMaxMonthlyLeft: 0, DrainMinRemainingUnits: 0, MinRunwaySec: 3200, MinFreeConnections: 50,
	})

	load := priorityLoad(5, 5)
	// Ordinary request must keep fresh reserved while normal stock is usable,
	// and must not select the drain tail account as a new conversation.
	normalRes, err := store.PickAccountPolicy(context.Background(),
		PickOptions{Load: load, CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if normalRes.Account.ID != "normal" || normalRes.DrainSelected || !normalRes.FreshReserveBlocked {
		t.Fatalf("auto normal pick = %+v, want normal stock with fresh blocked", normalRes)
	}

	// Simple one-shot request prefers the adaptive drain tail account even
	// though DrainSimpleEnabled is false and the legacy drain ceiling is 0.
	simpleRes, err := store.PickAccountPolicy(context.Background(),
		PickOptions{Load: load, Simple: true, CommitHysteresis: true})
	if err != nil {
		t.Fatal(err)
	}
	if simpleRes.Account.ID != "tail" || !simpleRes.DrainSelected || simpleRes.Tier != PriorityTierDrain ||
		simpleRes.Fallback != PriorityFallbackDrain {
		t.Fatalf("auto simple pick = %+v, want adaptive drain tail", simpleRes)
	}
}

// Warm-spare eligibility and other non-committing lookups must not open fresh
// accounts; only a real new-conversation pick with commit allowed can release.
func TestPriorityAutoCommitGatesFreshRelease(t *testing.T) {
	store := newPickStore(t, "f1", "f2")
	priorityMarkFresh(store, "f1")
	priorityMarkFresh(store, "f2")
	priorityQuota(store, "f1", 500, 90, time.Now())
	priorityQuota(store, "f2", 500, 90, time.Now())
	store.SetAccountPriority(PrioritySettings{Mode: PriorityAuto})

	load := priorityLoad(5, 5)
	probe, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: load, CommitHysteresis: false})
	if !errors.Is(err, ErrAllCoolingDown) || probe.FreshReleased != 0 || !probe.FreshReserveBlocked {
		t.Fatalf("non-committing pick = %+v err=%v, want cooling down with fresh blocked", probe, err)
	}
	if got := autoReleasedIDs(store); len(got) != 0 {
		t.Fatalf("non-committing pick released fresh: %v", got)
	}

	realPick, err := store.PickAccountPolicy(context.Background(), PickOptions{Load: load, AutoRelease: true})
	if err != nil {
		t.Fatal(err)
	}
	if realPick.Account.ID != "f1" || realPick.FreshReleased != 1 || realPick.Fallback != PriorityFallbackNoStockFresh {
		t.Fatalf("committing pick = %+v, want f1 released with no_stock_fresh", realPick)
	}
	if got := autoReleasedIDs(store); len(got) != 1 || !got["f1"] {
		t.Fatalf("committing pick released %v, want only f1", got)
	}
}

// Switching mode away from auto clears the opened set so a later switch back
// starts fresh and does not inherit stale eligibility.
func TestPriorityAutoSetModeClearsReleasedState(t *testing.T) {
	store := newPickStore(t, "stock", "f1")
	priorityMarkProven(store, "stock")
	priorityMarkFresh(store, "f1")
	priorityQuota(store, "stock", 500, 90, time.Now())
	priorityQuota(store, "f1", 500, 90, time.Now())
	store.SetAccountPriority(PrioritySettings{Mode: PriorityAuto})
	loadState := map[string][2]int{"stock": {0, 5}}
	load, saturated := autoLoadState(loadState)
	if _, err := store.PickAccountPolicy(context.Background(),
		PickOptions{Load: load, Saturated: saturated(), CommitHysteresis: true}); err != nil {
		t.Fatal(err)
	}
	if got := autoReleasedIDs(store); len(got) != 1 {
		t.Fatalf("setup released = %v, want f1", got)
	}
	store.SetAccountPriority(PrioritySettings{Mode: PriorityOff})
	if got := autoReleasedIDs(store); len(got) != 0 {
		t.Fatalf("mode change retained autoReleased = %v", got)
	}
}
