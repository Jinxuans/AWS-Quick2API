package telemetry

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func recordSome(m *Metrics) {
	now := time.Now().Unix()
	m.Record(RequestRecord{ID: "r1", Timestamp: now, Model: "claude-a", AccountID: "a1", HTTPStatus: 200, Status: "ok",
		InputTokens: 100, OutputTokens: 20, CacheReadTokens: 50, LatencyMs: 800, CostUSD: 0.5, Stream: true, ToolCalls: 2})
	m.Record(RequestRecord{ID: "r2", Timestamp: now, Model: "claude-b", AccountID: "a2", HTTPStatus: 429, Status: "rate_limited", LatencyMs: 100})
	m.Record(RequestRecord{ID: "r3", Timestamp: now, Model: "claude-a", AccountID: "a1", HTTPStatus: 200, Status: "ok",
		InputTokens: 10, OutputTokens: 5, Cached: true, Warm: true})
}

// What the console shows must read back the same after a restart.
func TestUsageStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	recordSome(m)
	m.since = time.Now().Add(-100 * time.Hour)
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}

	m2 := NewMetrics()
	loaded, err := m2.Load(path)
	if err != nil || !loaded {
		t.Fatalf("Load = %v, %v", loaded, err)
	}
	want, got := m.Snapshot(), m2.Snapshot()
	want.StartedAt, want.UptimeSec, got.StartedAt, got.UptimeSec = 0, 0, 0, 0
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("snapshot changed across a restart:\nwant %+v\n got %+v", want, got)
	}
	if got.Totals.Requests != 3 || got.Totals.RateLimited != 1 || got.Totals.ReplyCacheHits != 1 || got.Totals.WarmSpareHits != 1 {
		t.Errorf("totals = %+v", got.Totals)
	}
	if started := m2.startedAt.Unix(); got.CountingSince != m.since.Unix() || got.CountingSince >= started {
		t.Errorf("counting since = %d, want the saved %d, before this start %d", got.CountingSince, m.since.Unix(), started)
	}

	// Counting goes on from the restored numbers.
	m2.Record(RequestRecord{Model: "claude-a", AccountID: "a1", HTTPStatus: 200, Status: "ok"})
	if n := m2.Snapshot().Totals.Requests; n != 4 {
		t.Errorf("requests after one more = %d, want 4", n)
	}

	// A reset starts the count again from now.
	m2.Reset()
	if after := m2.Snapshot().CountingSince; after < m2.startedAt.Unix() {
		t.Errorf("a reset left counting since at %d, want now", after)
	}
}

func TestUsageStateSaveSkipsUnchangedAndRetriesFailures(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	m := NewMetrics()
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("an empty, untouched Metrics wrote a file")
	}

	recordSome(m)
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("an unchanged Metrics saved again")
	}

	// A failed save leaves the changes marked, so the next one writes them.
	m.Record(RequestRecord{Model: "claude-a", HTTPStatus: 200, Status: "ok"})
	blocker := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Save(filepath.Join(blocker, "usage.json")); err == nil {
		t.Fatal("save under a file succeeded")
	}
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("retry did not write: %v", err)
	}
}

func TestUsageStateLoadProblems(t *testing.T) {
	dir := t.TempDir()
	m := NewMetrics()
	recordSome(m)

	if loaded, err := m.Load(filepath.Join(dir, "none.json")); loaded || err != nil {
		t.Errorf("missing file: loaded=%v err=%v", loaded, err)
	}
	if m.Snapshot().Totals.Requests != 3 {
		t.Error("a missing file changed the statistics")
	}

	for name, body := range map[string]string{"torn.json": `{"version":1,"total":`, "future.json": `{"version":99}`} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if loaded, err := m.Load(path); loaded || err == nil {
			t.Errorf("%s: loaded=%v err=%v, want an error", name, loaded, err)
		}
		if m.Snapshot().Totals.Requests != 3 {
			t.Errorf("%s changed the statistics", name)
		}
	}
}

// Hours older than the 48 the console keeps are not brought back, and the
// feed keeps its size limit.
func TestUsageStateLoadPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	m.recentMaxCap = 5
	old := time.Now().Add(-72 * time.Hour).Unix()
	m.Record(RequestRecord{Timestamp: old, Model: "m", HTTPStatus: 200, Status: "ok"})
	for i := range 8 {
		m.Record(RequestRecord{ID: string(rune('a' + i)), Model: "m", HTTPStatus: 200, Status: "ok"})
	}
	// Record prunes as it goes, so plant the old hour the way an old file would hold it.
	m.mu.Lock()
	m.hourly[time.Unix(old, 0).Truncate(time.Hour).Unix()] = &hourAgg{hourUnix: time.Unix(old, 0).Truncate(time.Hour).Unix(), requests: 1}
	m.dirty = true
	m.mu.Unlock()
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}

	m2 := NewMetrics()
	m2.recentMaxCap = 3
	if _, err := m2.Load(path); err != nil {
		t.Fatal(err)
	}
	if len(m2.hourly) != 1 {
		t.Errorf("hourly buckets after load = %d, want only the current hour", len(m2.hourly))
	}
	recent := m2.Snapshot().Recent
	if len(recent) != 3 || recent[0].ID != "h" {
		t.Errorf("recent = %d records, newest %q; want the newest 3, ending at h", len(recent), recent[0].ID)
	}
}

func TestResetAndDropAccountsAreSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	recordSome(m)
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}

	m.DropAccountsExcept(map[string]bool{"a1": true})
	if got := m.Snapshot().ByAccount; len(got) != 1 || got[0].AccountID != "a1" {
		t.Fatalf("by account after drop = %+v", got)
	}
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	m2 := NewMetrics()
	if _, err := m2.Load(path); err != nil || len(m2.Snapshot().ByAccount) != 1 {
		t.Fatalf("dropped account came back: %v %+v", err, m2.Snapshot().ByAccount)
	}

	m.Reset()
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	m3 := NewMetrics()
	if _, err := m3.Load(path); err != nil || m3.Snapshot().Totals.Requests != 0 || len(m3.Snapshot().Recent) != 0 {
		t.Fatalf("a reset did not stick: %v %+v", err, m3.Snapshot().Totals)
	}
}
