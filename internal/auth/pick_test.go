package auth

import (
	"context"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newPickStore loads accounts with the given IDs and a deterministic draw.
func newPickStore(t *testing.T, ids ...string) *Store {
	t.Helper()
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, `{"id":"`+id+`","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at","access_token_expiry":2000000000}`)
	}
	path := filepath.Join(t.TempDir(), "accounts.json")
	if err := os.WriteFile(path, []byte(`{"accounts":[`+strings.Join(entries, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(path, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.random = rand.New(rand.NewPCG(1, 2)).Float64
	return store
}

// pickShares draws n accounts and returns each account's share of them.
func pickShares(t *testing.T, store *Store, n int, load LoadFunc) map[string]float64 {
	t.Helper()
	counts := map[string]int{}
	for range n {
		acct, err := store.PickAccountExcluding(context.Background(), nil, load)
		if err != nil {
			t.Fatalf("pick: %v", err)
		}
		counts[acct.ID]++
	}
	shares := map[string]float64{}
	for id, c := range counts {
		shares[id] = float64(c) / float64(n)
	}
	return shares
}

func assertShare(t *testing.T, shares map[string]float64, id string, want float64) {
	t.Helper()
	if got := shares[id]; math.Abs(got-want) > 0.03 {
		t.Errorf("account %s drawn %.3f of the time, want about %.3f (all: %v)", id, got, want, shares)
	}
}

// New conversations go to accounts in proportion to the session and monthly
// quota they have left, so usage evens out; an unmeasured account counts as
// average.
func TestPickAccountWeighsQuotaLeft(t *testing.T) {
	store := newPickStore(t, "nearly-spent", "fresh", "unmeasured", "session-heavy")
	store.UpdateQuota("nearly-spent", &QuotaInfo{MonthlyPercent: 90})
	store.UpdateQuota("fresh", &QuotaInfo{MonthlyPercent: 1, SessionPercent: 4})
	// Only used/limit reported: 60% of the session window is gone.
	store.UpdateQuota("session-heavy", &QuotaInfo{MonthlyPercent: 15, SessionUsed: 60, SessionLimit: 100})

	// Weights: 0.10, 0.99*0.96, 0.5, 0.85*0.40.
	weights := map[string]float64{"nearly-spent": 0.10, "fresh": 0.9504, "unmeasured": 0.5, "session-heavy": 0.34}
	total := 0.0
	for _, w := range weights {
		total += w
	}
	shares := pickShares(t, store, 4000, nil)
	for id, w := range weights {
		assertShare(t, shares, id, w/total)
	}
}

// Free connections and recent connection failures scale an account's share;
// failures are forgiven with a ten-minute half-life.
func TestPickAccountWeighsLoadAndHealth(t *testing.T) {
	store := newPickStore(t, "busy", "idle")
	load := func(id string) (int, int) {
		if id == "busy" {
			return 0, 5 // full: weight 1/6
		}
		return 5, 5
	}
	shares := pickShares(t, store, 4000, load)
	assertShare(t, shares, "busy", (1.0/6)/(1.0/6+1))

	store = newPickStore(t, "flaky", "steady")
	for range 3 {
		store.NoteFailure("flaky")
	}
	shares = pickShares(t, store, 4000, nil)
	assertShare(t, shares, "flaky", 0.25/1.25)

	now := time.Now()
	if got := decayedFailures(4, now.Add(-failureHalfLife), now); math.Abs(got-2) > 1e-9 {
		t.Fatalf("failures must halve every half-life, got %v", got)
	}
}

// The draw only chooses among accounts that can take the conversation.
func TestPickAccountSkipsExcludedAndCooling(t *testing.T) {
	store := newPickStore(t, "excluded", "cooling", "open")
	store.MarkCooldown("cooling", time.Hour, "test")
	for range 50 {
		acct, err := store.PickAccountExcluding(context.Background(), map[string]bool{"excluded": true}, nil)
		if err != nil || acct.ID != "open" {
			t.Fatalf("pick = %q, %v; want only the open account", acct.ID, err)
		}
	}
}

// An account is due for a quota refresh when it was never measured, when its
// snapshot has aged past the interval, or after enough turns.
func TestQuotaDue(t *testing.T) {
	store := newPickStore(t, "never", "fresh", "busy", "old", "off")
	now := time.Now()
	store.UpdateQuota("fresh", &QuotaInfo{MonthlyPercent: 10})
	store.UpdateQuota("busy", &QuotaInfo{MonthlyPercent: 10})
	store.UpdateQuota("old", &QuotaInfo{MonthlyPercent: 10, UpdatedAt: now.Add(-11 * time.Minute).Unix()})
	if _, _, err := store.SetAccountDisabled("off", true); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		store.NoteSuccess("busy")
	}

	due := store.QuotaDue(now, 10*time.Minute, 20)
	if strings.Join(due, ",") != "never,old,busy" {
		t.Fatalf("due = %v, want never, then old, then busy", due)
	}
	store.UpdateQuota("busy", &QuotaInfo{MonthlyPercent: 12})
	if due := store.QuotaDue(now, 10*time.Minute, 20); strings.Join(due, ",") != "never,old" {
		t.Fatalf("a fresh measurement must reset the turn count, due = %v", due)
	}
}
