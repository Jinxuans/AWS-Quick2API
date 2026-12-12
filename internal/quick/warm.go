package quick

import (
	"context"
	"log"
	"math"
	"sort"
	"sync"
	"time"

	"quick2api/internal/auth"
)

// A new conversation costs a dial before the first byte of the request is
// sent: the actor lookup, the WebSocket handshake, Quick's "connected" frame
// and the device registration. From a server far from Quick that is several
// seconds of round trips. The pool keeps a few such sockets dialed ahead of
// time, so a new conversation skips all of it.
//
// A spare only pays for its connection if the next new conversation lands on
// its account. So the account is drawn when the spare is dialed, by the draw a
// new conversation uses (quota left, health, free connections), and the server
// sends the next new conversation to the account of a spare
// (WarmSpareAccounts). The draw merely happens early: how conversations
// spread over the accounts does not change.
//
// How many spares are held follows the new conversations arriving: enough to
// cover those expected while one replacement is dialed, at least one while any
// arrived within a spare's lifetime, none otherwise, and never more than the
// configured cap. Spares are replaced when a conversation arrives and when one
// completes, and they expire unused after the configured time.
//
// A spare holds its account's headroom connection (slotHeadroom): slot
// accounting counts it as free, and a dial that finds the account full closes
// the spare before it retires any pooled session, so a spare never costs a
// request a connection. An account holds at most one spare.

const (
	// warmDialTimeout bounds the background dial of a spare.
	warmDialTimeout = 40 * time.Second
	// warmRateWindow is how far back arrivals count toward their rate.
	warmRateWindow = time.Minute
	// warmDialGuess stands in for the dial time until one has been measured.
	warmDialGuess = 5 * time.Second
	// warmCover is how many times the arrivals expected during one dial the
	// spares are sized for: a burst is uneven, so exactly the average would
	// fall short about half the time.
	warmCover = 2.0
	// warmMaxArrivals bounds the arrival list.
	warmMaxArrivals = 4096
	// Bounds on a measured dial time, so one odd dial cannot size the pool.
	warmMinDial = 500 * time.Millisecond
	warmMaxDial = 30 * time.Second
)

type warmSpare struct {
	conv *conversation
	at   time.Time
}

type warmPool struct {
	mu      sync.Mutex
	spares  map[string]*warmSpare
	dialing map[string]bool
	// placing counts the spares being placed: planned, or with their dial in
	// flight. They count toward the target, so concurrent top-ups do not
	// overshoot it.
	placing int
	// arrivals are when conversations that needed a dial began, kept for the
	// longer of a spare's lifetime and warmRateWindow.
	arrivals []time.Time
	// dialTime is a moving average of how long a spare took to dial; 0 until
	// the first one.
	dialTime time.Duration
	stopped  bool
	refills  sync.WaitGroup
	// slotHeld marks the accounts whose spare dial holds its connection slot
	// but has not finished: that slot already counts as the free connection.
	slotHeld map[string]bool
}

func (p *warmPool) initLocked() {
	if p.spares == nil {
		p.spares = make(map[string]*warmSpare)
	}
	if p.dialing == nil {
		p.dialing = make(map[string]bool)
	}
	if p.slotHeld == nil {
		p.slotHeld = make(map[string]bool)
	}
}

// dropClosedLocked forgets spares whose socket is gone.
func (p *warmPool) dropClosedLocked() {
	for id, s := range p.spares {
		if s.conv.closed.Load() {
			delete(p.spares, id)
		}
	}
}

// liveLocked lists the accounts holding a spare that is still open, oldest
// spare first. Spares dialed in the same clock tick (the clock may be coarse)
// are ordered by account id, so that "the oldest" names the same spare every
// time it is asked: a cap that closes the oldest must close the one listed
// first.
func (p *warmPool) liveLocked() []string {
	ids := make([]string, 0, len(p.spares))
	for id, s := range p.spares {
		if !s.conv.closed.Load() {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := p.spares[ids[i]].at, p.spares[ids[j]].at
		if !a.Equal(b) {
			return a.Before(b)
		}
		return ids[i] < ids[j]
	})
	return ids
}

// pruneArrivalsLocked forgets arrivals too old to matter; with the pool off
// it forgets them all.
func (p *warmPool) pruneArrivalsLocked(now time.Time, ttl time.Duration) {
	if ttl <= 0 {
		p.arrivals = nil
		return
	}
	keep := max(ttl, warmRateWindow)
	i := 0
	for i < len(p.arrivals) && now.Sub(p.arrivals[i]) > keep {
		i++
	}
	if over := len(p.arrivals) - i - warmMaxArrivals; over > 0 {
		i += over
	}
	if i > 0 {
		p.arrivals = append([]time.Time(nil), p.arrivals[i:]...)
	}
}

// noteDialLocked folds one measured dial time into the average.
func (p *warmPool) noteDialLocked(d time.Duration) {
	d = min(max(d, warmMinDial), warmMaxDial)
	if p.dialTime == 0 {
		p.dialTime = d
		return
	}
	p.dialTime = time.Duration(0.7*float64(p.dialTime) + 0.3*float64(d))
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

// SetWarmSpareMax caps how many spares are held at once; 0 leaves the count to
// the arrivals alone. A lower cap closes the surplus now, oldest first.
func (m *Manager) SetWarmSpareMax(limit int) {
	m.warmMax.Store(int64(max(limit, 0)))
	m.trimSpares()
}

// trimSpares closes the oldest spares above the cap.
func (m *Manager) trimSpares() {
	limit := int(m.warmMax.Load())
	if limit <= 0 {
		return
	}
	p := &m.warm
	p.mu.Lock()
	live := p.liveLocked()
	var surplus []*conversation
	for len(live) > limit {
		surplus = append(surplus, p.spares[live[0]].conv)
		delete(p.spares, live[0])
		live = live[1:]
	}
	p.mu.Unlock()
	for _, conv := range surplus {
		conv.closeKeep("spare_over_cap")
	}
}

// WarmSpareAccounts lists the accounts holding a spare a new conversation can
// still use, the oldest first. The server sends the next new conversation to
// one of them.
func (m *Manager) WarmSpareAccounts() []string {
	ttl := m.warmSpareTTL()
	if ttl <= 0 {
		return nil
	}
	p := &m.warm
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for _, id := range p.liveLocked() {
		if time.Since(p.spares[id].at) <= ttl {
			ids = append(ids, id)
		}
	}
	return ids
}

// WarmSpares is how many spares are held now.
func (m *Manager) WarmSpares() int { return len(m.WarmSpareAccounts()) }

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
	// A spare is a connection too: a request waiting for one comes first.
	queued := m.queuedAhead(req.RequestID, acct.ID)
	p := &m.warm
	p.mu.Lock()
	s := p.spares[acct.ID]
	if queued {
		p.mu.Unlock()
		if s != nil {
			m.wakeFor(acct.ID)
		}
		return nil
	}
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
	conv.spareAge = time.Since(s.at)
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

// noteArrival records that a new conversation just needed a dial, or took a
// spare, and tops the pool up.
func (m *Manager) noteArrival() {
	ttl := m.warmSpareTTL()
	if ttl <= 0 {
		return
	}
	p := &m.warm
	p.mu.Lock()
	now := time.Now()
	p.arrivals = append(p.arrivals, now)
	p.pruneArrivalsLocked(now, ttl)
	p.mu.Unlock()
	m.topUpSpares()
}

// warmTarget is how many spares to hold now.
func (m *Manager) warmTarget() int {
	ttl := m.warmSpareTTL()
	if ttl <= 0 {
		return 0
	}
	p := &m.warm
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.pruneArrivalsLocked(now, ttl)
	return warmTargetFor(p.arrivals, now, ttl, p.dialTime, int(m.warmMax.Load()))
}

// warmTargetFor sizes the pool: none when no conversation arrived within a
// spare's lifetime ttl; else enough to cover the arrivals expected while one
// replacement is dialed (dial long), warmCover times over, and at least one;
// never more than limit when that is positive.
func warmTargetFor(arrivals []time.Time, now time.Time, ttl, dial time.Duration, limit int) int {
	window := min(ttl, warmRateWindow)
	recent, inWindow := 0, 0
	for _, at := range arrivals {
		age := now.Sub(at)
		if age <= ttl {
			recent++
		}
		if age <= window {
			inWindow++
		}
	}
	if recent == 0 {
		return 0
	}
	if dial <= 0 {
		dial = warmDialGuess
	}
	want := int(math.Ceil(float64(inWindow) / window.Seconds() * dial.Seconds() * warmCover))
	want = max(want, 1)
	if limit > 0 {
		want = min(want, limit)
	}
	return want
}

// topUpSpares dials in the background the spares the pool lacks.
func (m *Manager) topUpSpares() {
	if m.warmSpareTTL() <= 0 || m.store == nil {
		return
	}
	target := m.warmTarget()
	if target == 0 {
		return
	}
	p := &m.warm
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	p.initLocked()
	p.dropClosedLocked()
	need := target - len(p.spares) - p.placing
	if need > 0 {
		p.placing += need
		p.refills.Add(need)
	}
	p.mu.Unlock()
	for ; need > 0; need-- {
		go m.dialSpare()
	}
}

// dialSpare places and dials one spare.
func (m *Manager) dialSpare() {
	p := &m.warm
	defer p.refills.Done()
	defer func() {
		p.mu.Lock()
		p.placing--
		p.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), warmDialTimeout)
	defer cancel()
	acct, ok := m.drawSpareAccount(ctx)
	if !ok {
		return
	}
	defer func() {
		p.mu.Lock()
		delete(p.dialing, acct.ID)
		delete(p.slotHeld, acct.ID)
		p.mu.Unlock()
	}()
	held := func() {
		p.mu.Lock()
		p.slotHeld[acct.ID] = true
		p.mu.Unlock()
	}
	started := time.Now()
	conv, err := m.dialConversation(ctx, acct, TurnRequest{RequestID: "warm-spare"}, dialOptions{noEvict: true, onSlot: held})
	if err != nil {
		if m.debug.Load() {
			log.Printf("[quick-ws] warm spare of %s not dialed: %s", acct.ID, truncate(err.Error(), 160))
		}
		return
	}
	p.mu.Lock()
	p.noteDialLocked(time.Since(started))
	limit := int(m.warmMax.Load())
	if p.stopped || m.warmSpareTTL() <= 0 || p.spares[acct.ID] != nil || (limit > 0 && len(p.liveLocked()) >= limit) {
		p.mu.Unlock()
		conv.closeKeep("spare_unwanted")
		return
	}
	delete(p.slotHeld, acct.ID)
	p.spares[acct.ID] = &warmSpare{conv: conv, at: time.Now()}
	p.mu.Unlock()
}

// drawSpareAccount draws the account a spare is dialed on, the way a new
// conversation draws its own: weighted by quota left, health and free
// connections, among the accounts that hold no spare and have a connection to
// spare. An account that prompt affinity points new conversations at comes
// first, the most recent first. The account is marked as being dialed.
func (m *Manager) drawSpareAccount(ctx context.Context) (auth.Account, bool) {
	p := &m.warm
	exclude := make(map[string]bool)
	p.mu.Lock()
	p.initLocked()
	p.dropClosedLocked()
	for id := range p.spares {
		exclude[id] = true
	}
	for id := range p.dialing {
		exclude[id] = true
	}
	p.mu.Unlock()
	for _, status := range m.store.Statuses() {
		if !exclude[status.ID] && m.freeSlots(status.ID) < 1 {
			exclude[status.ID] = true
		}
	}
	preferred := m.affinityAccounts()
	draw := func(exclude map[string]bool) (auth.Account, bool) {
		queue := preferred
		pick := func() (auth.Account, error) {
			for len(queue) > 0 {
				id := queue[0]
				queue = queue[1:]
				if !exclude[id] {
					if acct, err := m.store.EnsureAvailable(ctx, id); err == nil {
						return acct, nil
					}
				}
			}
			return m.store.PickAccountExcluding(ctx, exclude, m.ConnectionLoad)
		}
		for range 3 {
			acct, err := pick()
			if err != nil {
				return auth.Account{}, false
			}
			p.mu.Lock()
			taken := p.stopped || p.dialing[acct.ID] || p.spares[acct.ID] != nil
			if !taken {
				p.dialing[acct.ID] = true
			}
			p.mu.Unlock()
			if !taken {
				return acct, true
			}
			// Another placement took it while this one drew.
			exclude[acct.ID] = true
		}
		return auth.Account{}, false
	}
	// Stagger mode keeps unstarted session windows for when no started
	// account can take a spare; a failed held draw releases them.
	if reserve := m.store.StaggerReserve(m.ConnectionLoad, time.Now()); len(reserve) > 0 {
		held := make(map[string]bool, len(exclude)+len(reserve))
		for id := range exclude {
			held[id] = true
		}
		for id := range reserve {
			held[id] = true
		}
		if acct, ok := draw(held); ok {
			return acct, true
		}
	}
	return draw(exclude)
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
	p.pruneArrivalsLocked(time.Now(), ttl)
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

// markWarm notes on a route that its socket was a spare, and for how long the
// spare had been waiting: the dial the conversation did not have to make.
func markWarm(route *Route, conv *conversation) {
	route.Warm = true
	route.SpareAge = conv.spareAge
}
