package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// Tags set through /admin/accounts/meta filter the list (any of several,
// case-insensitively), count in the summary, match the search box, and
// select accounts for a bulk action through the same filter.
func TestAccountTagsFilterListSummaryAndBulk(t *testing.T) {
	s := poolFixture(t)
	meta := func(id string, tags []string, note string) *http.Response {
		body, _ := json.Marshal(map[string]any{"id": id, "tags": tags, "note": note})
		return poolCall(s, http.MethodPost, "/admin/accounts/meta", string(body)).Result()
	}
	for id, tags := range map[string][]string{"a": {"Batch-12"}, "b": {"batch-12", "vip"}, "c": {"vip"}} {
		if res := meta(id, tags, "note for "+id); res.StatusCode != http.StatusOK {
			t.Fatalf("meta %s: %d", id, res.StatusCode)
		}
	}
	if res := meta("nobody", []string{"x"}, ""); res.StatusCode != http.StatusNotFound {
		t.Fatalf("meta of an unknown account: %d, want 404", res.StatusCode)
	}
	if res := meta("a", []string{strings.Repeat("t", auth.MaxAccountTagLen+1)}, ""); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("an over-long tag: %d, want 400", res.StatusCode)
	}

	if got := getList(t, s, "?tag=batch-12"); rowIDs(got.Items) != "ab" {
		t.Fatalf("tag filter ids = %s, want ab", rowIDs(got.Items))
	}
	if got := getList(t, s, "?tag=VIP,batch-12"); rowIDs(got.Items) != "abc" {
		t.Fatalf("tag OR filter ids = %s, want abc", rowIDs(got.Items))
	}
	if got := getList(t, s, "?q=note+for+c"); rowIDs(got.Items) != "c" {
		t.Fatalf("q matches the note: ids = %s", rowIDs(got.Items))
	}
	if got := getList(t, s, "?q=vip"); rowIDs(got.Items) != "bc" {
		t.Fatalf("q matches tags: ids = %s", rowIDs(got.Items))
	}
	sum := getList(t, s, "").Summary
	if sum.Tags["vip"] != 2 || sum.Tags["Batch-12"] != 1 || sum.Tags["batch-12"] != 1 {
		t.Fatalf("summary tags = %v", sum.Tags)
	}

	w := poolCall(s, http.MethodPost, "/admin/accounts/bulk", `{"action":"disable","filter":{"tag":"vip"}}`)
	var res bulkResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if w.Code != http.StatusOK || res.Requested != 2 || res.Changed != 2 {
		t.Fatalf("bulk disable by tag: %d %+v", w.Code, res)
	}
	if got := getList(t, s, "?state=disabled"); rowIDs(got.Items) != "bch" {
		t.Fatalf("disabled after the bulk action: %s, want bch", rowIDs(got.Items))
	}

	detail := poolCall(s, http.MethodGet, "/admin/accounts/detail?id=b", "")
	var body struct {
		Account accountRow `json:"account"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &body); err != nil || body.Account.Note != "note for b" || len(body.Account.Tags) != 2 {
		t.Fatalf("detail: %v %+v", err, body.Account.AccountStatus)
	}
}

// Trials that end within a week show as a pool alert with the earliest end.
func TestPoolSummaryCountsEndingTrials(t *testing.T) {
	s := poolFixture(t)
	now := time.Now()
	soon := now.Add(3 * 24 * time.Hour).Unix()
	trial := func(used int, ends int64) *auth.QuotaInfo {
		return &auth.QuotaInfo{MonthlyUsed: used, MonthlyLimit: 600, MonthlyPercent: used * 100 / 600, SessionLimit: 100,
			TrialStatus: "ACTIVE", TrialExpiresAt: ends, UpdatedAt: now.Unix()}
	}
	s.store.UpdateQuota("a", trial(10, soon))
	s.store.UpdateQuota("b", trial(10, now.Add(30*24*time.Hour).Unix()))

	sum := getList(t, s, "").Summary
	if sum.TrialEndingSoon != 1 || sum.TrialEndsAt != soon {
		t.Fatalf("trial_ending_soon = %d, trial_ends_at = %d; want 1 and %d", sum.TrialEndingSoon, sum.TrialEndsAt, soon)
	}
	found := false
	for _, alert := range sum.Alerts {
		if alert.ID == "trial_ending" && alert.Count == 1 && strings.Contains(alert.Detail, formatIn(soon, time.UTC)) {
			found = true
		}
	}
	if !found {
		t.Fatalf("alerts = %+v, want trial_ending naming the earliest end", sum.Alerts)
	}
	if row := getList(t, s, "?q=alice").Items[0]; row.Quota == nil || row.Quota.TrialExpiresAt != soon {
		t.Fatalf("the list row lost the trial end: %+v", row.Quota)
	}
}
