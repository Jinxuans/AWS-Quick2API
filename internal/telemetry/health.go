package telemetry

import (
	"sort"
	"sync"
	"time"
)

// Health judges the upstream from the requests of the last few minutes.
const (
	healthSpan = 5 * time.Minute
	// A window is judged only from healthMinRequests requests on; fewer say
	// too little to call the upstream degraded.
	healthMinRequests = 10
	// healthErrorRate of server errors (5xx) marks the upstream degraded.
	healthErrorRate = 0.10
)

type healthEvent struct {
	at     time.Time
	status int
	ttftMs int64
}

// HealthWindow keeps the outcome of recent requests.
type HealthWindow struct {
	mu     sync.Mutex
	events []healthEvent
	now    func() time.Time
}

// NewHealthWindow returns an empty window.
func NewHealthWindow() *HealthWindow { return &HealthWindow{now: time.Now} }

// HealthReport summarizes the window.
type HealthReport struct {
	WindowSec int `json:"window_sec"`
	// Requests counts finished requests, departed clients excluded.
	Requests int `json:"requests"`
	// ServerErrors counts 5xx answers; Throttled counts 429s, which mean the
	// pool ran out of quota or connections rather than a failing upstream.
	ServerErrors int     `json:"server_errors"`
	Throttled    int     `json:"throttled"`
	ErrorRate    float64 `json:"error_rate"`
	// First-output latency of requests that produced output.
	TTFTP50Ms int64 `json:"ttft_p50_ms"`
	TTFTP95Ms int64 `json:"ttft_p95_ms"`
	// Status is "ok", "degraded" (server error rate at or over 10% of at
	// least 10 requests) or "idle" (no requests).
	Status string `json:"status"`
}

// Record adds one finished request. A client that left (499) says nothing
// about the upstream and is not counted.
func (h *HealthWindow) Record(httpStatus int, ttftMs int64) {
	if httpStatus == 499 || httpStatus == 0 {
		return
	}
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.trim(now)
	h.events = append(h.events, healthEvent{at: now, status: httpStatus, ttftMs: ttftMs})
}

func (h *HealthWindow) trim(now time.Time) {
	cut := 0
	for cut < len(h.events) && now.Sub(h.events[cut].at) > healthSpan {
		cut++
	}
	if cut > 0 {
		h.events = append(h.events[:0], h.events[cut:]...)
	}
}

// Report summarizes the requests of the last five minutes.
func (h *HealthWindow) Report() HealthReport {
	now := h.now()
	h.mu.Lock()
	h.trim(now)
	events := append([]healthEvent(nil), h.events...)
	h.mu.Unlock()

	report := HealthReport{WindowSec: int(healthSpan / time.Second), Requests: len(events), Status: "idle"}
	var ttfts []int64
	for _, e := range events {
		switch {
		case e.status >= 500:
			report.ServerErrors++
		case e.status == 429:
			report.Throttled++
		}
		if e.ttftMs > 0 {
			ttfts = append(ttfts, e.ttftMs)
		}
	}
	if len(ttfts) > 0 {
		sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
		report.TTFTP50Ms = ttfts[(len(ttfts)-1)/2]
		report.TTFTP95Ms = ttfts[(len(ttfts)-1)*95/100]
	}
	if report.Requests == 0 {
		return report
	}
	report.ErrorRate = float64(report.ServerErrors) / float64(report.Requests)
	report.Status = "ok"
	if report.Requests >= healthMinRequests && report.ErrorRate >= healthErrorRate {
		report.Status = "degraded"
	}
	return report
}
