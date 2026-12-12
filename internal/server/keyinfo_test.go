package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"quick2api/internal/apikeys"
)

type keyInfoResponse struct {
	Name    *string   `json:"name"`
	Models  *[]string `json:"models"`
	Expires *string   `json:"expires_at"`
	Daily   struct {
		Limit    *int    `json:"limit"`
		Used     int     `json:"used"`
		ResetsAt *string `json:"resets_at"`
	} `json:"daily_requests"`
	Total struct {
		Limit *int64 `json:"limit"`
		Used  int64  `json:"used"`
	} `json:"total_tokens"`
	MaxConcurrent *int `json:"max_concurrent"`
	RPM           *int `json:"rpm"`
	Usage         struct {
		Today keyUsageWindow `json:"today"`
		Month keyUsageWindow `json:"month"`
	} `json:"usage"`
}

// A key without a policy is unlimited: every limit is null and the usage
// counters are real numbers. The key itself never appears in the answer.
func TestKeyInfoUnlimited(t *testing.T) {
	srv := newTestServer(t)
	w := serve(t, srv, http.MethodGet, "/v1/key", "sk-test-secret", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("key info = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk-test-secret") {
		t.Fatalf("the answer echoes the key: %s", w.Body.String())
	}
	var info keyInfoResponse
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Name != nil || info.Models != nil || info.Expires != nil || info.Daily.Limit != nil ||
		info.Total.Limit != nil || info.MaxConcurrent != nil || info.RPM != nil {
		t.Fatalf("unlimited fields are not null: %s", w.Body.String())
	}
	if info.Daily.Used != 0 || info.Total.Used != 0 {
		t.Fatalf("usage = %+v", info)
	}
	if info.Daily.ResetsAt == nil {
		t.Fatal("daily resets_at is missing")
	}
	if _, err := time.Parse(time.RFC3339, *info.Daily.ResetsAt); err != nil {
		t.Fatalf("resets_at %q is not RFC 3339", *info.Daily.ResetsAt)
	}
	if info.Usage.Today.Requests != 0 || info.Usage.Today.Tokens != 0 {
		t.Fatalf("today = %+v", info.Usage.Today)
	}
}

// A policy shows its limits, its used counters and the per-model usage of the
// day and of the month so far.
func TestKeyInfoPolicyAndUsage(t *testing.T) {
	srv := newTestServer(t)
	expires := time.Now().Add(24 * time.Hour).Unix()
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{
		Name: "acme", Models: []string{"quick-smart"}, ExpiresAt: expires,
		DailyRequests: 100, TotalTokens: 1000, MaxConcurrent: 2, RPM: 10,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	today := now.Format("2006-01-02")
	for range 3 {
		if err := srv.keys.Admit("sk-test-secret", true); err != nil {
			t.Fatal(err)
		}
	}
	srv.keys.RecordUsage("sk-test-secret", today, "quick-smart", 10, 2, 3, 5)
	srv.keys.AddTokens("sk-test-secret", 20)

	// A second day of the same month, when the month has one behind it.
	earlier := now.AddDate(0, 0, -1)
	sameMonth := earlier.Format("2006-01") == now.Format("2006-01")
	if sameMonth {
		srv.keys.RecordUsage("sk-test-secret", earlier.Format("2006-01-02"), "quick-smart", 1, 0, 0, 1)
	}

	w := serve(t, srv, http.MethodGet, "/v1/key", "sk-test-secret", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("key info = %d %s", w.Code, w.Body.String())
	}
	var info keyInfoResponse
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Name == nil || *info.Name != "acme" || info.Models == nil || len(*info.Models) != 1 || (*info.Models)[0] != "quick-smart" {
		t.Fatalf("name/models = %s", w.Body.String())
	}
	if info.Expires == nil {
		t.Fatal("expires_at is null")
	}
	if info.Daily.Limit == nil || *info.Daily.Limit != 100 || info.Daily.Used != 3 {
		t.Fatalf("daily = %+v", info.Daily)
	}
	if info.Total.Limit == nil || *info.Total.Limit != 1000 || info.Total.Used != 20 {
		t.Fatalf("total = %+v", info.Total)
	}
	if info.MaxConcurrent == nil || *info.MaxConcurrent != 2 || info.RPM == nil || *info.RPM != 10 {
		t.Fatalf("concurrency/rpm = %s", w.Body.String())
	}
	if info.Usage.Today.Requests != 1 || info.Usage.Today.Input != 10 || info.Usage.Today.CacheRead != 2 ||
		info.Usage.Today.CacheWrite != 3 || info.Usage.Today.Output != 5 || info.Usage.Today.Tokens != 20 {
		t.Fatalf("today = %+v", info.Usage.Today)
	}
	wantMonth := 1
	if sameMonth {
		wantMonth = 2
	}
	if info.Usage.Month.Requests != wantMonth {
		t.Fatalf("month = %+v, want %d requests", info.Usage.Month, wantMonth)
	}
	if !sameMonth && info.Usage.Month.Tokens != 20 {
		t.Fatalf("month tokens = %d, want 20", info.Usage.Month.Tokens)
	}
}

// The endpoint answers only GET and only to a listed key.
func TestKeyInfoAuthAndMethod(t *testing.T) {
	srv := newTestServer(t)
	if w := serve(t, srv, http.MethodPost, "/v1/key", "sk-test-secret", "", nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST = %d %s", w.Code, w.Body.String())
	}
	if w := serve(t, srv, http.MethodGet, "/v1/key", "sk-wrong", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key = %d %s", w.Code, w.Body.String())
	}
}
