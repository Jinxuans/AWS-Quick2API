package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/telemetry"
)

func usageGet(srv *Server, path string, header func(*http.Request)) (int, []byte) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if header != nil {
		header(req)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func asAdmin(r *http.Request) { r.Header.Set("Authorization", "Bearer sk-test-admin") }

type accountsReply struct {
	Total          int      `json:"total"`
	Models         []string `json:"models"`
	BreakdownSince int64    `json:"breakdown_since"`
	Accounts       []struct {
		AccountID string `json:"account_id"`
		Requests  int64  `json:"requests"`
		OutputMs  int64  `json:"output_ms"`
		Models    []struct {
			Model    string `json:"model"`
			OutputMs int64  `json:"output_ms"`
		} `json:"models"`
	} `json:"accounts"`
}

func decodeAccounts(t *testing.T, srv *Server, path string) accountsReply {
	t.Helper()
	code, body := usageGet(srv, path, asAdmin)
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, code, body)
	}
	var out accountsReply
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAdminUsageAccountsListsEachAccountsModels(t *testing.T) {
	srv := newTestServer(t) // holds the account "t1"
	srv.metrics.Record(telemetry.RequestRecord{AccountID: "t1", Model: "quick-fast", Status: "ok", HTTPStatus: 200, LatencyMs: 3000, TTFTMs: 1000})
	srv.metrics.Record(telemetry.RequestRecord{AccountID: "t1", Model: "quick-smart", Status: "ok", HTTPStatus: 200, LatencyMs: 900, TTFTMs: 400})
	srv.metrics.Record(telemetry.RequestRecord{AccountID: "gone", Model: "quick-fast", Status: "ok", HTTPStatus: 200, LatencyMs: 500, TTFTMs: 100})

	all := decodeAccounts(t, srv, "/admin/usage/accounts")
	if all.Total != 2 || len(all.Accounts) != 2 || all.Accounts[0].AccountID != "t1" || all.Accounts[0].OutputMs != 2500 {
		t.Fatalf("accounts = %+v, want t1 first with 2500 ms of output", all)
	}
	if len(all.Accounts[0].Models) != 2 || all.Accounts[0].Models[0].Model != "quick-fast" || all.Accounts[0].Models[0].OutputMs != 2000 {
		t.Fatalf("t1 models = %+v", all.Accounts[0].Models)
	}
	if len(all.Models) != 2 || all.Models[0] != "quick-fast" || all.BreakdownSince == 0 {
		t.Fatalf("models = %v, breakdown since %d", all.Models, all.BreakdownSince)
	}

	if got := decodeAccounts(t, srv, "/admin/usage/accounts?account_id=gone"); got.Total != 1 || got.Accounts[0].AccountID != "gone" {
		t.Errorf("account_id filter = %+v", got)
	}
	if got := decodeAccounts(t, srv, "/admin/usage/accounts?q=NOPE"); got.Total != 0 || got.Accounts == nil {
		t.Errorf("q matching nothing = %+v, want an empty list", got)
	}
	if got := decodeAccounts(t, srv, "/admin/usage/accounts?limit=1"); got.Total != 2 || len(got.Accounts) != 1 {
		t.Errorf("limit = %+v, want 1 of 2", got)
	}
	if got := decodeAccounts(t, srv, "/admin/usage/accounts?sort=requests"); got.Accounts[0].AccountID != "t1" || got.Accounts[0].Requests != 2 {
		t.Errorf("sort by requests = %+v", got)
	}
}

func TestAdminUsageEndpointsNeedAnAdmin(t *testing.T) {
	srv := newTestServer(t)
	for _, path := range []string{"/admin/usage/accounts", "/admin/usage/reconcile"} {
		if code, _ := usageGet(srv, path, nil); code != http.StatusUnauthorized {
			t.Errorf("%s without credentials: %d, want 401", path, code)
		}
		// Inference keys are handed to API clients and must not read the pool.
		if code, _ := usageGet(srv, path, func(r *http.Request) { r.Header.Set("Authorization", "Bearer sk-test-secret") }); code != http.StatusUnauthorized {
			t.Errorf("%s with an inference key: %d, want 401", path, code)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		asAdmin(req)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d, want 405", path, w.Code)
		}
	}
}

// A quota reading the store records reaches the comparison: the second
// reading shows 10 more units, and the two attempts in between, predicted at
// 5 units each, are the window.
func TestAdminUsageReconcileFollowsTheStoresQuotaReadings(t *testing.T) {
	srv := newTestServer(t)
	now := time.Now().Unix()
	resets := now + 10*86400
	reading := func(used int, at int64) *auth.QuotaInfo {
		return &auth.QuotaInfo{MonthlyUsed: used, MonthlyLimit: 600, MonthlyResetsAt: resets, UpdatedAt: at}
	}
	srv.store.UpdateQuota("t1", reading(100, now-600))
	for range 2 { // 600 s of reply after the first text: 300 s, 5 units
		srv.metrics.RecordQuotaLoad(telemetry.QuotaLoad{Account: "t1", Model: "quick-fast", At: now - 300, StreamMs: 600_000})
	}
	srv.store.UpdateQuota("t1", reading(110, now))
	srv.store.UpdateQuota("ghost", reading(5, now)) // not an account of the store

	code, body := usageGet(srv, "/admin/usage/reconcile", asAdmin)
	if code != http.StatusOK {
		t.Fatalf("reconcile: %d %s", code, body)
	}
	var out struct {
		MinWindows int `json:"min_windows"`
		Total      int `json:"total"`
		Monthly    struct {
			Accounts int   `json:"accounts"`
			Windows  int64 `json:"windows"`
			Units    int64 `json:"units"`
		} `json:"monthly"`
		Model struct {
			Monthly struct {
				SecPerUnit float64 `json:"sec_per_unit"`
			} `json:"monthly"`
		} `json:"model"`
		Models []struct {
			Model string `json:"model"`
		} `json:"models"`
		Accounts []struct {
			AccountID string `json:"account_id"`
			Monthly   struct {
				Windows        int64   `json:"windows"`
				Units          int64   `json:"units"`
				PredictedUnits float64 `json:"predicted_units"`
				Ratio          float64 `json:"ratio"`
				Enough         bool    `json:"enough"`
			} `json:"monthly"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 1 || len(out.Accounts) != 1 || out.Accounts[0].AccountID != "t1" {
		t.Fatalf("accounts = %+v, want only t1", out.Accounts)
	}
	k := out.Accounts[0].Monthly
	if k.Windows != 1 || k.Units != 10 || k.PredictedUnits != 10 || k.Ratio != 1 || k.Enough || out.MinWindows != 3 {
		t.Fatalf("t1 monthly = %+v, min windows %d; want 1 window, 10 units against 10 predicted", k, out.MinWindows)
	}
	if out.Model.Monthly.SecPerUnit != 60 {
		t.Fatalf("model = %+v, want the coefficients for the console", out.Model)
	}
	if out.Monthly.Accounts != 1 || out.Monthly.Windows != 1 || len(out.Models) != 1 || out.Models[0].Model != "quick-fast" {
		t.Fatalf("summary = %+v, models %+v", out.Monthly, out.Models)
	}

	// Narrowing the list leaves the summary alone.
	_, body = usageGet(srv, "/admin/usage/reconcile?q=nobody", asAdmin)
	var narrowed struct {
		Total    int   `json:"total"`
		Accounts []any `json:"accounts"`
		Monthly  struct {
			Windows int64 `json:"windows"`
		} `json:"monthly"`
	}
	if err := json.Unmarshal(body, &narrowed); err != nil {
		t.Fatal(err)
	}
	if narrowed.Total != 0 || narrowed.Accounts == nil || len(narrowed.Accounts) != 0 || narrowed.Monthly.Windows != 1 {
		t.Fatalf("narrowed = %+v", narrowed)
	}
}
