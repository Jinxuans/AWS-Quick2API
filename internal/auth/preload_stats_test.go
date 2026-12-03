package auth

import (
	"math"
	"testing"
	"time"
)

func weightAt(s *Store, id string, now time.Time) float64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.weightLocked(id, now)
}

func near(got, want, tolerance float64) bool { return math.Abs(got-want) <= tolerance }

// The factor is the squared share of first turns that did not miss, with a
// prior of preloadPrior confirmed turns so a lone miss costs little, and
// never below minPreloadFactor so a demoted account still gets the traffic
// that shows it has recovered.
func TestPreloadFactor(t *testing.T) {
	for _, tc := range []struct {
		label        string
		hits, misses float64
		want         float64
	}{
		{"no data", 0, 0, 1},
		{"only confirmations", 50, 0, 1},
		{"one miss is mild", 0, 1, 0.64},
		{"ten misses in a row", 0, 10, (4.0 / 14) * (4.0 / 14)},
		{"misses among many confirmations", 40, 10, (44.0 / 54) * (44.0 / 54)},
		{"floor", 0, 1000, minPreloadFactor},
	} {
		if got := preloadFactor(tc.hits, tc.misses); !near(got, tc.want, 1e-9) {
			t.Errorf("%s: factor(%v hits, %v misses) = %v, want %v", tc.label, tc.hits, tc.misses, got, tc.want)
		}
	}
}

// Misses lower an account's weight for new conversations and are forgiven
// with the configured half-life; confirmations and other accounts are
// untouched.
func TestNotePreloadDemotesAndForgives(t *testing.T) {
	store := newPickStore(t, "bad", "good")
	store.SetPreloadHalfLife(time.Hour)
	now := time.Now()
	base := weightAt(store, "bad", now)
	if base != unknownQuotaWeight {
		t.Fatalf("an unmeasured account must weigh %v, got %v", unknownQuotaWeight, base)
	}

	for range 10 {
		store.NotePreload("bad", false)
	}
	store.NotePreload("good", true)
	if got, want := weightAt(store, "bad", now), base*preloadFactor(0, 10); !near(got, want, 1e-3) {
		t.Errorf("after 10 misses weight = %v, want %v", got, want)
	}
	if got := weightAt(store, "good", now); !near(got, base, 1e-9) {
		t.Errorf("a confirmed account must keep its weight %v, got %v", base, got)
	}

	if got, want := weightAt(store, "bad", now.Add(time.Hour)), base*preloadFactor(0, 5); !near(got, want, 1e-3) {
		t.Errorf("one half-life later weight = %v, want %v", got, want)
	}
	if got := weightAt(store, "bad", now.Add(24*time.Hour)); !near(got, base, 1e-3) {
		t.Errorf("a day later the misses must be forgiven, weight = %v, want about %v", got, base)
	}

	shares := pickShares(t, store, 4000, nil)
	bad, good := base*preloadFactor(0, 10), base
	assertShare(t, shares, "bad", bad/(bad+good))
}

// The statistics switch on with a half-life; without one nothing is kept and
// nothing changes.
func TestNotePreloadIsOffWithoutHalfLife(t *testing.T) {
	store := newPickStore(t, "a1")
	for range 10 {
		store.NotePreload("a1", false)
	}
	store.NotePreload("missing-account", false) // unknown IDs are ignored
	if got := weightAt(store, "a1", time.Now()); got != unknownQuotaWeight {
		t.Errorf("weight = %v with the statistics off, want %v", got, unknownQuotaWeight)
	}
	if st := store.Statuses()[0]; st.Preload != nil {
		t.Errorf("status shows %+v with the statistics off", st.Preload)
	}

	store.SetPreloadHalfLife(time.Hour)
	store.NotePreload("a1", false)
	store.SetPreloadHalfLife(0)
	if got := weightAt(store, "a1", time.Now()); got != unknownQuotaWeight {
		t.Errorf("weight = %v after switching the statistics off, want %v", got, unknownQuotaWeight)
	}
}

// The status shows how many first turns the account has seen lately and how
// many of them missed.
func TestStatusReportsPreloadOutcomes(t *testing.T) {
	store := newPickStore(t, "a1")
	store.SetPreloadHalfLife(time.Hour)
	if st := store.Statuses()[0]; st.Preload != nil {
		t.Fatalf("an account without first turns shows %+v", st.Preload)
	}
	for _, confirmed := range []bool{false, false, false, true} {
		store.NotePreload("a1", confirmed)
	}
	got := store.Statuses()[0].Preload
	if got == nil || !near(got.Samples, 4, 0.01) || got.MissPercent != 75 {
		t.Fatalf("preload status = %+v, want 4 samples and 75%% missed", got)
	}
}
