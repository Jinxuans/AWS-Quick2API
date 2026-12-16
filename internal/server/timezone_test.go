package server

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Times the server writes itself follow user_timezone, not the host's zone.
func TestServerWrittenTimesUseUserTimezone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 16, 18, 30, 0, 0, time.UTC).Unix()
	sum := accountsSummary{Total: 10, States: map[string]int{stateAvailable: 9, stateMonthlyQuota: 1}, NextResetAt: at}
	var detail string
	for _, a := range poolAlerts(sum, 0, shanghai) {
		if a.ID == "quota_exhausted" {
			detail = a.Detail
		}
	}
	if !strings.Contains(detail, "2026-12-17 02:30 UTC+08:00") {
		t.Fatalf("quota_exhausted detail = %q, want the Shanghai time with its offset", detail)
	}

	srv := newTestServer(t)
	cfg := *srv.conf()
	cfg.UserTimezone = "Asia/Shanghai"
	srv.cfg.Store(&cfg)
	w := serve(t, srv, http.MethodGet, "/admin/logs/export", "sk-test-admin", "", nil)
	m := regexp.MustCompile(`quick2api-logs-(\d{8}-\d{6})\.zip`).FindStringSubmatch(w.Header().Get("Content-Disposition"))
	if m == nil {
		t.Fatalf("Content-Disposition = %q", w.Header().Get("Content-Disposition"))
	}
	stamp, err := time.ParseInLocation("20060102-150405", m[1], shanghai)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(stamp); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("export named %s, %v from now in Shanghai", m[1], d)
	}
}
