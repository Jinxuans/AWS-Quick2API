package quick

import (
	"context"
	"fmt"
	"log"
	"time"
)

// Quick limits every account to a few simultaneous conversation WebSockets,
// shared by all of the account's clients. The gateway counts its own sockets
// per account (dialing, serving a turn or idle in the pool) and never dials
// past the cap; a full account retires an idle session instead.
const (
	// defaultMaxConnections is Quick's per-account WebSocket limit.
	defaultMaxConnections = 5
	// limitCapTTL is how long a cap lowered by a LimitExceeded reply holds
	// before the configured maximum applies again.
	limitCapTTL = 2 * time.Minute
	// slotWait bounds how long a dial waits for a retired session to free its
	// slot.
	slotWait = 3 * time.Second
	// slotHeadroom is the number of connections kept free per account by
	// retiring idle sessions early, so a new turn never waits for one.
	slotHeadroom = 1
)

type accountSlots struct {
	live    int // sockets this gateway holds for the account
	closing int // of live, sockets already closing
	// capped replaces the configured maximum until capUntil, after Quick
	// reported more connections than this gateway holds.
	capped   int
	capUntil time.Time
}

// slotToken is one reserved connection of an account. Its fields are guarded
// by Manager.slotMu.
type slotToken struct {
	mgr       *Manager
	accountID string
	released  bool
	closing   bool
}

// release returns the slot once the socket is gone.
func (t *slotToken) release() {
	if t == nil {
		return
	}
	m := t.mgr
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if t.released {
		return
	}
	t.released = true
	s := m.slotsLocked(t.accountID)
	s.live--
	if t.closing {
		s.closing--
	}
	close(m.slotFreed)
	m.slotFreed = make(chan struct{})
}

// markClosing counts the slot as about to be freed, so callers waiting for a
// slot do not retire another session for it.
func (t *slotToken) markClosing() {
	if t == nil {
		return
	}
	m := t.mgr
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if t.released || t.closing {
		return
	}
	t.closing = true
	m.slotsLocked(t.accountID).closing++
}

// SetMaxConnectionsPerAccount sets how many Quick WebSockets the gateway holds
// per account; <= 0 uses Quick's limit of 5.
func (m *Manager) SetMaxConnectionsPerAccount(limit int) {
	m.slotMu.Lock()
	m.maxConns = limit
	m.slotMu.Unlock()
}

// SlotFreed returns a channel closed the next time any account frees a
// connection.
func (m *Manager) SlotFreed() <-chan struct{} {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	return m.slotFreed
}

// Saturated reports an account with no free connection and no idle session
// to retire for one: a new conversation there would have to wait.
func (m *Manager) Saturated(accountID string) bool {
	if m.freeSlots(accountID) > 0 {
		return false
	}
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, entry := range m.sessions {
		if entry.accountID == accountID && entry.evictable {
			return false
		}
	}
	return true
}

func (m *Manager) slotsLocked(accountID string) *accountSlots {
	s := m.slots[accountID]
	if s == nil {
		s = &accountSlots{}
		m.slots[accountID] = s
	}
	return s
}

func (m *Manager) capLocked(s *accountSlots, now time.Time) int {
	limit := m.maxConns
	if limit <= 0 {
		limit = defaultMaxConnections
	}
	if now.Before(s.capUntil) && s.capped < limit {
		return s.capped
	}
	return limit
}

// freeSlots counts the account's connections that are free or being freed.
func (m *Manager) freeSlots(accountID string) int {
	free, _ := m.ConnectionLoad(accountID)
	return free
}

// ConnectionLoad reports the account's free Quick connections (free or being
// freed, plus an unused spare, which a dial releases at once) and how many it
// may hold right now; account selection weighs accounts by it.
func (m *Manager) ConnectionLoad(accountID string) (free, capacity int) {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	s := m.slotsLocked(accountID)
	capacity = m.capLocked(s, time.Now())
	// slotMu is taken before the pool's lock, never the other way round.
	return capacity - s.live + s.closing + m.warm.spareFree(accountID), capacity
}

// reserveSlot takes a connection slot of the account. A full account retires
// one idle pooled session at a time and waits for its slot, unless evict is
// false. held, when set, runs under the slot lock as the slot is taken, so
// that nothing sees the slot taken but not yet marked.
func (m *Manager) reserveSlot(ctx context.Context, accountID string, evict bool, held func()) (*slotToken, error) {
	timer := time.NewTimer(slotWait)
	defer timer.Stop()
	for {
		m.slotMu.Lock()
		s := m.slotsLocked(accountID)
		limit := m.capLocked(s, time.Now())
		if s.live < limit {
			s.live++
			if held != nil {
				held()
			}
			m.slotMu.Unlock()
			return &slotToken{mgr: m, accountID: accountID}, nil
		}
		closing := s.closing
		freed := m.slotFreed
		m.slotMu.Unlock()

		full := func() error {
			return connectionLimit(fmt.Sprintf("all %d Quick connections of account %s are in use", limit, accountID))
		}
		if closing == 0 && !m.dropSpare(accountID, "capacity") && (!evict || !m.retireIdle(accountID, "capacity")) {
			return nil, full()
		}
		select {
		case <-freed:
		case <-timer.C:
			return nil, full()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// lowerCap records that Quick refused a connection the gateway counted as
// free: other clients use the rest. Until limitCapTTL passes, the account is
// capped at the sockets the gateway already holds besides the refused one.
func (m *Manager) lowerCap(accountID string, refused *slotToken) {
	m.slotMu.Lock()
	s := m.slotsLocked(accountID)
	held := s.live
	if refused != nil && !refused.released {
		held--
	}
	if held < 0 {
		held = 0
	}
	now := time.Now()
	lowered := held < m.capLocked(s, now)
	if lowered {
		s.capped = held
		s.capUntil = now.Add(limitCapTTL)
	}
	m.slotMu.Unlock()
	if lowered {
		log.Printf("[quick-ws] account=%s is at Quick's connection limit with %d gateway sockets; capping it there for %s", accountID, held, limitCapTTL)
	}
}

// ensureHeadroom retires idle sessions until the account has slotHeadroom
// free connections, or nothing idle is left.
func (m *Manager) ensureHeadroom(accountID string) {
	for free := m.freeSlots(accountID); free < slotHeadroom; free++ {
		if !m.retireIdle(accountID, "headroom") {
			return
		}
	}
}

// slotAccounts lists the accounts with connection accounting.
func (m *Manager) slotAccounts() []string {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	ids := make([]string, 0, len(m.slots))
	for id := range m.slots {
		ids = append(ids, id)
	}
	return ids
}

// retireIdle takes the least valuable idle pooled session of the account out
// of the pool and retires it: one-shot sessions first, then the least recently
// used. Sessions waiting for tool results are never chosen.
func (m *Manager) retireIdle(accountID, reason string) bool {
	m.sessionsMu.Lock()
	var victim *sessionEntry
	victimKey := ""
	for key, entry := range m.sessions {
		if entry.accountID != accountID || !entry.evictable {
			continue
		}
		if victim == nil || (entry.oneShot && !victim.oneShot) ||
			(entry.oneShot == victim.oneShot && entry.lastUsed.Before(victim.lastUsed)) {
			victim, victimKey = entry, key
		}
	}
	if victim != nil {
		delete(m.sessions, victimKey)
	}
	m.sessionsMu.Unlock()
	if victim == nil {
		return false
	}
	m.retire(victim, victimKey, reason)
	return true
}
