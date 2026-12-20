package auth

import "errors"

// ErrNoRoutedAccount reports that an API key's account routing leaves no
// enabled, usable account to pick.
var ErrNoRoutedAccount = errors.New("no account matches this API key's routing rule")

// AccountSelector narrows and biases one request's account choice. It is
// derived from API key routing and the exclusive bindings of all active keys.
type AccountSelector struct {
	// Allowed restricts picks to these account IDs when non-nil.
	Allowed map[string]bool
	// Denied removes accounts reserved exclusively by other keys.
	Denied map[string]bool
	// Weights multiplies the normal dynamic weight of each named account.
	Weights map[string]int
}

// Permits reports whether id is inside this selector. A nil selector permits
// every account.
func (sel *AccountSelector) Permits(id string) bool {
	if sel == nil {
		return true
	}
	if sel.Denied != nil && sel.Denied[id] {
		return false
	}
	if sel.Allowed != nil && !sel.Allowed[id] {
		return false
	}
	return true
}

// Multiplier returns id's weight multiplier, defaulting to 1.
func (sel *AccountSelector) Multiplier(id string) float64 {
	if sel == nil || len(sel.Weights) == 0 {
		return 1
	}
	if w := sel.Weights[id]; w > 0 {
		return float64(w)
	}
	return 1
}

// Restricted reports whether the selector removes any account from the
// historical global pool.
func (sel *AccountSelector) Restricted() bool {
	return sel != nil && (sel.Allowed != nil || len(sel.Denied) > 0)
}
