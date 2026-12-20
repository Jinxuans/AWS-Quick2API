package apikeys

import (
	"reflect"
	"strings"
	"testing"
)

func TestModelAccountRoutingCleanAndMatch(t *testing.T) {
	rules, err := CleanModelAccountRouting([]ModelAccountRouting{
		{Model: " quick-fast ", AccountRouting: AccountRouting{Mode: AccountRouteWeighted, Accounts: []string{" a ", "b"}, Weights: map[string]int{"a": 2}}},
		{Model: "claude-*", AccountRouting: AccountRouting{Mode: AccountRouteFixed, Accounts: []string{"c"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || rules[0].Model != "quick-fast" || rules[0].Accounts[0] != "a" || rules[1].Model != "claude-*" {
		t.Fatalf("normalized rules %+v", rules)
	}
	if got := ModelRoutingFor(rules, "quick-fast", "quick-fast"); got == nil || got.Mode != AccountRouteWeighted || got.Weights["a"] != 2 {
		t.Fatalf("exact model match: %+v", got)
	}
	if got := ModelRoutingFor(rules, "claude-haiku-5.5", "quick-fast"); got == nil || got.Mode != AccountRouteWeighted {
		t.Fatalf("canonical match should prefer the exact quick-fast rule: %+v", got)
	}
	if got := ModelRoutingFor(rules, "claude-opus-5.5", "quick-smart"); got == nil || got.Mode != AccountRouteFixed || got.Accounts[0] != "c" {
		t.Fatalf("wildcard requested-model match: %+v", got)
	}
	if got := ModelRoutingFor(rules, "quick-balanced", "quick-balanced"); got != nil {
		t.Fatalf("unmatched model should fall back to nil, got %+v", got)
	}

	// Exact names win over wildcard rules regardless of rule order.
	exactFirst, err := CleanModelAccountRouting([]ModelAccountRouting{
		{Model: "quick-*", AccountRouting: AccountRouting{Mode: AccountRouteFixed, Accounts: []string{"wild"}}},
		{Model: "quick-fast", AccountRouting: AccountRouting{Mode: AccountRouteFixed, Accounts: []string{"exact"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ModelRoutingFor(exactFirst, "quick-fast", "quick-fast"); got == nil || got.Accounts[0] != "exact" {
		t.Fatalf("exact rule precedence: %+v", got)
	}
	if got := ModelRoutingFor(exactFirst, "quick-smart", "quick-smart"); got == nil || got.Accounts[0] != "wild" {
		t.Fatalf("wildcard rule fallback: %+v", got)
	}

	cases := []struct {
		name  string
		rules []ModelAccountRouting
		want  string
	}{
		{"empty model", []ModelAccountRouting{{AccountRouting: AccountRouting{Mode: "fixed", Accounts: []string{"a"}}}}, "model must not be empty"},
		{"bad pattern", []ModelAccountRouting{{Model: "[", AccountRouting: AccountRouting{Mode: "fixed", Accounts: []string{"a"}}}}, "not a valid pattern"},
		{"duplicate model", []ModelAccountRouting{
			{Model: "Quick-Fast", AccountRouting: AccountRouting{Mode: "fixed", Accounts: []string{"a"}}},
			{Model: "quick-fast", AccountRouting: AccountRouting{Mode: "fixed", Accounts: []string{"b"}}},
		}, "more than once"},
		{"bad routing", []ModelAccountRouting{{Model: "quick-fast", AccountRouting: AccountRouting{Mode: "weighted", Accounts: []string{"a"}, Weights: map[string]int{"b": 1}}}}, "not in accounts"},
	}
	for _, tc := range cases {
		if _, err := CleanModelAccountRouting(tc.rules); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestPolicyModelRoutingRoundTripAndCopy(t *testing.T) {
	store := NewMemory()
	policy := &Policy{
		Name: "alpha",
		ModelAccountRouting: []ModelAccountRouting{
			{Model: "quick-fast", AccountRouting: AccountRouting{Mode: AccountRouteWeighted, Accounts: []string{"a", "b"}, Weights: map[string]int{"a": 3, "b": 1}}},
		},
	}
	if err := store.SetPolicy("sk-alpha", policy); err != nil {
		t.Fatal(err)
	}
	got, _ := store.Lookup("sk-alpha")
	if got == nil || len(got.ModelAccountRouting) != 1 || got.ModelAccountRouting[0].Model != "quick-fast" {
		t.Fatalf("looked up policy %+v", got)
	}
	got.ModelAccountRouting[0].Accounts[0] = "mutated"
	got.ModelAccountRouting[0].Weights["a"] = 99
	again, _ := store.Lookup("sk-alpha")
	want := []string{"a", "b"}
	if !reflect.DeepEqual(again.ModelAccountRouting[0].Accounts, want) || again.ModelAccountRouting[0].Weights["a"] != 3 {
		t.Fatalf("Lookup did not deep-copy model routing: %+v", again.ModelAccountRouting[0])
	}
	if err := (&Policy{ModelAccountRouting: []ModelAccountRouting{{Model: "", AccountRouting: AccountRouting{Mode: "fixed", Accounts: []string{"a"}}}}}).Validate(); err == nil {
		t.Fatal("Policy.Validate accepted an empty model routing name")
	}
}
