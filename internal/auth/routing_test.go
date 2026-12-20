package auth

import (
	"context"
	"errors"
	"testing"
)

func TestPickAccountSelectorRestrictsAndWeights(t *testing.T) {
	store := newPickStore(t, "a", "b", "c")
	ctx := context.Background()

	sel := &AccountSelector{
		Allowed: map[string]bool{"a": true, "c": true},
		Weights: map[string]int{"a": 3, "c": 1},
	}
	counts := map[string]int{}
	for range 4000 {
		res, err := store.PickAccountPolicy(ctx, PickOptions{Selector: sel})
		if err != nil {
			t.Fatal(err)
		}
		counts[res.Account.ID]++
	}
	if counts["b"] != 0 {
		t.Fatalf("account outside the allowlist was picked: %v", counts)
	}
	shares := map[string]float64{"a": float64(counts["a"]) / 4000, "c": float64(counts["c"]) / 4000}
	assertShare(t, shares, "a", 0.75)
	assertShare(t, shares, "c", 0.25)

	// Denied accounts are excluded from the otherwise-global pool.
	denied := &AccountSelector{Denied: map[string]bool{"b": true}}
	for range 500 {
		res, err := store.PickAccountPolicy(ctx, PickOptions{Selector: denied})
		if err != nil {
			t.Fatal(err)
		}
		if res.Account.ID == "b" {
			t.Fatal("denied account was picked")
		}
	}
	if store.HasAvailableForSelector(&AccountSelector{Allowed: map[string]bool{"missing": true}}) {
		t.Fatal("selector with no present account reported availability")
	}
	if got := store.AccountCountForSelector(sel); got != 2 {
		t.Fatalf("AccountCountForSelector = %d, want 2", got)
	}
	if _, err := store.PickAccountPolicy(ctx, PickOptions{Selector: &AccountSelector{Allowed: map[string]bool{"missing": true}}}); !errors.Is(err, ErrNoRoutedAccount) {
		t.Fatalf("empty selector error = %v, want ErrNoRoutedAccount", err)
	}
	// A fixed selector only ever yields its one account.
	fixed := &AccountSelector{Allowed: map[string]bool{"b": true}}
	for range 50 {
		res, err := store.PickAccountPolicy(ctx, PickOptions{Selector: fixed})
		if err != nil || res.Account.ID != "b" {
			t.Fatalf("fixed selector picked %q, err=%v", res.Account.ID, err)
		}
	}
	// Excluded/rotating accounts inside the selector still work.
	if _, err := store.PickAccountPolicy(ctx, PickOptions{Selector: fixed, Exclude: map[string]bool{"b": true}}); !errors.Is(err, ErrAllCoolingDown) {
		t.Fatalf("excluded fixed account error = %v, want ErrAllCoolingDown", err)
	}
}
