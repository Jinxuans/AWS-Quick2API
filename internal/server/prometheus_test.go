package server

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// The metrics endpoint takes the configured bearer token or administrator
// credentials; with no token, inference keys still cannot read it.
func TestMetricsAuthMatrix(t *testing.T) {
	srv := newTestServer(t)
	for _, tc := range []struct {
		name   string
		token  string
		key    string
		status int
	}{
		{"no auth", "metrics-secret", "", http.StatusUnauthorized},
		{"wrong token", "metrics-secret", "wrong", http.StatusUnauthorized},
		{"inference key", "metrics-secret", "sk-test-secret", http.StatusUnauthorized},
		{"token", "metrics-secret", "metrics-secret", http.StatusOK},
		{"admin key", "metrics-secret", "sk-test-admin", http.StatusOK},
		{"no token, inference", "", "sk-test-secret", http.StatusUnauthorized},
		{"no token, admin", "", "sk-test-admin", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv.conf().MetricsToken = tc.token
			w := serve(t, srv, http.MethodGet, "/metrics", tc.key, "", nil)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
		})
	}
}

// metricSample returns the value of the first line starting with prefix.
func metricSample(t *testing.T, body, prefix string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				t.Fatalf("malformed sample %q", line)
			}
			value, err := strconv.ParseFloat(fields[len(fields)-1], 64)
			if err != nil {
				t.Fatalf("sample %q: %v", line, err)
			}
			return value
		}
	}
	t.Fatalf("no sample with prefix %q", prefix)
	return 0
}

// The exposition is valid: HELP/TYPE lines, cumulative buckets ending at
// +Inf, _sum/_count, and counters that grow with traffic.
func TestMetricsExposition(t *testing.T) {
	srv := requestIDStub(t)
	chat := `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`
	for range 2 {
		if w := serve(t, srv, http.MethodPost, "/v1/chat/completions", "sk-test", chat, nil); w.Code != http.StatusOK {
			t.Fatalf("chat = %d %s", w.Code, w.Body.String())
		}
	}
	srv.prom.countAlert("pool_low")
	w := serve(t, srv, http.MethodGet, "/metrics", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics = %d %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# HELP quick2api_build_info",
		"# TYPE quick2api_build_info gauge",
		"# TYPE quick2api_requests_total counter",
		"# TYPE quick2api_request_duration_seconds histogram",
		"# TYPE quick2api_ttft_seconds histogram",
		"# TYPE quick2api_tokens_total counter",
		"# TYPE quick2api_accounts gauge",
		"# TYPE quick2api_connections_active gauge",
		"# TYPE quick2api_capacity_monthly_units_left gauge",
		"# TYPE quick2api_alerts_sent_total counter",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in exposition", want)
		}
	}
	if got := metricSample(t, body, `quick2api_requests_total{code="ok",model="quick-fast",protocol="chat",status="200"}`); got != 2 {
		t.Fatalf("chat requests = %v, want 2", got)
	}
	if got := metricSample(t, body, `quick2api_tokens_total{kind="input",model="quick-fast"}`); got <= 0 {
		t.Fatalf("input tokens = %v", got)
	}
	if got := metricSample(t, body, `quick2api_alerts_sent_total{event="pool_low"}`); got != 1 {
		t.Fatalf("alerts = %v, want 1", got)
	}
	if !strings.Contains(body, "quick2api_build_info{") || !strings.Contains(body, "} 1\n") {
		t.Fatalf("build_info sample missing: %s", body)
	}
	if !strings.Contains(body, `quick2api_capacity_monthly_units_left `) {
		t.Fatal("capacity monthly units missing")
	}
	if strings.Contains(body, "\nquick2api_capacity_runway_hours ") {
		t.Fatal("runway sample emitted while unknown")
	}

	// Buckets are cumulative, end at +Inf and agree with _count; _sum exists.
	count := metricSample(t, body, `quick2api_request_duration_seconds_count{protocol="chat"}`)
	if count != 2 {
		t.Fatalf("duration count = %v, want 2", count)
	}
	metricSample(t, body, `quick2api_request_duration_seconds_sum{protocol="chat"}`)
	var previous float64
	buckets := 0
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, `quick2api_request_duration_seconds_bucket{protocol="chat",le=`) {
			continue
		}
		buckets++
		value := metricSample(t, body, line[:strings.LastIndex(line, "}")+1])
		if value < previous {
			t.Fatalf("bucket values not cumulative: %v after %v", value, previous)
		}
		previous = value
		if strings.Contains(line, `le="+Inf"`) && value != count {
			t.Fatalf("+Inf bucket = %v, count = %v", value, count)
		}
	}
	if buckets != len(promDurationBuckets)+1 {
		t.Fatalf("buckets = %d, want %d", buckets, len(promDurationBuckets)+1)
	}
}

// Label values are escaped and bounded.
func TestPrometheusLabelHelpers(t *testing.T) {
	if got := promEscape("a\"b\\c\n"); got != `a\"b\\c\n` {
		t.Fatalf("escape = %q", got)
	}
	long := strings.Repeat("x", promMaxLabel+20)
	if got := promLabel(long); len(got) != promMaxLabel {
		t.Fatalf("label length = %d, want %d", len(got), promMaxLabel)
	}
	if got := promLabel("quick-fast/../x y"); strings.ContainsAny(got, "/ ") {
		t.Fatalf("unsafe label %q", got)
	}
}
