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
		// Pinned effort beats the request parameter.
		{"quick-smart(max)", "high", true, "quick-smart", "max"},
		{"quick-smart-low", "high", true, "quick-smart", "low"},
		{"quick-opus-5.5-max", "high", true, "quick-smart", "max"},
		{"quick-opus-5.5-thinking", "none", true, "quick-smart", "high"},
		// Pre-tier IDs without a pinned effort take the request's.
		{"quick-haiku-5.5", "low", true, "quick-fast", "low"},
		{"quick-opus-5.5", "", true, "quick-smart", "off"},
		{"[quick]-claude-opus-5-5", "medium", true, "quick-smart", "medium"},
		{"claude-sonnet-5-5-high", "", true, "quick-balanced", "high"},
		// Claude Code's Fable family (the gateway-provider id is claude-fable-5).
		{"claude-fable-5", "", true, "quick-smart", "off"},
		{"claude-fable-5-2", "high", true, "quick-smart", "high"},
		{"[quick]-claude-opus-5.5(max)", "", true, "quick-smart", "max"},
		// Efforts above the tier's ceiling are lowered to it.
		{"quick-balanced", "max", true, "quick-balanced", "high"},
		{"claude-sonnet-4-5", "max", true, "quick-balanced", "high"},
		{"quick-fast(max)", "", true, "quick-fast", "high"},
		{"unknown-gpt-99", "", false, "", ""},
		{"quick-advanced", "", false, "", ""},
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
	if !ok || spec.AgentMode != "smart" || spec.ContextWindow != 1000000 || !spec.SupportsReasoning {
		t.Fatalf("unexpected catalog spec: %+v ok=%v", spec, ok)
	}
}
