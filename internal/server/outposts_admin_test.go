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

// newOutpostsServer is a console over one account whose tenant lists four
// device records, two of them dead (an old gateway device and an empty
// one), and counts the removals it is asked for.
func newOutpostsServer(t *testing.T) (s *Server, mgr *quick.Manager, removals *atomic.Int32, call func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	removals = new(atomic.Int32)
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
	t.Cleanup(tenant.Close)

	accDir := newAccountsDir(t, `{"accounts":[`+skillAccountJSON("a", tenant.URL, "ta", "")+`]}`)
	store, err := auth.NewStore(accDir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err = quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	cfg := config.Default()
	cfg.AdminAPIKeys = []string{"sk-admin"}
	cfg.AccountsDir = accDir
	s = New(cfg, store, mgr)

	call = func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-admin")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	return s, mgr, removals, call
}

// The console reads an account's device records on demand: the endpoint
// lists them and shows the counts, and removes nothing.
func TestAdminOutpostsScanReadsWithoutDeleting(t *testing.T) {
	_, _, removals, call := newOutpostsServer(t)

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

// "Clean now" answers at once, refuses a second caller while it works, and
// removes the dead records even though the periodic cleanup is set to only
// count them.
func TestAdminOutpostsCleanStartsInBackground(t *testing.T) {
	_, mgr, removals, call := newOutpostsServer(t)
	mgr.SetOutpostCleanupDryRun(true)

	if w := call(http.MethodGet, "/admin/accounts/outposts/clean", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d, want 405", w.Code)
	}
	if w := call(http.MethodPost, "/admin/accounts/outposts/clean", `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("no id: %d, want 400", w.Code)
	}
	if w := call(http.MethodPost, "/admin/accounts/outposts/clean", `{"id":"nobody"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown account: %d, want 404", w.Code)
	}

	w := call(http.MethodPost, "/admin/accounts/outposts/clean", `{"id":"a"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s, want 202", w.Code, w.Body.String())
	}
	var started struct {
		Status  string             `json:"status"`
		Account auth.AccountStatus `json:"account"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.Status != "started" || !started.Account.OutpostsBusy {
		t.Fatalf("start answer = %+v, want started and busy", started)
	}

	// While it works, neither another cleanup nor a read gets in.
	if w := call(http.MethodPost, "/admin/accounts/outposts/clean", `{"id":"a"}`); w.Code != http.StatusConflict {
		t.Fatalf("second start: %d, want 409", w.Code)
	}
	if w := call(http.MethodPost, "/admin/accounts/outposts", `{"id":"a"}`); w.Code != http.StatusConflict {
		t.Fatalf("scan while cleaning: %d, want 409", w.Code)
	}

	// Two removals, a second apart.
	deadline := time.Now().Add(15 * time.Second)
	var last auth.AccountStatus
	for time.Now().Before(deadline) {
		var detail struct {
			Account auth.AccountStatus `json:"account"`
		}
		if err := json.Unmarshal(call(http.MethodGet, "/admin/accounts/detail?id=a", "").Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if last = detail.Account; !last.OutpostsBusy {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if last.OutpostsBusy {
		t.Fatal("the cleanup never ended")
	}
	if n := removals.Load(); n != 2 {
		t.Fatalf("removed %d records, want the 2 dead ones", n)
	}
	if last.Outposts == nil || last.Outposts.Removed != 2 || last.Outposts.Total != 2 {
		t.Fatalf("reading after the cleanup = %+v, want 2 removed and 2 left", last.Outposts)
	}
}

// The accounts list's bulk action starts the cleanup for every account it
// can, in the background, and says how many it could not: unknown accounts
// and accounts already being cleaned.
func TestAdminBulkCleanOutposts(t *testing.T) {
	_, _, removals, call := newOutpostsServer(t)

	bulk := func(body string) (int, map[string]any) {
		w := call(http.MethodPost, "/admin/accounts/bulk", body)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	if code, _ := bulk(`{"action":"clean-outposts"}`); code != http.StatusBadRequest {
		t.Fatalf("no ids or filter: %d, want 400", code)
	}

	code, out := bulk(`{"action":"clean-outposts","ids":["a","nobody"]}`)
	if code != http.StatusAccepted || out["status"] != "started" || out["requested"] != float64(2) ||
		out["succeeded"] != float64(1) || out["unusable"] != float64(1) || out["skipped"] != float64(1) {
		t.Fatalf("start: %d %v, want 202, 1 started and 1 unusable", code, out)
	}
	code, out = bulk(`{"action":"clean-outposts","ids":["a"]}`)
	if code != http.StatusAccepted || out["succeeded"] != float64(0) || out["busy"] != float64(1) {
		t.Fatalf("second start: %d %v, want nothing started and 1 busy", code, out)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var detail struct {
			Account auth.AccountStatus `json:"account"`
		}
		if err := json.Unmarshal(call(http.MethodGet, "/admin/accounts/detail?id=a", "").Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		if !detail.Account.OutpostsBusy {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := removals.Load(); n != 2 {
		t.Fatalf("removed %d records, want the 2 dead ones", n)
	}
}
