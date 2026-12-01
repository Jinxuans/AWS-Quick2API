package telemetry

import "testing"

// A reply served from the reply cache is a request that succeeded, but it
// says nothing about how long Quick takes: its latency stays out of the
// average, and it holds no tokens.
func TestCachedRequestsCountButDoNotSkewLatency(t *testing.T) {
	m := NewMetrics()
	m.Record(RequestRecord{ID: "a", Model: "quick-opus-5.5", Status: "ok", HTTPStatus: 200, LatencyMs: 8000, InputTokens: 100, OutputTokens: 20})
	m.Record(RequestRecord{ID: "b", Model: "quick-opus-5.5", Status: "ok", HTTPStatus: 200, LatencyMs: 4000})
	for range 5 {
		m.Record(RequestRecord{ID: "c", Model: "quick-opus-5.5", Status: "ok", HTTPStatus: 200, LatencyMs: 1, Cached: true})
	}

	snap := m.Snapshot()
	totals := snap.Totals
	if totals.Requests != 7 || totals.Success != 7 || totals.Errors != 0 || totals.ReplyCacheHits != 5 {
		t.Fatalf("totals = %+v, want 7 requests, 7 successes and 5 reply cache hits", totals)
	}
	if totals.AvgLatencyMs != 6000 {
		t.Fatalf("average latency %d ms, want 6000: the two requests Quick answered", totals.AvgLatencyMs)
	}
	if totals.InputTokens != 100 || totals.OutputTokens != 20 {
		t.Fatalf("tokens %d in / %d out, want the upstream request's only", totals.InputTokens, totals.OutputTokens)
	}
	if len(snap.ByModel) != 1 || snap.ByModel[0].AvgLatencyMs != 6000 || snap.ByModel[0].Requests != 7 {
		t.Fatalf("by model = %+v", snap.ByModel)
	}
	if !snap.Recent[0].Cached || snap.Recent[len(snap.Recent)-1].Cached {
		t.Fatalf("recent feed lost the cached marker: %+v", snap.Recent)
	}
}
