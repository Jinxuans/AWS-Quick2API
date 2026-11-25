package quick

import (
	"time"
)

// stickyAccount remembers which account owns a conversation prefix so the
// round-robin picker does not move an ongoing conversation to another account
// (which would force a history import on every turn). state records what
// became of the cloud session that reached the prefix, so a later miss can
// say why the session could not be reused.
type stickyAccount struct {
	accountID string
	expires   time.Time
	owner     *conversation
	state     string
}

// Stick states besides a conversation's close reason.
const (
	stickPooled      = "pooled"      // idle in the pool under this prefix
	stickInUse       = "in_use"      // serving a turn right now
	stickAdvanced    = "advanced"    // the session moved on to a longer history
	stickInvalidated = "invalidated" // its account was invalidated; do not route there
)

// StickyAccount returns the account that recently served this conversation
// prefix, or "" when unknown.
func (m *Manager) StickyAccount(prefixKey string) string {
	if prefixKey == "" {
		return ""
	}
	m.stickMu.Lock()
	defer m.stickMu.Unlock()
	entry, ok := m.stick[prefixKey]
	if !ok || time.Now().After(entry.expires) {
		if ok {
			delete(m.stick, prefixKey)
		}
		return ""
	}
	if entry.state == stickInvalidated {
		return ""
	}
	return entry.accountID
}

// claimStick makes conv the owner of prefixKey on its account.
func (m *Manager) claimStick(prefixKey string, conv *conversation, state string) {
	if prefixKey == "" || conv == nil {
		return
	}
	now := time.Now()
	ttl := m.stickTTL()
	m.stickMu.Lock()
	defer m.stickMu.Unlock()
	for key, entry := range m.stick {
		if now.After(entry.expires) {
			delete(m.stick, key)
		}
	}
	m.stick[prefixKey] = stickyAccount{accountID: conv.acct.ID, expires: now.Add(ttl), owner: conv, state: state}
}

// markStick records state for prefixKey only while conv still owns it, so a
// superseded or replaced session never overwrites its successor's state.
func (m *Manager) markStick(prefixKey string, conv *conversation, state string) {
	if prefixKey == "" || conv == nil {
		return
	}
	ttl := m.stickTTL()
	m.stickMu.Lock()
	defer m.stickMu.Unlock()
	entry, ok := m.stick[prefixKey]
	if !ok || entry.owner != conv {
		return
	}
	entry.state = state
	entry.expires = time.Now().Add(ttl)
	m.stick[prefixKey] = entry
}

// stickTTL outlives the session TTL and the dormant TTL, so a request arriving
// after its session expired still finds the entry: it routes back to the
// account holding the dormant session, or can report "expired".
func (m *Manager) stickTTL() time.Duration {
	m.mu.Lock()
	ttl := m.sessionTTL
	m.mu.Unlock()
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if dormant := m.dormancyTTL(); dormant > 0 && ttl+dormant > 2*ttl {
		return ttl + dormant
	}
	return 2 * ttl
}

// missReason explains why no pooled session matched a prefix this account
// should have been able to resume.
func (m *Manager) missReason(prefixKey, accountID string) (reason, detail string) {
	if prefixKey == "" {
		return "new", ""
	}
	m.stickMu.Lock()
	entry, ok := m.stick[prefixKey]
	m.stickMu.Unlock()
	if !ok || time.Now().After(entry.expires) {
		return "unknown_parent", ""
	}
	switch {
	case entry.state == stickInvalidated:
		return "invalidated", ""
	case entry.accountID != accountID:
		return "account_changed", entry.accountID
	}
	switch entry.state {
	case stickInUse:
		return "in_use", ""
	case stickAdvanced:
		return "forked", ""
	case stickStopped:
		return "stopped", ""
	case stickPooled:
		return "missed", ""
	case "idle_expired":
		return "expired", ""
	case "capacity":
		return "evicted", ""
	}
	return "closed", entry.state
}
