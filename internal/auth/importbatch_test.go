package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// A brand new account gets ImportedAt stamped once, by UpsertAccounts;
// re-importing (updating) it afterwards must never move that stamp.
func TestUpsertAccountsStampsImportedAtOnceOnly(t *testing.T) {
	dir := t.TempDir()
	before := time.Now().Unix()
	added, _, err := UpsertAccounts(dir, []Account{{ID: "a1", TenantURL: testTenant, AccessToken: "t1"}})
	if err != nil || len(added) != 1 {
		t.Fatalf("UpsertAccounts = %v, %v", added, err)
	}
	after := time.Now().Unix()

	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	got := s.ImportedAt("a1")
	if got < before || got > after {
		t.Fatalf("ImportedAt = %d, want between %d and %d", got, before, after)
	}
	// UpsertAccounts must stamp the new account's file with a real
	// saved_at, not leave it 0, alongside imported_at.
	name := s.files["a1"]
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Runtime struct {
			SavedAt    int64 `json:"saved_at"`
			ImportedAt int64 `json:"imported_at"`
		} `json:"runtime"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Runtime.SavedAt == 0 {
		t.Fatalf("new account's file has saved_at=0: %s", raw)
	}
	if doc.Runtime.ImportedAt != got {
		t.Fatalf("file's imported_at = %d, ImportedAt() = %d", doc.Runtime.ImportedAt, got)
	}

	// Re-importing (an update, matched by ID) must keep that same stamp.
	if _, updated, err := UpsertAccounts(dir, []Account{{ID: "a1", TenantURL: testTenant, AccessToken: "t2"}}); err != nil || len(updated) != 1 {
		t.Fatalf("re-import = %v, %v", updated, err)
	}
	s2, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got2 := s2.ImportedAt("a1"); got2 != got {
		t.Fatalf("ImportedAt changed on update: %d -> %d", got, got2)
	}
	a1, _ := s2.GetAccount("a1")
	if a1.AccessToken != "t2" {
		t.Fatalf("the update itself did not take effect: %+v", a1)
	}
}

// A duplicate new account inside one import batch must not wipe the first
// entry's automatic runtime state when the second entry updates the account
// it just created.
func TestUpsertAccountsDuplicateNewEntryKeepsImportedAt(t *testing.T) {
	dir := t.TempDir()
	before := time.Now().Unix()
	added, updated, err := UpsertAccounts(dir, []Account{
		{Email: "dup@example.com", TenantURL: testTenant, AccessToken: "t1"},
		{Email: "dup@example.com", TenantURL: testTenant, AccessToken: "t2"},
	})
	after := time.Now().Unix()
	if err != nil || len(added) != 1 || len(updated) != 1 {
		t.Fatalf("UpsertAccounts = added %v updated %v err %v, want one add and one update", added, updated, err)
	}
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.ImportedAt(added[0]); got < before || got > after {
		t.Fatalf("ImportedAt after duplicate new entry = %d, want between %d and %d", got, before, after)
	}
	if a, ok := s.GetAccount(added[0]); !ok || a.AccessToken != "t2" {
		t.Fatalf("second entry did not take effect: %+v ok=%v", a, ok)
	}
}

// An account whose file predates ImportedAt (no runtime.imported_at at all)
// stays unknown (0): it is never backfilled from a file's mtime or
// saved_at, and updating it afterwards still leaves it 0.
func TestOldAccountWithoutImportedAtStaysUnknown(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"old1","tenant_url":"`+testTenant+`","access_token":"t1","access_token_expiry":2000000000,
		 "runtime":{"saved_at":1000}}
	]}`)
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.ImportedAt("old1"); got != 0 {
		t.Fatalf("ImportedAt = %d, want 0 (unknown) for a pre-existing account", got)
	}

	if _, updated, err := UpsertAccounts(dir, []Account{{ID: "old1", TenantURL: testTenant, AccessToken: "t2"}}); err != nil || len(updated) != 1 {
		t.Fatalf("update = %v, %v", updated, err)
	}
	s2, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.ImportedAt("old1"); got != 0 {
		t.Fatalf("ImportedAt = %d after update, want it to stay 0", got)
	}
}

// ImportedAt survives a save/restore (FlushState, then a fresh Store over
// the same directory), the same way the rest of RuntimeState does.
func TestImportedAtSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := UpsertAccounts(dir, []Account{{ID: "a1", TenantURL: testTenant, AccessToken: "t1"}}); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	want := s.ImportedAt("a1")
	if want <= 0 {
		t.Fatalf("ImportedAt = %d, want > 0", want)
	}
	// A runtime write unrelated to ImportedAt (a quota reading) must carry
	// it along rather than dropping it.
	s.UpdateQuota("a1", &QuotaInfo{MonthlyUsed: 1, MonthlyLimit: 10})
	if _, err := s.FlushState(); err != nil {
		t.Fatal(err)
	}
	s2, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.ImportedAt("a1"); got != want {
		t.Fatalf("ImportedAt after restart = %d, want %d", got, want)
	}
}

// ImportedAt is a file detail: it never reaches Account or AccountStatus, so
// it is never part of the console's account export or status.
func TestImportedAtNotInAccountOrStatusExport(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := UpsertAccounts(dir, []Account{{ID: "a1", TenantURL: testTenant, AccessToken: "t1"}}); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if s.ImportedAt("a1") <= 0 {
		t.Fatal("expected ImportedAt to be set for the new account")
	}
	for _, a := range s.AccountsSnapshot() {
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "imported_at") {
			t.Errorf("Account carries imported_at: %s", raw)
		}
	}
	for _, st := range s.Statuses() {
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "imported_at") {
			t.Errorf("AccountStatus carries imported_at: %s", raw)
		}
	}
}

// ImportBucket aligns to bucketSec from the Unix epoch and treats a
// non-positive import time or bucket width as "no batch" (0).
func TestImportBucket(t *testing.T) {
	cases := []struct {
		t, bucketSec, want int64
	}{
		{1000, 300, 900},
		{1199, 300, 900},
		{1200, 300, 1200},
		{0, 300, 0},
		{-5, 300, 0},
		{1000, 0, 0},
	}
	for _, c := range cases {
		if got := ImportBucket(c.t, c.bucketSec); got != c.want {
			t.Errorf("ImportBucket(%d, %d) = %d, want %d", c.t, c.bucketSec, got, c.want)
		}
	}
}

// ImportBatchTotals and ImportBatchSamples group accounts by their
// ImportedAt bucket, count only currently auth_state=suspended ones for
// "suspended", never cross buckets, and never count an account whose
// import time is unknown.
func TestImportBatchTotalsGroupsByBucketAndExcludesUnknown(t *testing.T) {
	dir := t.TempDir()
	const bucketSec = 300
	// b1's bucket is [1000000200, 1000000500) (3 accounts, 2 suspended); b2
	// is the later, different bucket [1000003200, 1000003500) (1 account,
	// suspended); "unk" has no recorded import time at all.
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"b1-1","tenant_url":"`+testTenant+`","access_token":"t","auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"b1-2","tenant_url":"`+testTenant+`","access_token":"t","auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"b1-3","tenant_url":"`+testTenant+`","access_token":"t","runtime":{"saved_at":1,"imported_at":1000000299}},
		{"id":"b2-1","tenant_url":"`+testTenant+`","access_token":"t","auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000003200}},
		{"id":"unk","tenant_url":"`+testTenant+`","access_token":"t","auth_state":"suspended"}
	]}`)
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if suspended, total := s.ImportBatchTotals(bucketSec, 1000000250); suspended != 2 || total != 3 {
		t.Fatalf("batch 1 totals = %d/%d, want 2/3", suspended, total)
	}
	if suspended, total := s.ImportBatchTotals(bucketSec, 1000003250); suspended != 1 || total != 1 {
		t.Fatalf("batch 2 totals = %d/%d, want 1/1", suspended, total)
	}
	if suspended, total := s.ImportBatchTotals(bucketSec, 0); suspended != 0 || total != 0 {
		t.Fatalf("unknown import time totals = %d/%d, want 0/0", suspended, total)
	}
	samples := s.ImportBatchSamples(bucketSec, 1000000250, 5)
	if len(samples) != 2 {
		t.Fatalf("samples = %v, want 2 suspended account ids", samples)
	}
	for _, id := range samples {
		if id != "b1-1" && id != "b1-2" {
			t.Errorf("unexpected sample %q", id)
		}
	}
	if samples := s.ImportBatchSamples(bucketSec, 0, 5); samples != nil {
		t.Errorf("unknown import time samples = %v, want nil", samples)
	}
}

// last4 counts runes, not bytes: a non-ASCII account ID must never be cut
// in the middle of a multi-byte character into invalid UTF-8.
func TestLast4IsRuneSafeForNonASCIIAccountIDs(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{"abcdef", "cdef"},
		{"abc", "abc"},
		{"账号测试编号一二三四", "一二三四"},
		{"账号一", "账号一"},
		{"😀😁😂🤣😃", "😁😂🤣😃"},
	}
	for _, c := range cases {
		got := last4(c.id)
		if got != c.want {
			t.Errorf("last4(%q) = %q, want %q", c.id, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("last4(%q) = %q is not valid UTF-8", c.id, got)
		}
	}
}

// ImportBatchSamples must carry that same rune-safe truncation through to
// its result for a non-ASCII account ID.
func TestImportBatchSamplesIsRuneSafeForNonASCIIAccountIDs(t *testing.T) {
	dir := t.TempDir()
	const bucketSec = 300
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"账号测试编号一二三四","tenant_url":"`+testTenant+`","access_token":"t","auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}}
	]}`)
	s, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	samples := s.ImportBatchSamples(bucketSec, 1000000250, 5)
	if len(samples) != 1 || samples[0] != "一二三四" {
		t.Fatalf("samples = %v, want [一二三四]", samples)
	}
	if !utf8.ValidString(samples[0]) {
		t.Errorf("sample %q is not valid UTF-8", samples[0])
	}
}
