package quick

import (
	"context"
	"fmt"
	"log"
	"maps"
	"slices"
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
	// foreign is the sockets a predecessor process still holds for the
	// account during a seamless update (handoff.go). They count against the
	// cap like live ones. The tails that move it may arrive out of order, so
	// it can dip below zero for a moment.
	foreign int
	// capped replaces the configured maximum until capUntil, after Quick
	// reported more connections than this gateway holds.
	capped   int
	capUntil time.Time
}

// occupied is the account's connections in use, by this process or by the
// predecessor still draining.
func (s *accountSlots) occupied() int { return s.live + s.foreign }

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
	// The successor learns of the freed connection after the lock is dropped.
	var send func(kind string, v any)
	defer func() {
		if send != nil {
			send(tailRelease, accountTail{Account: t.accountID})
		}
	}()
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
	send = m.slotSend
	m.freedLocked(t.accountID)
}

// freedLocked tells the dials waiting for a connection that one of the account
// freed up, and offers it to the request that comes first for it.
func (m *Manager) freedLocked(accountID string) {
	close(m.slotFreed)
	m.slotFreed = make(chan struct{})
	m.wakeForLocked(accountID, time.Now())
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

// Requests that wait for a connection get one in arrival order. A request
// that found no account with a free connection joins the queue
// (QueueForConnection), naming the accounts it failed on for another reason,
// which it does not try again. A waiting request comes first on every other
// account (waiter.blocks): there, another request, waiting behind it or new,
// finds the account full and queues behind it, and a free connection is
// offered to it instead (wakeForLocked). The accounts it does not try are
// left to the requests behind it, and so is everything once it was offered a
// connection and took none within wakeGrace. One queue for all accounts keeps
// the order on each account and across them. A pooled session needs no new
// connection and is never held up by the queue.

// wakeGrace is how long a request offered a free connection has to take it
// before the next request may: a woken request that is held up, or no longer
// listens, must not stall the queue until it gives up.
const wakeGrace = 500 * time.Millisecond

// waiter is a request in the connection queue; its fields are guarded by
// Manager.slotMu.
type waiter struct {
	id   string
	wake chan struct{}
	// exclude names the accounts the request does not try: it failed there
	// for a reason other than a full account.
	exclude map[string]bool
	// offered is when a free connection was last offered to it
	// (wakeForLocked); zero while it waits for one.
	offered time.Time
}

// holds reports that w holds back the requests behind it: it waits for a
// connection, or the one it was offered is still within its grace.
func (w *waiter) holds(now time.Time) bool {
	return w.offered.IsZero() || now.Sub(w.offered) < wakeGrace
}

// blocks reports that w comes first for a connection of the account.
func (w *waiter) blocks(accountID string, now time.Time) bool {
	return !w.exclude[accountID] && w.holds(now)
}

// nudge wakes w to look for a connection.
func (w *waiter) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// QueueForConnection puts the request at the back of the queue, unless it is
// already in it, and returns the channel that wakes it: when a connection it
// may take frees, when a request finds one free that it comes first for, or
// when the request before it leaves the head of the queue. exclude names the
// accounts it does not try; their free connections go to the next request.
func (m *Manager) QueueForConnection(requestID string, exclude map[string]bool) <-chan struct{} {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	w := m.waiterLocked(requestID)
	if w == nil {
		w = &waiter{id: requestID, wake: make(chan struct{}, 1)}
		m.waiting = append(m.waiting, w)
	}
	w.exclude = maps.Clone(exclude)
	w.offered = time.Time{}
	now := time.Now()
	for accountID := range w.exclude {
		if s := m.slotsLocked(accountID); s.occupied() < m.capLocked(s, now) {
			m.wakeForLocked(accountID, now)
		}
	}
	return w.wake
}

// MayTakeConnection reports an account the request tries where no request
// waiting ahead of it comes first: while it is false, every account is full
// for the request.
func (m *Manager) MayTakeConnection(requestID string) bool {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	now := time.Now()
	var self *waiter
	var ahead []*waiter // the requests ahead that hold back the others
	for _, w := range m.waiting {
		if w.id == requestID {
			self = w
			break
		}
		if w.holds(now) {
			ahead = append(ahead, w)
		}
	}
	if len(ahead) == 0 {
		return true
	}
	// An account is left to the request when every one of them excludes it.
	for accountID := range ahead[0].exclude {
		if self != nil && self.exclude[accountID] {
			continue
		}
		if !slices.ContainsFunc(ahead[1:], func(w *waiter) bool { return w.blocks(accountID, now) }) {
			return true
		}
	}
	return false
}

// queuedAhead reports a request waiting ahead of requestID that comes first
// for a connection of the account.
func (m *Manager) queuedAhead(requestID, accountID string) bool {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	return m.queuedAheadLocked(requestID, accountID, time.Now())
}

func (m *Manager) queuedAheadLocked(requestID, accountID string, now time.Time) bool {
	for _, w := range m.waiting {
		if w.id == requestID {
			return false
		}
		if w.blocks(accountID, now) {
			return true
		}
	}
	return false
}

func (m *Manager) waiterLocked(requestID string) *waiter {
	for _, w := range m.waiting {
		if w.id == requestID {
			return w
		}
	}
	return nil
}

// LeaveConnectionQueue takes the request out of the queue once it has a
// session, gave up or ended; the request behind it is woken if it was at
// the head.
func (m *Manager) LeaveConnectionQueue(requestID string) {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	m.leaveQueueLocked(requestID)
}

func (m *Manager) leaveQueueLocked(requestID string) {
	index := slices.IndexFunc(m.waiting, func(w *waiter) bool { return w.id == requestID })
	if index < 0 {
		return
	}
	m.waiting = slices.Delete(m.waiting, index, index+1)
	if index == 0 && len(m.waiting) > 0 {
		m.waiting[0].nudge()
	}
}

// wakeFor offers a free connection of the account to the request that comes
// first for it.
func (m *Manager) wakeFor(accountID string) {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	m.wakeForLocked(accountID, time.Now())
}

// wakeForLocked offers a free connection of the account to the first waiting
// request that tries the account and was not offered one, unless a request
// ahead of it was offered one within its grace and still looks. A request
// that neither takes the connection nor queues again within wakeGrace passes
// it on (passOn).
func (m *Manager) wakeForLocked(accountID string, now time.Time) {
	for _, w := range m.waiting {
		switch {
		case w.exclude[accountID]:
		case w.offered.IsZero():
			w.offered = now
			w.nudge()
			time.AfterFunc(wakeGrace, func() { m.passOn(accountID, w, now) })
			return
		case w.holds(now):
			return
		}
	}
}

// passOn offers the account's free connection to the next request when w,
// offered one at offered, is still in the queue and has not queued again.
func (m *Manager) passOn(accountID string, w *waiter, offered time.Time) {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if !w.offered.Equal(offered) || m.waiterLocked(w.id) != w {
		return
	}
	now := time.Now()
	if s := m.slotsLocked(accountID); s.occupied() < m.capLocked(s, now) {
		m.wakeForLocked(accountID, now)
	}
}

// Saturated reports an account with no free connection and no session to
// retire for one (retirable): a new conversation there would have to wait.
func (m *Manager) Saturated(accountID string) bool {
	if m.freeSlots(accountID) > 0 {
		return false
	}
	now := time.Now()
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, entry := range m.sessions {
		if entry.accountID == accountID && m.retirable(entry, now) {
			return false
		}
	}
	return true
}

// defaultPendingRetire is how long a session waits for tool results before
// its connection may go to another conversation: production 12-10..12
// (analysis T96/T97), 99.60% of the results that come back come within 240 s.
const defaultPendingRetire = 240 * time.Second

// SetPendingToolRetire sets how long a session waits for tool results before
// it may be retired when its account needs the connection; <= 0 never.
func (m *Manager) SetPendingToolRetire(after time.Duration) {
	m.pendingRetire.Store(int64(max(after, 0)))
}

// PendingToolRetire reports how long a session waits for tool results before
// it may be retired for its connection; 0 means never.
func (m *Manager) PendingToolRetire() time.Duration {
	return time.Duration(m.pendingRetire.Load())
}

// retirable reports a pooled session that may be retired for its
// connection: an idle one, or one that has waited for tool results longer
// than SetPendingToolRetire allows.
func (m *Manager) retirable(e *sessionEntry, now time.Time) bool {
	if !e.waiting() {
		return true
	}
	after := time.Duration(m.pendingRetire.Load())
	return after > 0 && now.Sub(e.lastUsed) > after
}

// retireOrder ranks retirable sessions, the first to go first: one that waited
// that long for tool results almost never gets them, a one-shot one is rarely
// continued, and the rest go least recently used first.
func retireOrder(e *sessionEntry) int {
	switch {
	case e.waiting():
		return 0
	case e.oneShot:
		return 1
	}
	return 2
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
	limit := m.connectionMaxLocked()
	if now.Before(s.capUntil) && s.capped < limit {
		return s.capped
	}
	return limit
}

// connectionMaxLocked is the configured number of connections per account.
func (m *Manager) connectionMaxLocked() int {
	if m.maxConns <= 0 {
		return defaultMaxConnections
	}
	return m.maxConns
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
	return capacity - s.occupied() + s.closing + m.warm.spareFree(accountID), capacity
}

// reserveSlot takes a connection slot of the account for the request. A full
// account retires one idle pooled session at a time and waits for its slot,
// unless evict is false. held, when set, runs under the slot lock as the slot
// is taken, so that nothing sees the slot taken but not yet marked. While a
// request waiting ahead of this one comes first for the account, the account
// is full for it, and a free slot is offered to that request instead.
func (m *Manager) reserveSlot(ctx context.Context, accountID, requestID string, evict bool, held func()) (*slotToken, error) {
	timer := time.NewTimer(slotWait)
	defer timer.Stop()
	for {
		m.slotMu.Lock()
		s := m.slotsLocked(accountID)
		now := time.Now()
		limit := m.capLocked(s, now)
		if m.queuedAheadLocked(requestID, accountID, now) {
			if s.occupied() < limit {
				m.wakeForLocked(accountID, now)
			}
			m.slotMu.Unlock()
			return nil, connectionLimit(fmt.Sprintf("requests waiting for a Quick connection of account %s come first", accountID))
		}
		if s.occupied() < limit {
			s.live++
			if held != nil {
				held()
			}
			// A request that waited for its connection leaves the queue.
			m.leaveQueueLocked(requestID)
			send := m.slotSend
			m.slotMu.Unlock()
			if send != nil {
				// Handing off: the successor counts the connection against
				// the account until its release.
				send(tailAcquire, accountTail{Account: accountID})
			}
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
	held := s.occupied()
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

// retireIdle takes the least valuable retirable session of the account out of
// the pool and retires it (retireOrder).
func (m *Manager) retireIdle(accountID, reason string) bool {
	now := time.Now()
	m.sessionsMu.Lock()
	var victim *sessionEntry
	victimKey := ""
	for key, entry := range m.sessions {
		if entry.accountID != accountID || !m.retirable(entry, now) {
			continue
		}
		if victim == nil || retireOrder(entry) < retireOrder(victim) ||
			retireOrder(entry) == retireOrder(victim) && entry.lastUsed.Before(victim.lastUsed) {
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
