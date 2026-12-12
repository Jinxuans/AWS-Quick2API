package auth

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// A trial that has ended leaves no quota, and one that ends before the
// account's monthly reset gets nothing back from it: neither counts toward
// what is left or what the next reset restores.
func TestCapacityLeavesOutEndingTrials(t *testing.T) {
	store := newPickStore(t, "active", "ended", "keeps", "ends-first")
	now := time.Now()
	reset := now.Add(10 * time.Hour).Truncate(time.Hour)
	q := func(used, limit int, trialEnds time.Time) *QuotaInfo {
		info := &QuotaInfo{MonthlyLimit: limit, MonthlyUsed: used, MonthlyPercent: used * 100 / limit,
			MonthlyResetsAt: reset.Unix(), TrialStatus: "ACTIVE", UpdatedAt: now.Unix()}
		if !trialEnds.IsZero() {
			info.TrialExpiresAt = trialEnds.Unix()
		}
		return info
	}
	store.UpdateQuota("active", q(60, 100, time.Time{}))
	store.UpdateQuota("ended", q(50, 100, now.Add(-time.Hour)))
	store.UpdateQuota("keeps", q(500, 500, reset.Add(24*time.Hour)))
	store.UpdateQuota("ends-first", q(300, 300, reset.Add(-time.Hour)))

	capacity := store.Capacity(now)
	if capacity.MonthlyUnitsLeft != 40 {
		t.Fatalf("monthly units left = %d, want 40 (the ended trial's 50 left out)", capacity.MonthlyUnitsLeft)
	}
	if capacity.NextResetAt != reset.Unix() || capacity.NextResetUnits != 500 {
		t.Fatalf("next restore = %d (+%d), want %d (+500): the trial ending first restores nothing",
			capacity.NextResetAt, capacity.NextResetUnits, reset.Unix())
	}
}

// TrialsEndingWithin counts the trials that end inside the window, not those
// already over or ending later, with the earliest end and the units left.
func TestTrialsEndingWithin(t *testing.T) {
	store := newPickStore(t, "soon", "later", "over", "soon-full", "no-trial")
	now := time.Now()
	q := func(used int, trialEnds time.Time) *QuotaInfo {
		info := &QuotaInfo{MonthlyLimit: 100, MonthlyUsed: used, MonthlyPercent: used, TrialStatus: "ACTIVE", UpdatedAt: now.Unix()}
		if !trialEnds.IsZero() {
			info.TrialExpiresAt = trialEnds.Unix()
		}
		return info
	}
	soon := now.Add(48 * time.Hour)
	store.UpdateQuota("soon", q(40, soon))
	store.UpdateQuota("soon-full", q(100, now.Add(72*time.Hour)))
	store.UpdateQuota("later", q(10, now.Add(10*24*time.Hour)))
	store.UpdateQuota("over", q(10, now.Add(-time.Hour)))
	store.UpdateQuota("no-trial", q(10, time.Time{}))

	got := store.TrialsEndingWithin(now, 7*24*time.Hour)
	if got.Accounts != 2 || got.FirstEnds != soon.Unix() || got.UnitsLeft != 60 {
		t.Fatalf("trials ending = %+v, want 2 accounts, first %d, 60 units left", got, soon.Unix())
	}
}

// Tags are trimmed and deduplicated case-insensitively in the order given;
// tags and note are saved in the account file and survive a reload.
func TestSetAccountMetaNormalizesAndPersists(t *testing.T) {
	store := newPickStore(t, "a1")
	st, err := store.SetAccountMeta("a1", []string{" 12月批次 ", "SupplierA", "suppliera", ""}, "  bought 12-01  ")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.Tags, []string{"12月批次", "SupplierA"}) || st.Note != "bought 12-01" {
		t.Fatalf("status tags %q note %q", st.Tags, st.Note)
	}
	reloaded, err := NewStore(store.dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range reloaded.Statuses() {
		if s.ID == "a1" && (!slices.Equal(s.Tags, st.Tags) || s.Note != st.Note) {
			t.Fatalf("after reload: tags %q note %q", s.Tags, s.Note)
		}
	}
	if st, err = store.SetAccountMeta("a1", nil, ""); err != nil || st.Tags != nil || st.Note != "" {
		t.Fatalf("clearing: tags %q note %q err %v", st.Tags, st.Note, err)
	}

	for name, bad := range map[string]struct {
		tags []string
		note string
	}{
		"too many tags":  {tags: strings.Split("a,b,c,d,e,f,g,h,i", ","), note: ""},
		"long tag":       {tags: []string{strings.Repeat("长", MaxAccountTagLen+1)}},
		"tag with comma": {tags: []string{"a,b"}},
		"long note":      {note: strings.Repeat("x", MaxAccountNoteLen+1)},
	} {
		if _, err := store.SetAccountMeta("a1", bad.tags, bad.note); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if _, err := store.SetAccountMeta("missing", nil, ""); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown account: %v", err)
	}
}
