package telemetry

import (
	"testing"
	"time"
)

// The upstream is degraded at a 10% server-error rate over at least 10
// requests; throttling and departed clients do not count against it, and old
// requests leave the window.
func TestHealthWindow(t *testing.T) {
	h := NewHealthWindow()
	now := time.Now()
	h.now = func() time.Time { return now }
	if r := h.Report(); r.Status != "idle" {
		t.Fatalf("empty window = %q", r.Status)
	}
	for range 9 {
		h.Record(200, 900)
	}
	h.Record(429, 0)
	h.Record(499, 0)
	h.Record(502, 0)
	if r := h.Report(); r.Status != "ok" || r.Requests != 11 || r.Throttled != 1 || r.ServerErrors != 1 || r.TTFTP50Ms != 900 {
		t.Fatalf("one 5xx in 11 requests (9%%): %+v", r)
	}
	h.Record(500, 0)
	if r := h.Report(); r.Status != "degraded" || r.ServerErrors != 2 {
		t.Fatalf("two 5xx in 12 requests: %+v", r)
	}
	now = now.Add(6 * time.Minute)
	if r := h.Report(); r.Status != "idle" {
		t.Fatalf("after the window passed: %+v", r)
	}
}
