package models

import "testing"

func TestResolveModels(t *testing.T) {
	cases := []struct {
		model     string
		effort    string
		wantOK    bool
		wantID    string
		wantThink string
	}{
		{"quick-fast", "", true, "quick-fast", "off"},
		{"quick-fast", "high", true, "quick-fast", "high"},
		{"quick-balanced", "medium", true, "quick-balanced", "medium"},
		{"quick-smart", "xhigh", true, "quick-smart", "max"},
		{"", "", true, "quick-balanced", "off"},
		// These are not an exact route (the default route is now named
		// claude-opus-5.5 etc.), but still resolve: each contains a family
		// name, caught by the baked-in fallback below.
		{"quick-haiku-5.5", "low", true, "quick-fast", "low"},
		{"quick-opus-5.5", "", true, "quick-smart", "off"},
		{"[quick]-quick-opus-5.5", "medium", true, "quick-smart", "medium"},
		// The default route table's own advertised names, matched exactly.
		{"claude-haiku-5.5", "low", true, "quick-fast", "low"},
		{"claude-sonnet-5.5", "", true, "quick-balanced", "off"},
		// Trailing text like "-max" or "(max)" is no longer a pinning
		// suffix: it's just more characters, so these still resolve
		// through the family-name substring match, but the request's own
		// effort (or "off") decides, not the trailing text. Pinning an
		// exact effort for a name like this is now a model_routes row.
		{"claude-opus-5.5-max", "high", true, "quick-smart", "high"},
		{"claude-sonnet-5-5-high", "", true, "quick-balanced", "off"},
		// Real Anthropic model IDs, with a version suffix no admin could
		// enumerate as an exact route, still resolve through the baked-in
		// family names -- not a configurable route.
		{"[quick]-claude-opus-5-5", "medium", true, "quick-smart", "medium"},
		{"claude-opus-4-5", "", true, "quick-smart", "off"},
		// Efforts above the tier's ceiling are lowered to it.
		{"quick-balanced", "max", true, "quick-balanced", "high"},
		{"claude-sonnet-4-5", "max", true, "quick-balanced", "high"},
		// A tier ID with any trailing text is no longer an exact match,
		// and "fast" is not a family-alias substring, so this now fails.
		{"quick-fast(max)", "", false, "", ""},
		{"unknown-gpt-99", "", false, "", ""},
		{"quick-advanced", "", false, "", ""},
		// Fable (Claude Code's internal id for its toughest-challenge
		// model) is a family alias too, routed to the smart tier.
		{"claude-fable-5", "", true, "quick-smart", "off"},
	}
	for _, tc := range cases {
		got, ok := Resolve(tc.model, tc.effort)
		if ok != tc.wantOK {
			t.Errorf("Resolve(%q, %q) ok=%v, want %v", tc.model, tc.effort, ok, tc.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if got.CanonicalID != tc.wantID || got.ThinkingEffort != tc.wantThink {
			t.Errorf("Resolve(%q, %q) = (%s, %s), want (%s, %s)",
				tc.model, tc.effort, got.CanonicalID, got.ThinkingEffort, tc.wantID, tc.wantThink)
		}
	}
}

func TestBudgetToEffortAndCatalogLookup(t *testing.T) {
	if got := BudgetToEffort(0); got != "off" {
		t.Fatalf("BudgetToEffort(0)=%q, want off", got)
	}
	if got := BudgetToEffort(2048); got != "low" {
		t.Fatalf("BudgetToEffort(2048)=%q, want low", got)
	}
	if got := BudgetToEffort(12000); got != "medium" {
		t.Fatalf("BudgetToEffort(12000)=%q, want medium", got)
	}
	if got := BudgetToEffort(24000); got != "high" {
		t.Fatalf("BudgetToEffort(24000)=%q, want high", got)
	}
	if got := BudgetToEffort(64000); got != "max" {
		t.Fatalf("BudgetToEffort(64000)=%q, want max", got)
	}
	spec, ok := LookupCatalog("quick-smart")
	if !ok || spec.AgentMode != "smart" || !spec.SupportsReasoning {
		t.Fatalf("unexpected catalog spec: %+v ok=%v", spec, ok)
	}
}

func TestValidateRoutesRejectsBadTables(t *testing.T) {
	cases := []struct {
		name string
		rs   []Route
	}{
		{"empty pattern", []Route{{Pattern: " ", Tier: "quick-fast"}}},
		{"unknown tier", []Route{{Pattern: "x", Tier: "quick-advanced"}}},
		{"shadows a tier ID", []Route{{Pattern: "Quick-Fast", Tier: "quick-fast"}}},
		{"bad effort", []Route{{Pattern: "x", Tier: "quick-fast", Effort: "ludicrous"}}},
		{"duplicate pattern", []Route{
			{Pattern: "x", Tier: "quick-fast"},
			{Pattern: "X", Tier: "quick-smart"},
		}},
	}
	for _, tc := range cases {
		if err := ValidateRoutes(tc.rs); err == nil {
			t.Errorf("%s: want an error, got none", tc.name)
		}
	}
	// An empty table is valid: only the tier IDs stay reachable.
	if err := ValidateRoutes(nil); err != nil {
		t.Errorf("empty table should be valid: %v", err)
	}
}

func TestSetRoutesReplacesWhatResolveSees(t *testing.T) {
	defer SetRoutes(DefaultRoutes())

	// An empty table leaves the pre-tier short names unreachable except by
	// their own tier ID; the baked-in family names are untouched by this,
	// since they are not part of the configurable table.
	SetRoutes(nil)
	if _, ok := Resolve("fast", ""); ok {
		t.Fatal("pre-tier short name must not resolve once routes are cleared")
	}
	if _, ok := Resolve("claude-opus-4-5", ""); !ok {
		t.Fatal("the baked-in family name must still resolve, routes or not")
	}
	if got, ok := Resolve("quick-smart", ""); !ok || got.CanonicalID != "quick-smart" {
		t.Fatalf("a tier ID must always resolve: got=%+v ok=%v", got, ok)
	}

	// A custom table takes effect at once.
	SetRoutes([]Route{{Pattern: "gpt-5", Tier: "quick-fast"}})
	got, ok := Resolve("gpt-5", "")
	if !ok || got.CanonicalID != "quick-fast" {
		t.Fatalf("custom route must resolve: got=%+v ok=%v", got, ok)
	}
	if _, ok := Resolve("fast", ""); ok {
		t.Fatal("replacing the table must drop routes not in the new one")
	}

	// Routes() returns a copy: mutating it must not affect the active table.
	rs := Routes()
	rs[0].Tier = "quick-smart"
	if got, _ := Resolve("gpt-5", ""); got.CanonicalID != "quick-fast" {
		t.Fatalf("Routes() must return a copy, resolution changed to %+v", got)
	}
}
