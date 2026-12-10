package telemetry

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func sampleRec(account, model string, latency, ttft int64) RequestRecord {
	return RequestRecord{AccountID: account, Model: model, HTTPStatus: 200, Status: "ok",
		LatencyMs: latency, TTFTMs: ttft, InputTokens: 10, OutputTokens: 5}
}

// An account's time is split where its reply starts, per model, and a
// request with no output counts toward the total but has no split.
func TestAccountModelBreakdownSplitsOutputTime(t *testing.T) {
	m := NewMetrics()
	m.Record(sampleRec("a1", "m1", 1000, 400)) // 600 ms of output
	m.Record(sampleRec("a1", "m1", 2000, 500)) // 1500
	m.Record(RequestRecord{AccountID: "a1", Model: "m1", HTTPStatus: 502, Status: "upstream_error", LatencyMs: 300})
	m.Record(sampleRec("a1", "m2", 900, 100)) // 800
	m.Record(sampleRec("a2", "m1", 500, 100)) // 400
	m.Record(sampleRec("a3", "m1", 100, 200)) // first output after the end: no split
	m.Record(RequestRecord{Model: "m1", HTTPStatus: 200, Status: "ok", LatencyMs: 5, Cached: true})

	uses := m.UsageByAccount()
	if len(uses) != 3 || uses[0].AccountID != "a1" || uses[1].AccountID != "a2" || uses[2].AccountID != "a3" {
		t.Fatalf("accounts = %+v, want a1, a2, a3 by output time, none for the cached request", uses)
	}
	a1 := uses[0]
	if a1.Requests != 4 || a1.Errors != 1 || a1.Timed != 3 || a1.TTFTMs != 1000 || a1.OutputMs != 2900 || a1.LatencyMs != 4200 {
		t.Errorf("a1 = %+v", a1.UseStats)
	}
	if a1.AvgLatencyMs != 1050 || a1.AvgTTFTMs != 333 || a1.AvgOutputMs != 966 {
		t.Errorf("a1 averages: latency %d ttft %d output %d, want 1050, 333, 966 (over the 3 timed)", a1.AvgLatencyMs, a1.AvgTTFTMs, a1.AvgOutputMs)
	}
	if len(a1.Models) != 2 || a1.Models[0].Model != "m1" {
		t.Fatalf("a1 models = %+v, want m1 first", a1.Models)
	}
	if m1 := a1.Models[0]; m1.Requests != 3 || m1.Errors != 1 || m1.Timed != 2 || m1.OutputMs != 2100 || m1.AvgOutputMs != 1050 || m1.TotalTokens != 30 {
		t.Errorf("a1/m1 = %+v", m1)
	}
	if a3 := uses[2]; a3.Requests != 1 || a3.Timed != 0 || a3.OutputMs != 0 || a3.LatencyMs != 100 {
		t.Errorf("a3 = %+v, want the request counted without a split", a3.UseStats)
	}
	// The existing account totals say the same.
	for _, acct := range m.Snapshot().ByAccount {
		if acct.AccountID == "a1" && acct.Requests != 4 {
			t.Errorf("by_account a1 = %d requests", acct.Requests)
		}
	}
}

func TestAccountModelBreakdownCapsModelNames(t *testing.T) {
	m := NewMetrics()
	for i := range maxModelsPerAccount + 6 {
		m.Record(sampleRec("a1", fmt.Sprintf("model-%02d", i), 100, 10))
	}
	models := m.UsageByAccount()[0].Models
	if len(models) != maxModelsPerAccount+1 {
		t.Fatalf("%d model rows, want %d (the cap and one for the rest)", len(models), maxModelsPerAccount+1)
	}
	var other ModelUse
	for _, u := range models {
		if u.Model == otherModel {
			other = u
		}
	}
	if other.Requests != 6 {
		t.Errorf("(other) holds %d requests, want 6", other.Requests)
	}
}

// The breakdown survives a restart, a file from before it loads as an empty
// breakdown that starts with the next request, and a reset or a deleted
// account takes it away.
func TestAccountModelBreakdownPersistsAndResets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	m.Record(sampleRec("a1", "m1", 1000, 400))
	m.Record(sampleRec("a2", "m2", 700, 100))
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	m2 := NewMetrics()
	if _, err := m2.Load(path); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.UsageByAccount(), m2.UsageByAccount()) || m.BreakdownSince() == 0 || m.BreakdownSince() != m2.BreakdownSince() {
		t.Fatalf("breakdown changed across a restart:\n%+v\n%+v", m.UsageByAccount(), m2.UsageByAccount())
	}

	m2.DropAccountsExcept(map[string]bool{"a1": true})
	if uses := m2.UsageByAccount(); len(uses) != 1 || uses[0].AccountID != "a1" {
		t.Fatalf("after dropping a2: %+v", uses)
	}
	m2.Reset()
	if len(m2.UsageByAccount()) != 0 || m2.BreakdownSince() != 0 {
		t.Fatal("a reset left the breakdown")
	}

	old := filepath.Join(t.TempDir(), "old.json")
	body := `{"version":1,"saved_at":1,"total":{"requests":3,"success":3,"errors":0,"input_tokens":1,"output_tokens":1,"cache_read_tokens":0,"cache_write_tokens":0,"total_latency_ms":9},"by_model":{},"by_account":{"a1":{"requests":3,"success":3,"errors":0,"input_tokens":1,"output_tokens":1,"cache_read_tokens":0,"cache_write_tokens":0,"total_latency_ms":9}},"hourly":[],"recent":[]}`
	if err := os.WriteFile(old, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m3 := NewMetrics()
	if loaded, err := m3.Load(old); err != nil || !loaded {
		t.Fatalf("old file: loaded=%v err=%v", loaded, err)
	}
	// What the account did before the breakdown existed stays: it is the
	// account's totals, listed as one row with no model.
	old1 := m3.UsageByAccount()
	if len(old1) != 1 || old1[0].Requests != 3 || old1[0].TotalTokens != 2 || len(old1[0].Models) != 1 ||
		!old1[0].Models[0].Legacy || old1[0].Models[0].Model != LegacyModel || old1[0].Models[0].Requests != 3 ||
		old1[0].Timed != 0 || old1[0].AvgLatencyMs != 3 || m3.BreakdownSince() != 0 {
		t.Fatalf("a file from before the breakdown: %+v, since %d", old1, m3.BreakdownSince())
	}
	m3.Record(sampleRec("a1", "m1", 100, 10))
	uses := m3.UsageByAccount()
	if m3.BreakdownSince() == 0 || len(uses) != 1 || uses[0].Requests != 4 || len(uses[0].Models) != 2 {
		t.Fatalf("after the next request: %+v", uses)
	}
	byName := map[string]ModelUse{}
	for _, u := range uses[0].Models {
		byName[u.Model] = u
	}
	if byName["m1"].Requests != 1 || byName[LegacyModel].Requests != 3 || byName[LegacyModel].Timed != 0 {
		t.Fatalf("rows after the next request: %+v", byName)
	}
	if snap := m3.Snapshot().ByAccount; len(snap) != 1 || snap[0].Requests != uses[0].Requests || snap[0].TotalTokens != uses[0].TotalTokens {
		t.Fatalf("the breakdown and the account list disagree: %+v vs %+v", uses[0].UseStats, snap)
	}
}

// Everything the model and account views show is kept per account and model:
// the token kinds, the cost, streams, tool calls and the cache hit rate.
func TestAccountModelBreakdownKeepsCostAndTokenKinds(t *testing.T) {
	m := NewMetrics()
	m.Record(RequestRecord{AccountID: "a1", Model: "m1", Status: "ok", HTTPStatus: 200, LatencyMs: 1000, TTFTMs: 200,
		InputTokens: 100, OutputTokens: 50, CacheReadTokens: 700, CacheWriteTokens: 200, CostUSD: 0.25, Stream: true, ToolCalls: 2})
	m.Record(RequestRecord{AccountID: "a1", Model: "m1", Status: "ok", HTTPStatus: 200, LatencyMs: 500, TTFTMs: 100,
		InputTokens: 100, OutputTokens: 10, CostUSD: 0.0125})
	m.Record(RequestRecord{AccountID: "a1", Model: "m2", Status: "ok", HTTPStatus: 200, LatencyMs: 500, TTFTMs: 100, InputTokens: 7, CostUSD: 1})

	a1 := m.UsageByAccount()[0]
	if a1.CostUSD != 1.2625 || a1.StreamRequests != 1 || a1.ToolCallRequests != 1 {
		t.Errorf("a1 = cost %v, streams %d, tool calls %d, want 1.2625, 1, 1", a1.CostUSD, a1.StreamRequests, a1.ToolCallRequests)
	}
	var m1 ModelUse
	for _, u := range a1.Models {
		if u.Model == "m1" {
			m1 = u
		}
	}
	// prompt = 100+700+200 + 100 = 1100, of which 700 read from the cache.
	if m1.InputTokens != 200 || m1.OutputTokens != 60 || m1.CacheReadTokens != 700 || m1.CacheWriteTokens != 200 || m1.TotalTokens != 1160 {
		t.Errorf("a1/m1 tokens = %+v", m1.UseStats)
	}
	if m1.CostUSD != 0.2625 || m1.CacheHitRatePercent != 63.6 {
		t.Errorf("a1/m1 cost %v, cache hit %v, want 0.2625, 63.6", m1.CostUSD, m1.CacheHitRatePercent)
	}

	// The account's totals agree with the totals the account list has always had.
	for _, acct := range m.Snapshot().ByAccount {
		if acct.AccountID == "a1" && (acct.TotalTokens != a1.TotalTokens || acct.Requests != a1.Requests) {
			t.Errorf("by_account a1 = %+v, breakdown = %+v", acct, a1.UseStats)
		}
	}

	// Cost survives a restart.
	path := filepath.Join(t.TempDir(), "usage.json")
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}
	m2 := NewMetrics()
	if _, err := m2.Load(path); err != nil {
		t.Fatal(err)
	}
	if got := m2.UsageByAccount()[0]; got.CostUSD != 1.2625 || got.StreamRequests != 1 {
		t.Errorf("after a restart: cost %v, streams %d", got.CostUSD, got.StreamRequests)
	}
}
