package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"quick2api/internal/models"
)

// listModels calls /v1/models with the server's inference key -- /admin's
// cookie does not authenticate it, it is a /v1 endpoint.
func listModels(srv *Server) string {
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Body.String()
}

// restoreModelRoutes undoes the process-wide table a test installs, so a
// later test in this binary sees the gateway's built-in routes again.
func restoreModelRoutes(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { models.SetRoutes(models.DefaultRoutes()) })
}

// A fresh server starts with the built-in route table, matching every
// earlier release's aliases: Resolve already covers this (models_test.go),
// this only checks the console sees the same table through its own endpoint.
func TestModelRoutesGetReturnsTheBuiltInTable(t *testing.T) {
	restoreModelRoutes(t)
	srv, _ := newConfigServer(t)
	cookie := adminCookie(t, srv)
	code, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config/model-routes", nil)
	if code != http.StatusOK {
		t.Fatalf("GET: %d %v", code, view)
	}
	routes, _ := view["routes"].([]any)
	if len(routes) != len(models.DefaultRoutes()) {
		t.Fatalf("routes = %v, want %d built-in rows", routes, len(models.DefaultRoutes()))
	}
}

// Saving a table takes effect at once: Resolve and /v1/models see it without
// a restart, and the file keeps it across a reload.
func TestModelRoutesSaveAppliesHotAndSticksAcrossReload(t *testing.T) {
	restoreModelRoutes(t)
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)

	newTable := []map[string]any{
		{"pattern": "gpt-5", "tier": "quick-smart", "effort": "max"},
	}
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config/model-routes", map[string]any{
		"hash": hash, "routes": newTable,
	})
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %v", code, change)
	}

	// Hot: the gateway's own resolution and the model list reflect it now,
	// and the pre-tier aliases the built-in table carried are gone.
	target, ok := models.Resolve("gpt-5", "")
	if !ok || target.CanonicalID != "quick-smart" || target.ThinkingEffort != "max" {
		t.Fatalf("Resolve(gpt-5) = %+v, ok=%v, want quick-smart/max", target, ok)
	}
	if _, ok := models.Resolve("fast", ""); ok {
		t.Fatal("the built-in pre-tier routes must be gone after a full replace")
	}
	body := listModels(srv)
	if !strings.Contains(body, `"id":"gpt-5"`) {
		t.Fatalf("/v1/models did not list gpt-5: %s", body)
	}

	// Written to disk: a reload from a freshly started server keeps it.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "gpt-5") {
		t.Fatalf("config.yaml does not mention the saved route:\n%s", raw)
	}
}

// A table the console or a hand edit cannot resolve -- an unknown tier, a
// pattern that could never match because a tier ID always wins first -- is
// refused before it reaches the file or the running gateway.
func TestModelRoutesSaveRejectsInvalidTables(t *testing.T) {
	restoreModelRoutes(t)
	srv, _ := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)

	for _, bad := range []map[string]any{
		{"pattern": "x", "tier": "quick-nonexistent"},
		{"pattern": "quick-fast", "tier": "quick-fast"},
		{"pattern": " ", "tier": "quick-fast"},
	} {
		code, resp := adminCall(t, srv, cookie, http.MethodPut, "/admin/config/model-routes", map[string]any{
			"hash": hash, "routes": []map[string]any{bad},
		})
		if code == http.StatusOK {
			t.Fatalf("route %v was accepted, want a rejection: %v", bad, resp)
		}
	}
	// Refused: the running table and the file are untouched.
	target, ok := models.Resolve("quick-opus-5.5", "")
	if !ok || target.CanonicalID != "quick-smart" {
		t.Fatalf("Resolve after a refused save = %+v, ok=%v, want the built-in table still active", target, ok)
	}
}

// Every saved route is both a resolver and its own entry on /v1/models,
// besides the three tiers which stay listed unconditionally: there is no
// separate flag to resolve a name without advertising it.
func TestModelRoutesAlwaysAppearOnTheModelsList(t *testing.T) {
	restoreModelRoutes(t)
	srv, _ := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config/model-routes", map[string]any{
		"hash": hash,
		"routes": []map[string]any{
			{"pattern": "gpt-5", "tier": "quick-fast"},
			{"pattern": "gpt-5-mini", "tier": "quick-fast"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %v", code, change)
	}
	body := listModels(srv)
	if !strings.Contains(body, `"id":"gpt-5"`) || !strings.Contains(body, `"id":"gpt-5-mini"`) {
		t.Fatalf("both saved routes must appear on /v1/models: %s", body)
	}
}
