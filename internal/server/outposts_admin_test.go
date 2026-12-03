package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// The console reads an account's device records on demand: the endpoint
// lists them and shows the counts, and removes nothing.
func TestAdminOutpostsScanReadsWithoutDeleting(t *testing.T) {
	var removals atomic.Int32
	tenant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			EventType string `json:"eventType"`
		}
		_ = json.NewDecoder(r.Body).Decode(&envelope)
		seen := time.Now().Add(-3 * time.Hour).UnixMilli()
		w.Header().Set("Content-Type", "application/json")
		switch envelope.EventType {
		case "listOutposts":
			fmt.Fprintf(w, `{"eventResponse":{"listOutpostsResponse":{"items":[
				{"id":"gw-old","name":"Quick2API aaaaaaaaaaaaaaaa","status":"OFFLINE","lastSeenAt":%d,"capabilities":["tool"]},
				{"id":"empty-old","name":"empty-old","status":"OFFLINE","lastSeenAt":%d,"capabilities":[]},
				{"id":"official","name":"device","status":"OFFLINE","lastSeenAt":%d,"capabilities":["tool"]},
				{"id":"gw-online","name":"Quick2API bbbbbbbbbbbbbbbb","status":"ONLINE","lastSeenAt":%d,"capabilities":["tool"]}
			]}}}`, seen, seen, seen, seen)
		case "unregisterOutpost":
			removals.Add(1)
			_, _ = w.Write([]byte(`{"eventResponse":{"unregisterOutpostResponse":{"status":"ok"}}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer tenant.Close()

	accDir := newAccountsDir(t, `{"accounts":[`+skillAccountJSON("a", tenant.URL, "ta", "")+`]}`)
	store, err := auth.NewStore(accDir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	cfg := config.Default()
	cfg.AdminAPIKeys = []string{"sk-admin"}
	cfg.AccountsDir = accDir
	s := New(cfg, store, mgr)

	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-admin")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}

	if w := call(http.MethodGet, "/admin/accounts/outposts", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d, want 405", w.Code)
	}
	if w := call(http.MethodPost, "/admin/accounts/outposts", `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("no id: %d, want 400", w.Code)
	}
	if w := call(http.MethodPost, "/admin/accounts/outposts", `{"id":"nobody"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown account: %d, want 404", w.Code)
	}

	w := call(http.MethodPost, "/admin/accounts/outposts", `{"id":"a"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("scan: %d %s", w.Code, w.Body.String())
	}
	var scan struct {
		Account auth.AccountStatus `json:"account"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &scan); err != nil {
		t.Fatal(err)
	}
	got := scan.Account.Outposts
	if got == nil || got.Total != 4 || got.Online != 1 || got.Gateway != 2 || got.Empty != 1 || got.Official != 1 || got.Removable != 2 {
		t.Fatalf("scan reading = %+v, want 4 records, 1 online, 2 gateway, 1 empty, 1 official, 2 removable", got)
	}
	if n := removals.Load(); n != 0 {
		t.Fatalf("a scan removed %d record(s)", n)
	}

	// The reading stays in the status the console polls.
	var status struct {
		Accounts []auth.AccountStatus `json:"accounts"`
	}
	if err := json.Unmarshal(call(http.MethodGet, "/admin/status", "").Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Accounts) != 1 || status.Accounts[0].Outposts == nil || status.Accounts[0].Outposts.Total != 4 {
		t.Fatalf("status accounts = %+v", status.Accounts)
	}
}
