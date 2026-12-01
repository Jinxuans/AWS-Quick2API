package quick

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"quick2api/internal/auth"
)

// A new conversation costs a dial before the first byte of the request is
// sent: the actor lookup, the WebSocket handshake, Quick's "connected" frame
// and the device registration. From a server far from Quick that is several
// seconds of round trips. The pool keeps one such socket per account dialed
// ahead of time, so the next new conversation of the account skips all of it.
//
// A spare holds the account's headroom connection (slotHeadroom): slot
// accounting counts it as free, and a dial that finds the account full closes
// the spare before it retires any pooled session, so a spare never costs a
// request a connection. Spares are demand driven: one is dialed after the
// account served a conversation that needed a dial, and one that is not used
// within the configured time is closed and not replaced until the next demand.

const (
	// warmDialTimeout bounds the background dial of a spare, including the
	// wait for a free connection.
	warmDialTimeout = 40 * time.Second
	// warmWaitFree is how long a refill waits for the account to have a free
	// connection: right after a spare is used the account is often full until
	// the session that used it is pooled and the pool trims itself.
	warmWaitFree = 15 * time.Second
)

type warmSpare struct {
	conv *conversation
	at   time.Time
}

type warmPool struct {
	mu      sync.Mutex
	spares  map[string]*warmSpare
	dialing map[string]bool
	// demand is when each account last served a conversation that needed a dial.
	demand  map[string]time.Time
	stopped bool
	refills sync.WaitGroup
	// slotHeld marks the accounts whose spare dial holds its connection slot
	// but has not finished: that slot already counts as the free connection.
	slotHeld map[string]bool
}

// SetWarmSpare sets how long an unused spare socket is kept; <= 0 turns the
// pool off and closes the spares held.
func (m *Manager) SetWarmSpare(ttl time.Duration) {
	m.warmTTL.Store(int64(ttl))
	if ttl <= 0 {
		m.closeSpares("spare_disabled")
	}
}

func (m *Manager) warmSpareTTL() time.Duration { return time.Duration(m.warmTTL.Load()) }

// spareFree is 1 while the account holds a usable spare, which a dial can
// release at once: slot accounting counts it as a free connection.
func (p *warmPool) spareFree(accountID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.slotHeld[accountID] {
		return 1
	}
	if s := p.spares[accountID]; s != nil && !s.conv.closed.Load() {
		return 1
	}
	return 0
}

// takeSpare hands out the account's spare for a new conversation, ready to be
// used as if it had just been dialed, or nil when there is none that fits the
// request. A spare that does not fit is closed.
func (m *Manager) takeSpare(ctx context.Context, acct auth.Account, req TurnRequest) *conversation {
	ttl := m.warmSpareTTL()
	if ttl <= 0 {
		return nil
	}
	// Invalid tools are the cold dial's error to report; leave the spare alone.
	registry, err := newToolRegistry(req.Tools)
	if err != nil {
		return nil
	}
	p := &m.warm
	p.mu.Lock()
	s := p.spares[acct.ID]
	delete(p.spares, acct.ID)
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	conv := s.conv
	surface := req.SurfaceType
	if surface == "" {
		surface = m.surfaceType
	}
	reason := ""
	switch {
	case conv.closed.Load():
		reason = "lost"
	case time.Since(s.at) > ttl:
		reason = "expired"
	case conv.surface != surface:
		reason = "surface"
	case conv.acct.TenantURL != acct.TenantURL || m.effectiveProxy(conv.acct) != m.effectiveProxy(acct):
		reason = "account_changed"
	case !conv.idleSinceDial():
		reason = "unexpected_frame"
	}
	if reason != "" {
		if m.debug.Load() {
			log.Printf("[quick-ws] warm spare of %s not used: %s", acct.ID, reason)
		}
		conv.closeKeep("spare_" + reason)
		return nil
	}
	conv.registry = registry
	conv.req.Store(req.RequestID)
	if err := conv.register(ctx); err != nil {
		// The cold dial repeats the registration and reports what it finds.
		conv.closeKeep("spare_register_failed")
		return nil
	}
	return conv
}

// idleSinceDial reports that nothing but status noise reached the socket since
// it connected. Queued status batches are discarded; any other frame (an error,
// a stray reply) makes the socket unfit for a new conversation.
func (c *conversation) idleSinceDial() bool {
	for {
		select {
		case batch, ok := <-c.batches:
			if !ok || !allIdleNoise(batch) {
				return false
			}
		default:
			return true
		}
	}
}

// noteDemand records that the account just served a conversation that needed
// a dial, and starts refilling its spare.
func (m *Manager) noteDemand(accountID string) {
	if m.warmSpareTTL() <= 0 {
		return
	}
	p := &m.warm
	p.mu.Lock()
	if p.demand == nil {
		p.demand = make(map[string]time.Time)
	}
	p.demand[accountID] = time.Now()
	p.mu.Unlock()
	m.refillSpare(accountID)
}

// refillIfDemand refills the account's spare when it served a conversation
// that needed a dial within the spare lifetime.
func (m *Manager) refillIfDemand(accountID string) {
	ttl := m.warmSpareTTL()
	if ttl <= 0 {
		return
	}
	p := &m.warm
	p.mu.Lock()
	recent := time.Since(p.demand[accountID]) <= ttl
	p.mu.Unlock()
	if recent {
		m.refillSpare(accountID)
	}
}

// refillSpare dials the account's spare in the background when it has none,
// once the account has a free connection to hold it.
func (m *Manager) refillSpare(accountID string) {
	if m.warmSpareTTL() <= 0 || m.store == nil {
		return
	}
	p := &m.warm
	p.mu.Lock()
	if p.stopped || p.dialing[accountID] || p.spares[accountID] != nil {
		p.mu.Unlock()
		return
	}
	if p.dialing == nil {
		p.dialing = make(map[string]bool)
	}
	if p.spares == nil {
		p.spares = make(map[string]*warmSpare)
	}
	p.dialing[accountID] = true
	p.refills.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.refills.Done()
		defer func() {
			p.mu.Lock()
			delete(p.dialing, accountID)
			delete(p.slotHeld, accountID)
			p.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), warmDialTimeout)
		defer cancel()
		if !m.waitFreeSlot(ctx, accountID, warmWaitFree) {
			return
		}
		acct, err := m.store.EnsureAvailable(ctx, accountID)
		if err != nil {
			return
		}
		held := func() {
			p.mu.Lock()
			if p.slotHeld == nil {
				p.slotHeld = make(map[string]bool)
			}
			p.slotHeld[accountID] = true
			p.mu.Unlock()
		}
		conv, err := m.dialConversation(ctx, acct, TurnRequest{RequestID: "warm-spare"}, dialOptions{noEvict: true, onSlot: held})
		if err != nil {
			if m.debug.Load() {
				log.Printf("[quick-ws] warm spare of %s not dialed: %s", accountID, truncate(err.Error(), 160))
			}
			return
		}
		p.mu.Lock()
		if p.stopped || m.warmSpareTTL() <= 0 || p.spares[accountID] != nil {
			p.mu.Unlock()
			conv.closeKeep("spare_unwanted")
			return
		}
		delete(p.slotHeld, accountID)
		p.spares[accountID] = &warmSpare{conv: conv, at: time.Now()}
		p.mu.Unlock()
	}()
}

// waitFreeSlot waits up to limit for the account to have a free connection.
func (m *Manager) waitFreeSlot(ctx context.Context, accountID string, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		freed := m.SlotFreed()
		if m.freeSlots(accountID) >= 1 {
			return true
		}
		select {
		case <-freed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// dropSpare closes the account's spare to free its connection and reports
// whether it started closing one.
func (m *Manager) dropSpare(accountID, reason string) bool {
	p := &m.warm
	p.mu.Lock()
	s := p.spares[accountID]
	delete(p.spares, accountID)
	p.mu.Unlock()
	if s == nil || s.conv.closed.Load() {
		return false
	}
	s.conv.closeKeep("spare_" + reason)
	return true
}

// expireSpares closes spares that went unused for the configured time.
func (m *Manager) expireSpares() {
	ttl := m.warmSpareTTL()
	p := &m.warm
	p.mu.Lock()
	var expired []*conversation
	for id, s := range p.spares {
		if s.conv.closed.Load() {
			delete(p.spares, id)
		} else if ttl <= 0 || time.Since(s.at) > ttl {
			expired = append(expired, s.conv)
			delete(p.spares, id)
		}
	}
	for id, at := range p.demand {
		if ttl <= 0 || time.Since(at) > 2*ttl {
			delete(p.demand, id)
		}
	}
	p.mu.Unlock()
	for _, conv := range expired {
		conv.closeKeep("spare_expired")
	}
}

// closeSpares closes every spare. Used on shutdown and when the pool is
// switched off.
func (m *Manager) closeSpares(reason string) {
	p := &m.warm
	p.mu.Lock()
	all := make([]*conversation, 0, len(p.spares))
	for id, s := range p.spares {
		all = append(all, s.conv)
		delete(p.spares, id)
	}
	p.mu.Unlock()
	for _, conv := range all {
		conv.closeKeep(reason)
	}
}

// stopSpares ends the pool for good: no refill starts after it, and refills in
// flight finish before it returns.
func (m *Manager) stopSpares() {
	p := &m.warm
	p.mu.Lock()
	p.stopped = true
	p.mu.Unlock()
	m.closeSpares("shutdown")
	done := make(chan struct{})
	go func() {
		p.refills.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
	m.closeSpares("shutdown")
}

// markWarm notes in a route's detail that its socket was a spare.
func markWarm(route *Route) {
	route.Detail = strings.TrimSpace(route.Detail + " warm_spare")
}
