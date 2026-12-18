package config

import (
	"strings"
	"testing"

	"quick2api/internal/models"
)

// An existing config.yaml naming nothing about model routes must parse to
// exactly the gateway's built-in table: an upgrade changes no behavior until
// an admin opens the editor.
func TestParseSeedsDefaultModelRoutes(t *testing.T) {
	cfg, err := Parse([]byte("listen_addrs: [\"127.0.0.1:0\"]\n"), "test")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := models.DefaultRoutes()
	if len(cfg.ModelRoutes) != len(want) {
		t.Fatalf("ModelRoutes = %+v, want the %d built-in routes", cfg.ModelRoutes, len(want))
	}
	for i := range want {
		if cfg.ModelRoutes[i] != want[i] {
			t.Fatalf("ModelRoutes[%d] = %+v, want %+v", i, cfg.ModelRoutes[i], want[i])
		}
	}
}

// An admin who explicitly empties the table gets exactly that: only the
// three tier IDs stay reachable, not the built-in table re-seeded underneath.
func TestParseKeepsAnExplicitlyEmptyModelRoutes(t *testing.T) {
	cfg, err := Parse([]byte("model_routes: []\n"), "test")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.ModelRoutes) != 0 {
		t.Fatalf("ModelRoutes = %+v, want it to stay empty", cfg.ModelRoutes)
	}
}

// A route table naming an unknown tier is rejected at load, not silently
// dropped or left to fail obscurely on the first request that hits it.
func TestParseRejectsInvalidModelRoutes(t *testing.T) {
	data := []byte("model_routes:\n  - pattern: gpt-5\n    tier: quick-nonexistent\n")
	_, err := Parse(data, "test")
	if err == nil || !strings.Contains(err.Error(), "model_routes") {
		t.Fatalf("Parse err = %v, want a model_routes error", err)
	}
}

// A round trip through SetFields -- the console's write path -- keeps a
// custom table intact, including a pinned effort.
func TestSetFieldsRendersModelRoutes(t *testing.T) {
	routes := []models.Route{
		{Pattern: "gpt-5", Tier: "quick-smart", Effort: "max"},
		{Pattern: "mini", Tier: "quick-fast"},
	}
	out, err := SetFields([]byte("listen_addrs: [\"127.0.0.1:0\"]\n"), map[string]any{"model_routes": routes})
	if err != nil {
		t.Fatalf("SetFields: %v", err)
	}
	cfg, err := Parse(out, "test")
	if err != nil {
		t.Fatalf("re-parse written config: %v\n--- file ---\n%s", err, out)
	}
	if len(cfg.ModelRoutes) != 2 || cfg.ModelRoutes[0] != routes[0] || cfg.ModelRoutes[1] != routes[1] {
		t.Fatalf("ModelRoutes after round trip = %+v, want %+v", cfg.ModelRoutes, routes)
	}
}
