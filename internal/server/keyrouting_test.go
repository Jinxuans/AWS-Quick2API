package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/models"
	"quick2api/internal/quick"
)

func newRoutingTestServer(t *testing.T) *Server {
	t.Helper()
	dir := newAccountsDir(t, `{"accounts":[
		{"id":"a1","edition":"ENTERPRISE","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c","client_secret":"s","access_token":"at","access_token_expiry":2000000000,"refresh_token":"rt"},
		{"id":"a2","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c","client_secret":"s","access_token":"at","access_token_expiry":2000000000,"refresh_token":"rt"},
		{"id":"a3","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c","client_secret":"s","access_token":"at","access_token_expiry":2000000000,"refresh_token":"rt"},
		{"id":"a4","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","client_id":"c","client_secret":"s","access_token":"at","access_token_expiry":2000000000,"refresh_token":"rt"}
	]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-alpha", "sk-beta", "sk-gamma", "sk-delta", "sk-epsilon"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	return New(cfg, store, mgr)
}

func setRoutingPolicy(t *testing.T, srv *Server, key string, policy map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"id": keyID(key), "action": "set", "policy": policy})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	srv.handleAdminKeyPolicy(w, httptest.NewRequest(http.MethodPost, "/admin/config/key-policy", strings.NewReader(string(body))))
	return w
}

func ctxForKey(key string) context.Context {
	return context.WithValue(context.Background(), apiKeyCtx{}, key)
}

func TestKeyAccountRoutingExclusiveAndSharedSelectors(t *testing.T) {
	srv := newRoutingTestServer(t)

	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"name": "alpha", "account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1"}},
	}); w.Code != http.StatusOK {
		t.Fatalf("alpha fixed: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"name": "beta", "account_routing": map[string]any{"mode": "weighted", "accounts": []string{"a2", "a3"}, "weights": map[string]int{"a2": 3, "a3": 1}},
	}); w.Code != http.StatusOK {
		t.Fatalf("beta weighted: %d %s", w.Code, w.Body.String())
	}
	// Two shared allowlists may name the same account.
	for _, key := range []string{"sk-delta", "sk-epsilon"} {
		if w := setRoutingPolicy(t, srv, key, map[string]any{
			"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a4"}, "shared": true},
		}); w.Code != http.StatusOK {
			t.Fatalf("%s shared fixed: %d %s", key, w.Code, w.Body.String())
		}
	}
	// An exclusive binding cannot steal an account another key already names;
	// a shared allowlist cannot name an account exclusively bound elsewhere.
	if w := setRoutingPolicy(t, srv, "sk-gamma", map[string]any{
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1"}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already selected") {
		t.Fatalf("exclusive conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-gamma", map[string]any{
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1"}, "shared": true},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "exclusively bound") {
		t.Fatalf("shared vs exclusive conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-gamma", map[string]any{
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a4"}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already selected") {
		t.Fatalf("exclusive vs shared conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-gamma", map[string]any{
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"missing"}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "does not exist") {
		t.Fatalf("unknown account: %d %s", w.Code, w.Body.String())
	}

	alphaSel := srv.keyAccountSelector(ctxForKey("sk-alpha"))
	if alphaSel == nil || len(alphaSel.Allowed) != 1 || !alphaSel.Allowed["a1"] || len(alphaSel.Denied) != 0 || len(alphaSel.Weights) != 0 {
		t.Fatalf("alpha selector %+v", alphaSel)
	}
	betaSel := srv.keyAccountSelector(ctxForKey("sk-beta"))
	if betaSel == nil || len(betaSel.Allowed) != 2 || !betaSel.Allowed["a2"] || !betaSel.Allowed["a3"] ||
		betaSel.Weights["a2"] != 3 || betaSel.Weights["a3"] != 1 {
		t.Fatalf("beta selector %+v", betaSel)
	}
	deltaSel := srv.keyAccountSelector(ctxForKey("sk-delta"))
	if deltaSel == nil || len(deltaSel.Allowed) != 1 || !deltaSel.Allowed["a4"] {
		t.Fatalf("delta selector %+v", deltaSel)
	}
	// An unrestricted key and the console pool see a4 (shared) but not the
	// exclusively bound a1/a2/a3.
	for _, ctx := range []context.Context{ctxForKey("sk-gamma"), context.Background()} {
		sel := srv.keyAccountSelector(ctx)
		if sel == nil || sel.Allowed != nil || len(sel.Denied) != 3 || !sel.Denied["a1"] || !sel.Denied["a2"] || !sel.Denied["a3"] || sel.Denied["a4"] {
			t.Fatalf("global selector %+v", sel)
		}
		for range 50 {
			res, err := srv.store.PickAccountPolicy(ctx, auth.PickOptions{Selector: sel})
			if err != nil || res.Account.ID != "a4" {
				t.Fatalf("global pick = %q err=%v, want only shared a4", res.Account.ID, err)
			}
		}
	}
	for _, ctx := range []context.Context{ctxForKey("sk-alpha"), ctxForKey("sk-beta")} {
		sel := srv.keyAccountSelector(ctx)
		for range 40 {
			res, err := srv.store.PickAccountPolicy(ctx, auth.PickOptions{Selector: sel})
			if err != nil || !sel.Permits(res.Account.ID) {
				t.Fatalf("restricted pick outside selector: %q err=%v", res.Account.ID, err)
			}
		}
	}

	// Clearing a rule releases its exclusive accounts immediately.
	if w := httptest.NewRecorder(); true {
		body, _ := json.Marshal(map[string]any{"id": keyID("sk-beta"), "action": "clear"})
		srv.handleAdminKeyPolicy(w, httptest.NewRequest(http.MethodPost, "/admin/config/key-policy", strings.NewReader(string(body))))
		if w.Code != http.StatusOK {
			t.Fatalf("clear beta: %d %s", w.Code, w.Body.String())
		}
	}
	sel := srv.keyAccountSelector(ctxForKey("sk-gamma"))
	if sel == nil || !sel.Permits("a2") || sel.Denied["a2"] || !sel.Denied["a1"] {
		t.Fatalf("selector after clearing beta: %+v", sel)
	}
}

func TestKeyRoutingOptionsAndAccountBindings(t *testing.T) {
	srv := newRoutingTestServer(t)
	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"name": "alpha", "account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1"}},
	}); w.Code != http.StatusOK {
		t.Fatalf("set alpha: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"account_routing": map[string]any{"mode": "weighted", "accounts": []string{"a2", "a3"}, "weights": map[string]int{"a2": 2}},
	}); w.Code != http.StatusOK {
		t.Fatalf("set beta: %d %s", w.Code, w.Body.String())
	}

	srv.store.UpdateQuota("a2", &auth.QuotaInfo{SubscriptionType: "QUICK_PRO", UpdatedAt: time.Now().Unix()})
	w := httptest.NewRecorder()
	srv.handleAdminKeyRoutingOptions(w, httptest.NewRequest(http.MethodGet, "/admin/config/key-routing-options", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("options: %d %s", w.Code, w.Body.String())
	}
	var options struct {
		Accounts []keyRoutingAccountOption `json:"accounts"`
		Models   []keyRoutingModelOption   `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	byID := map[string]keyRoutingAccountOption{}
	for _, a := range options.Accounts {
		byID[a.ID] = a
	}
	if len(byID) != 4 || byID["a1"].ExclusiveKey == nil || byID["a1"].ExclusiveKey.ID != keyID("sk-alpha") ||
		byID["a2"].ExclusiveKey == nil || byID["a2"].ExclusiveKey.ID != keyID("sk-beta") ||
		byID["a3"].ExclusiveKey == nil || byID["a4"].ExclusiveKey != nil {
		t.Fatalf("routing options %+v", options.Accounts)
	}
	if byID["a1"].Edition != "ENTERPRISE" || byID["a2"].Quota == nil || byID["a2"].Quota.SubscriptionType != "QUICK_PRO" {
		t.Fatalf("routing options plan metadata: a1=%+v a2=%+v", byID["a1"], byID["a2"])
	}
	modelKinds := map[string]string{}
	for _, m := range options.Models {
		modelKinds[m.Name] = m.Kind
	}
	for _, want := range []string{"quick-fast", "quick-balanced", "quick-smart"} {
		if modelKinds[want] != "tier" {
			t.Fatalf("routing options model list %+v lacks tier %q", options.Models, want)
		}
	}
	for _, route := range models.Routes() {
		if modelKinds[route.Pattern] != "route" {
			t.Fatalf("routing options model list %+v lacks configured route %q", options.Models, route.Pattern)
		}
	}
	if len(options.Models) > 0 && options.Models[0].Name != "quick-fast" {
		t.Fatalf("routing options should list the three tiers first: %+v", options.Models)
	}
	ids := srv.reservedAccountIDs()
	sort.Strings(ids)
	if strings.Join(ids, ",") != "a1,a2,a3" {
		t.Fatalf("reserved accounts %v", ids)
	}

	// Account list/detail JSON carries the exclusive owner for display.
	w = serve(t, srv, http.MethodGet, "/admin/accounts?page_size=50", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("account list: %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Items []struct {
			ID       string         `json:"id"`
			BoundKey *keyBindingRef `json:"bound_key"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	bound := map[string]string{}
	for _, item := range list.Items {
		if item.BoundKey != nil {
			bound[item.ID] = item.BoundKey.ID
		}
	}
	if bound["a1"] != keyID("sk-alpha") || bound["a2"] != keyID("sk-beta") || bound["a4"] != "" || len(bound) != 3 {
		t.Fatalf("account list bindings %v", bound)
	}
	w = serve(t, srv, http.MethodGet, "/admin/accounts/detail?id=a1", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"bound_key"`) || !strings.Contains(w.Body.String(), keyID("sk-alpha")) {
		t.Fatalf("account detail binding: %d %s", w.Code, w.Body.String())
	}
}

func TestKeyModelRoutingSelectorsReservedAndConflicts(t *testing.T) {
	srv := newRoutingTestServer(t)
	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"name":            "alpha",
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1"}},
		"model_account_routing": []map[string]any{
			{"model": "quick-fast", "mode": "weighted", "accounts": []string{"a2", "a3"}, "weights": map[string]int{"a2": 3, "a3": 1}},
			{"model": "claude-*", "mode": "fixed", "accounts": []string{"a4"}, "shared": true},
		},
	}); w.Code != http.StatusOK {
		t.Fatalf("set alpha model routing: %d %s", w.Code, w.Body.String())
	}

	ids := srv.reservedAccountIDs()
	sort.Strings(ids)
	if strings.Join(ids, ",") != "a1,a2,a3" {
		t.Fatalf("reserved accounts %v, want only exclusive model/default pools", ids)
	}

	fast := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-fast", "quick-fast")
	if fast == nil || len(fast.Allowed) != 2 || !fast.Allowed["a2"] || !fast.Allowed["a3"] || fast.Weights["a2"] != 3 || fast.Weights["a3"] != 1 {
		t.Fatalf("quick-fast selector %+v", fast)
	}
	alias := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "claude-haiku-5.5", "quick-fast")
	if alias == nil || !alias.Permits("a2") || !alias.Permits("a3") || alias.Permits("a1") || alias.Permits("a4") {
		t.Fatalf("canonical model match selector %+v", alias)
	}
	wildcard := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "claude-sonnet-5.5", "quick-balanced")
	if wildcard == nil || len(wildcard.Allowed) != 1 || !wildcard.Allowed["a4"] {
		t.Fatalf("wildcard model match selector %+v", wildcard)
	}
	fallback := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-smart", "quick-smart")
	if fallback == nil || len(fallback.Allowed) != 1 || !fallback.Allowed["a1"] {
		t.Fatalf("default routing fallback selector %+v", fallback)
	}
	global := srv.keyAccountSelectorForModel(context.Background(), "quick-fast", "quick-fast")
	if global == nil || global.Allowed != nil || len(global.Denied) != 3 ||
		!global.Denied["a1"] || !global.Denied["a2"] || !global.Denied["a3"] || global.Denied["a4"] {
		t.Fatalf("global selector %+v", global)
	}
	for range 40 {
		res, err := srv.store.PickAccountPolicy(context.Background(), auth.PickOptions{Selector: fast})
		if err != nil || !fast.Permits(res.Account.ID) {
			t.Fatalf("quick-fast pick = %q err=%v", res.Account.ID, err)
		}
	}

	// Conflicts are checked against every pool, default and per-model alike.
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-balanced", "mode": "fixed", "accounts": []string{"a2"}}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already selected") {
		t.Fatalf("model exclusive conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-balanced", "mode": "fixed", "accounts": []string{"a2"}, "shared": true}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "exclusively bound") {
		t.Fatalf("model shared vs exclusive conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-balanced", "mode": "fixed", "accounts": []string{"a4"}}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already selected") {
		t.Fatalf("model exclusive vs shared conflict: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-balanced", "mode": "fixed", "accounts": []string{"a4"}, "shared": true}},
	}); w.Code != http.StatusOK {
		t.Fatalf("shared model overlap should be allowed: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-balanced", "mode": "fixed", "accounts": []string{"missing"}}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "does not exist") {
		t.Fatalf("unknown model account: %d %s", w.Code, w.Body.String())
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{
			{"model": "Quick-Fast", "mode": "fixed", "accounts": []string{"a4"}},
			{"model": "quick-fast", "mode": "fixed", "accounts": []string{"a4"}},
		},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "more than once") {
		t.Fatalf("duplicate model rules: %d %s", w.Code, w.Body.String())
	}
}

func TestKeyModelOnlyRoutingScopesOtherModels(t *testing.T) {
	srv := newRoutingTestServer(t)
	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"name": "alpha",
		"model_account_routing": []map[string]any{
			{"model": "quick-fast", "mode": "fixed", "accounts": []string{"a1"}},
		},
	}); w.Code != http.StatusOK {
		t.Fatalf("set model-only routing: %d %s", w.Code, w.Body.String())
	}
	ids := srv.reservedAccountIDs()
	if len(ids) != 1 || ids[0] != "a1" {
		t.Fatalf("reserved accounts %v", ids)
	}
	fast := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-fast", "quick-fast")
	if fast == nil || len(fast.Allowed) != 1 || !fast.Allowed["a1"] {
		t.Fatalf("model-only quick-fast selector %+v", fast)
	}
	// An unconfigured model falls back to the default routing, which is
	// unset here: it must not borrow the account exclusive to another model.
	other := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-smart", "quick-smart")
	if other == nil || other.Allowed != nil || !other.Denied["a1"] {
		t.Fatalf("unconfigured model selector %+v", other)
	}
	global := srv.keyAccountSelectorForModel(ctxForKey("sk-gamma"), "quick-smart", "quick-smart")
	if global == nil || !global.Denied["a1"] || global.Permits("a1") {
		t.Fatalf("global selector while only model routing exists: %+v", global)
	}

	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"model_account_routing": []map[string]any{
			{"model": "quick-fast", "mode": "fixed", "accounts": []string{"a1"}},
			{"model": "quick-smart", "mode": "fixed", "accounts": []string{"a2"}},
		},
	}); w.Code != http.StatusOK {
		t.Fatalf("set two model rules: %d %s", w.Code, w.Body.String())
	}
	ids = srv.reservedAccountIDs()
	sort.Strings(ids)
	if strings.Join(ids, ",") != "a1,a2" {
		t.Fatalf("reserved accounts after adding second model rule %v", ids)
	}
	smart := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-smart", "quick-smart")
	if smart == nil || len(smart.Allowed) != 1 || !smart.Allowed["a2"] {
		t.Fatalf("quick-smart selector %+v", smart)
	}
}

func TestKeyFixedBatchRouting(t *testing.T) {
	srv := newRoutingTestServer(t)
	if w := setRoutingPolicy(t, srv, "sk-alpha", map[string]any{
		"name":            "alpha",
		"account_routing": map[string]any{"mode": "fixed", "accounts": []string{"a1", "a2"}},
		"model_account_routing": []map[string]any{
			{"model": "quick-fast", "mode": "fixed", "accounts": []string{"a3", "a4"}},
		},
	}); w.Code != http.StatusOK {
		t.Fatalf("fixed batch routing: %d %s", w.Code, w.Body.String())
	}
	ids := srv.reservedAccountIDs()
	sort.Strings(ids)
	if strings.Join(ids, ",") != "a1,a2,a3,a4" {
		t.Fatalf("fixed batch reserved accounts %v", ids)
	}
	fallback := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-smart", "quick-smart")
	if fallback == nil || len(fallback.Allowed) != 2 || !fallback.Allowed["a1"] || !fallback.Allowed["a2"] || len(fallback.Weights) != 0 {
		t.Fatalf("fixed default batch selector %+v", fallback)
	}
	fast := srv.keyAccountSelectorForModel(ctxForKey("sk-alpha"), "quick-fast", "quick-fast")
	if fast == nil || len(fast.Allowed) != 2 || !fast.Allowed["a3"] || !fast.Allowed["a4"] || len(fast.Weights) != 0 {
		t.Fatalf("fixed model batch selector %+v", fast)
	}
	for range 40 {
		res, err := srv.store.PickAccountPolicy(context.Background(), auth.PickOptions{Selector: fast})
		if err != nil || !fast.Permits(res.Account.ID) {
			t.Fatalf("fixed batch pick = %q err=%v", res.Account.ID, err)
		}
	}
	if w := setRoutingPolicy(t, srv, "sk-beta", map[string]any{
		"model_account_routing": []map[string]any{{"model": "quick-fast", "mode": "fixed", "accounts": []string{"a1", "a3"}}},
	}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "already selected") {
		t.Fatalf("fixed batch conflict: %d %s", w.Code, w.Body.String())
	}
}
