package auth

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
)

// Soft scheduling priority (docs/internal/gateway-ban-hardening-plan.md
// task 3). It only changes which ready candidates take part in the existing
// weighted draw; quota weighting, connection load factor, failure decay and
// preload factor stay untouched, as do usable(), cooldowns, auth_state and
// the connection manager. off keeps the historical draw; observe computes
// the same decisions for logging without changing the draw; soft applies
// the enabled reserve/drain switches.

// Account lifecycle / selection tiers reported by PickAccountPolicy.
const (
	PriorityTierDrain   = "drain"
	PriorityTierProven  = "proven"
	PriorityTierFresh   = "fresh"
	PriorityTierUnknown = "unknown"
)

// Account priority modes. Keep in sync with config.PriorityMode*.
const (
	PriorityOff     = "off"
	PriorityObserve = "observe"
	PrioritySoft    = "soft"
	// PriorityAuto is the feedback-driven scheduler: it always reserves
	// fresh accounts and progressively releases just enough of them to keep
	// a small, demand-derived connection headroom on the existing stock. It
	// ignores the legacy static soft thresholds and always enables the
	// adaptive low-balance drain rule for simple one-shot requests.
	PriorityAuto = "auto"
)

// Fallback reasons recorded for each selection. They are a small fixed set so
// logs and Prometheus labels stay bounded.
const (
	PriorityFallbackOff             = "off"
	PriorityFallbackNone            = "none"
	PriorityFallbackDrain           = "drain_selected"
	PriorityFallbackDrainEmpty      = "drain_empty"
	PriorityFallbackDrainFallback   = "drain_fallback"
	PriorityFallbackFreshBlocked    = "fresh_blocked"
	PriorityFallbackNoStockFresh    = "no_stock_fresh"
	PriorityFallbackFreeFresh       = "free_connections_fresh"
	PriorityFallbackCapacityUnknown = "capacity_unknown_fresh"
	PriorityFallbackRunwayFresh     = "runway_fresh"
	PriorityFallbackRunwayUnknown   = "runway_unknown_fresh"
	PriorityFallbackTrialFresh      = "runway_trial_fresh"
	PriorityFallbackHysteresisFresh = "hysteresis_fresh"
	PriorityFallbackAutoFresh       = "auto_step_fresh"
)

// quotaDrainMaxAge is how old a quota reading may be for an account to enter
// the drain pool. The background refresher measures each account every ten
// minutes; a reading older than this is treated as uncertain rather than
// trusted for a low-balance safety decision.
const quotaDrainMaxAge = 15 * time.Minute

type priorityConfigState struct {
	settings PrioritySettings
	gen      uint64
}

// PrioritySettings is the soft scheduling configuration pushed from the
// server's config. Zero values mean off, matching the defaults of the
// enabled switches.
type PrioritySettings struct {
	Mode                   string
	ReserveFresh           bool
	MinRunwaySec           int
	MinFreeConnections     int
	DrainSimple            bool
	DrainMaxMonthlyLeft    int
	DrainMinRemainingUnits int
	HysteresisSec          int
}

// PickOptions describes one new-conversation account selection request.
type PickOptions struct {
	// Exclude names accounts already tried by this request (or otherwise
	// excluded for this request only). It must not influence global
	// hysteresis commits.
	Exclude map[string]bool
	// Allowed, when non-nil, restricts candidates to the named accounts
	// inside the store lock. The server passes the accounts a request
	// already attempted once max_account_rotations is reached so a
	// concurrent Reload cannot add a selectable account outside the cap.
	Allowed map[string]bool
	// Selector applies the request API key's account routing: an allowlist,
	// accounts reserved by other keys, and per-account weight multipliers.
	Selector *AccountSelector
	// Saturated names accounts with no free Quick connection right now.
	// They are left out of the selectable pool for this pick, but still
	// count as existing candidates for the drain fallback and fresh-reserve
	// capacity decision (so a saturated ordinary stock account keeps a
	// normal request from falling back to drain, and lets the caller queue).
	Saturated map[string]bool
	Load      LoadFunc
	// OnlyAccount, when set, restricts this pick to that one account. The
	// server uses it for same-account retries (stale connection or token
	// refresh) so they cannot silently consume another distinct account
	// against max_account_rotations; callers fall back to an ordinary pick
	// only when the rotation cap still allows one.
	OnlyAccount string
	// Simple marks a request already confirmed by the server's conservative
	// simple one-shot classifier. Only soft + drain_simple uses it to choose
	// from the drain pool; sticky/pending/session-affinity requests never
	// reach this selection path.
	Simple bool
	// CommitHysteresis allows a real global capacity pressure in soft mode
	// to start or extend the fresh-open hysteresis window. The server sets
	// it only for the first selection attempt of a request; retries,
	// warm-spare draws and PickAccountExcluding never commit. A non-empty
	// Exclude also prevents a commit.
	CommitHysteresis bool
	// AutoRelease allows auto mode to open fresh accounts for this pick.
	// The server sets it for real request selections (including retries);
	// warm-spare draws, eligibility probes and AccountAllowedForNewTurn
	// leave it false.
	AutoRelease bool
}

// PickResult reports the selected account and what the priority decision
// did, for observation and tests.
type PickResult struct {
	Account Account
	// Tier is the selected account's classified tier: drain, proven, fresh
	// or unknown. In off mode it is always the lifecycle tier (never drain).
	Tier string
	// Fallback is the bounded reason this tier/candidate pool was chosen.
	Fallback string
	// Mode is the priority mode that was in effect for this pick.
	Mode string
	// Simple echoes PickOptions.Simple.
	Simple bool
	// FreshReserveTriggered reports that the reserve decision allowed fresh
	// candidates in this pick; FreshReserveBlocked reports that fresh
	// candidates existed but were held back. In observe mode both report
	// what soft would have decided without changing the draw.
	FreshReserveTriggered bool
	FreshReserveBlocked   bool
	// DrainSelected is true only when mode is soft/auto and the selected
	// account actually came from the drain pool (simple drain choice or
	// only-drain fallback). Observe/off and every other route report false.
	DrainSelected bool
	// FreshReleased is the number of fresh accounts auto mode opened for
	// this pick. It is zero in off/observe/soft.
	FreshReleased int
}

// SetAccountPriority installs the soft scheduling settings. Normalizes the
// mode and clears the fresh-open hysteresis when soft mode or hysteresis is
// off, so switching modes does not carry a stale hold across.
func (s *Store) SetAccountPriority(p PrioritySettings) {
	switch strings.ToLower(strings.TrimSpace(p.Mode)) {
	case PriorityObserve:
		p.Mode = PriorityObserve
	case PrioritySoft:
		p.Mode = PrioritySoft
	case PriorityAuto:
		p.Mode = PriorityAuto
	default:
		p.Mode = PriorityOff
	}
	s.priorityMu.Lock()
	var gen uint64
	oldMode := ""
	if cur := s.priority.Load(); cur != nil {
		gen = cur.gen
		oldMode = cur.settings.Mode
	}
	s.priority.Store(&priorityConfigState{settings: p, gen: gen + 1})
	if oldMode != p.Mode || p.Mode != PriorityAuto {
		s.autoReleased = nil
	}
	if p.Mode != PrioritySoft || p.HysteresisSec <= 0 {
		s.freshOpenUntil = time.Time{}
	}
	s.priorityMu.Unlock()
}

func (s *Store) prioritySnapshot() (PrioritySettings, uint64) {
	if st := s.priority.Load(); st != nil {
		return st.settings, st.gen
	}
	return PrioritySettings{Mode: PriorityOff}, 0
}

func (s *Store) prioritySettings() PrioritySettings {
	settings, _ := s.prioritySnapshot()
	return settings
}

// priorityDrainEnabled reports whether low-balance proven accounts may be
// used for simple one-shot requests. Auto always enables the adaptive rule.
func priorityDrainEnabled(settings PrioritySettings) bool {
	return settings.Mode == PriorityAuto || settings.DrainSimple
}

// NoteFirstUse records that a turn actually started executing on an account:
// FirstUsedAt is set once and never changed afterwards, and the lifecycle
// marker is set so the account is known from then on. It reports whether
// this call recorded the first use.
func (s *Store) NoteFirstUse(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runtime[id]
	if !ok {
		return false
	}
	if rt.firstUsedAt > 0 {
		if !rt.usageTracked {
			rt.usageTracked = true
			rt.dirty = true
		}
		return false
	}
	rt.firstUsedAt = time.Now().Unix()
	rt.usageTracked = true
	rt.dirty = true
	return true
}

// AccountLifecycleTier reports the account's lifecycle tier only: proven,
// fresh or unknown. Routes that take precedence over the soft priority policy
// (sticky conversations, pending tool calls, warm spares) report this and
// never report drain.
func (s *Store) AccountLifecycleTier(id string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return lifecycleTier(s.runtime[id])
}

// AccountPriorityTier reports the account's current selecting tier. Drain is
// reported only in soft mode when drain_simple is enabled and the account is
// an available drain candidate; off and observe report only the lifecycle
// tier here.
func (s *Store) AccountPriorityTier(id string) string {
	settings := s.prioritySettings()
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	rt := s.runtime[id]
	tier := lifecycleTier(rt)
	if (settings.Mode != PrioritySoft && settings.Mode != PriorityAuto) || tier != PriorityTierProven || !priorityDrainEnabled(settings) {
		return tier
	}
	a := s.accountLocked(id)
	if a == nil || !a.usable() || !s.availableLocked(a, now) {
		return tier
	}
	if drainEligible(rt, now, settings) {
		return PriorityTierDrain
	}
	return tier
}

func lifecycleTier(rt *accountRuntime) string {
	if rt == nil {
		return PriorityTierUnknown
	}
	if rt.firstUsedAt > 0 {
		return PriorityTierProven
	}
	if rt.usageTracked {
		return PriorityTierFresh
	}
	return PriorityTierUnknown
}

// quotaRemainingUnits returns the conservative remaining units of a quota
// window using the same "larger use wins" rule as quotaLeft: whichever of the
// used/limit and percent readings says more is used decides the remainder.
// A window with no usable limit, already exhausted, or with zero remaining
// units reports ok=false.
func quotaRemainingUnits(used, limit, percent int) (int64, bool) {
	if limit <= 0 {
		return 0, false
	}
	if used < 0 {
		used = 0
	}
	if percent < 0 {
		percent = 0
	}
	exhausted := used >= limit || percent >= 100
	leftUsed := int64(limit) - int64(used)
	leftPercent := int64(limit)
	if percent > 0 {
		if percent > 100 {
			percent = 100
		}
		leftPercent = int64(limit) * int64(100-percent) / 100
	}
	left := min(leftUsed, leftPercent)
	if left < 0 {
		left = 0
	}
	if exhausted || left <= 0 {
		return left, false
	}
	return left, true
}

// drainEligible reports whether a proven, healthy ready account may be used
// by the drain pool: a fresh, non-expired quota reading with monthly left at
// or below the low-balance ceiling and both monthly and session left strictly
// positive and at or above the safety margin. A missing, stale or
// reset-crossed reading is treated as uncertain and keeps the account out of
// drain.
func drainEligible(rt *accountRuntime, now time.Time, settings PrioritySettings) bool {
	if rt == nil || rt.firstUsedAt <= 0 {
		return false
	}
	q := rt.quota
	if q == nil || q.UpdatedAt <= 0 || q.MonthlySoft {
		return false
	}
	updated := time.Unix(q.UpdatedAt, 0)
	age := now.Sub(updated)
	if age < 0 || age > quotaDrainMaxAge {
		return false
	}
	nowUnix := now.Unix()
	if q.MonthlyResetsAt > 0 && nowUnix >= q.MonthlyResetsAt && q.UpdatedAt < q.MonthlyResetsAt {
		return false
	}
	if q.SessionResetsAt > 0 && nowUnix >= q.SessionResetsAt && q.UpdatedAt < q.SessionResetsAt {
		return false
	}
	if q.TrialExpiresAt > 0 && q.TrialExpiresAt <= nowUnix {
		return false
	}
	if q.TrialStatus != "" && !strings.EqualFold(q.TrialStatus, "ACTIVE") {
		return false
	}
	monthlyLeft, monthlyOK := quotaRemainingUnits(q.MonthlyUsed, q.MonthlyLimit, q.MonthlyPercent)
	sessionLeft, sessionOK := quotaRemainingUnits(q.SessionUsed, q.SessionLimit, q.SessionPercent)
	if !monthlyOK || !sessionOK {
		return false
	}
	maxMonthlyLeft := int64(settings.DrainMaxMonthlyLeft)
	minLeft := int64(settings.DrainMinRemainingUnits)
	if settings.Mode == PriorityAuto {
		// Auto derives the tail-quota ceiling from the account's own monthly
		// limit instead of a fixed config value: the last ~10% of a quota
		// window is used only for conservative simple one-shot requests.
		limit := int64(q.MonthlyLimit)
		maxMonthlyLeft = limit / 10
		if maxMonthlyLeft < 10 {
			maxMonthlyLeft = 10
		}
		if maxMonthlyLeft > limit {
			maxMonthlyLeft = limit
		}
		minLeft = 10
		if limit > 0 && minLeft > limit/4 {
			minLeft = limit / 4
		}
		if minLeft < 1 {
			minLeft = 1
		}
	}
	if minLeft < 1 {
		// Even when no extra safety margin is configured, a drain account
		// must have quota left (never exhausted).
		minLeft = 1
	}
	if monthlyLeft < minLeft || sessionLeft < minLeft {
		return false
	}
	if monthlyLeft > maxMonthlyLeft {
		return false
	}
	return true
}

type priorityCandidate struct {
	id        string
	weight    float64
	tier      string // drain/proven/fresh/unknown
	drain     bool
	lifecycle string
	saturated bool
	free      int
	capacity  int
	loadKnown bool
}

// readyCandidates gathers ready accounts with their weights and tiers, then
// applies the connection load outside the store lock. Accounts in Exclude
// are omitted entirely; accounts in Saturated stay in ready (flagged) so the
// policy can see that non-drain stock exists even when it cannot take a
// connection right now, while selection still leaves them out.
func (s *Store) readyCandidates(opts PickOptions, settings PrioritySettings, now time.Time) (ready []priorityCandidate, hasEnabled bool) {
	s.mu.RLock()
	ready = make([]priorityCandidate, 0, len(s.accounts))
	for _, a := range s.accounts {
		if !a.usable() {
			continue
		}
		if !opts.Selector.Permits(a.ID) {
			continue
		}
		hasEnabled = true
		if opts.OnlyAccount != "" && a.ID != opts.OnlyAccount {
			continue
		}
		if opts.Allowed != nil && !opts.Allowed[a.ID] {
			continue
		}
		if opts.Exclude[a.ID] || !s.availableLocked(a, now) {
			continue
		}
		rt := s.runtime[a.ID]
		lifecycle := lifecycleTier(rt)
		drain := lifecycle == PriorityTierProven && priorityDrainEnabled(settings) &&
			(settings.Mode == PrioritySoft || settings.Mode == PriorityObserve || settings.Mode == PriorityAuto) &&
			drainEligible(rt, now, settings)
		tier := lifecycle
		if drain && (settings.Mode == PrioritySoft || settings.Mode == PriorityAuto) {
			// Observe reports only the lifecycle tier of the account it
			// actually drew; its planned drain choice stays in Fallback.
			tier = PriorityTierDrain
		}
		ready = append(ready, priorityCandidate{
			id:        a.ID,
			weight:    s.weightLocked(a.ID, now) * opts.Selector.Multiplier(a.ID),
			tier:      tier,
			drain:     drain,
			lifecycle: lifecycle,
			saturated: opts.Saturated[a.ID],
		})
	}
	s.mu.RUnlock()

	for i := range ready {
		if opts.Load != nil {
			free, capacity := opts.Load(ready[i].id)
			ready[i].free = free
			ready[i].capacity = capacity
			ready[i].loadKnown = capacity > 0
			ready[i].weight *= loadFactor(free, capacity)
		}
	}
	return ready, hasEnabled
}

// PickAccountPolicy selects an available account under the soft priority
// policy. It preserves PickAccountExcluding's weighted draw and returns the
// selected account plus the tier/fallback observation. off and observe draw
// from exactly the same candidate list, weights and random sequence as the
// historical picker; only soft changes the candidate pool.
func (s *Store) PickAccountPolicy(ctx context.Context, opts PickOptions) (PickResult, error) {
	settings, gen := s.prioritySnapshot()
	now := time.Now()
	ready, hasEnabled := s.readyCandidates(opts, settings, now)
	if !hasEnabled {
		if opts.Selector.Restricted() {
			return PickResult{}, ErrNoRoutedAccount
		}
		return PickResult{}, errors.New("no enabled quick accounts")
	}
	if len(ready) == 0 {
		return PickResult{}, ErrAllCoolingDown
	}

	selectable := make([]int, 0, len(ready))
	total := 0.0
	for i := range ready {
		if ready[i].saturated {
			continue
		}
		selectable = append(selectable, i)
		total += ready[i].weight
	}
	if len(selectable) == 0 {
		return PickResult{}, ErrAllCoolingDown
	}

	mode := settings.Mode
	result := PickResult{Mode: mode, Simple: opts.Simple}
	selected := selectable
	subtotal := total
	if mode == PrioritySoft || mode == PriorityObserve || mode == PriorityAuto {
		commit := mode == PrioritySoft && opts.CommitHysteresis && len(opts.Exclude) == 0
		if mode == PriorityAuto {
			commit = opts.CommitHysteresis || opts.AutoRelease
		}
		plan := s.planPriority(ready, settings, opts.Simple, now, commit, gen)
		if plan.freshTriggered {
			result.FreshReserveTriggered = true
		}
		if plan.freshBlocked {
			result.FreshReserveBlocked = true
		}
		result.Fallback = plan.fallback
		result.FreshReleased = plan.freshReleased
		if mode == PrioritySoft || mode == PriorityAuto {
			if len(plan.selected) == 0 {
				return PickResult{Mode: mode, Simple: opts.Simple, Fallback: plan.fallback,
					FreshReserveTriggered: plan.freshTriggered, FreshReserveBlocked: plan.freshBlocked,
					FreshReleased: plan.freshReleased}, ErrAllCoolingDown
			}
			selected = plan.selected
			subtotal = 0
			for _, i := range selected {
				subtotal += ready[i].weight
			}
		}
	} else {
		result.Fallback = PriorityFallbackOff
	}

	idx := drawPriorityCandidate(ready, selected, subtotal, s.random)
	chosen := ready[idx]
	result.Tier = chosen.tier
	if (mode == PrioritySoft || mode == PriorityAuto) && chosen.drain {
		result.DrainSelected = true
	}
	// In observe mode the selection is unchanged; report the selected
	// account's lifecycle tier while keeping the plan's fallback/trigger
	// flags computed above for observation only.

	acct, err := s.EnsureFresh(ctx, chosen.id, false)
	if err != nil {
		return result, err
	}
	result.Account = acct
	return result, nil
}

// PickAccountExcluding keeps the historical API and applies the installed
// priority policy as an ordinary (non-simple) new-conversation pick. It never
// commits the global fresh hysteresis (used by warm-spare draws and tests).
func (s *Store) PickAccountExcluding(ctx context.Context, exclude map[string]bool, load LoadFunc) (Account, error) {
	res, err := s.PickAccountPolicy(ctx, PickOptions{Exclude: exclude, Load: load})
	if err != nil {
		return Account{}, err
	}
	return res.Account, nil
}

// drawPriorityCandidate draws from indices (in their ready order) with one
// random call, preserving the historical draw formula exactly when indices is
// every selectable candidate.
func drawPriorityCandidate(ready []priorityCandidate, indices []int, total float64, random func() float64) int {
	chosen := indices[len(indices)-1]
	draw := random() * total
	for _, i := range indices {
		if draw < ready[i].weight {
			return i
		}
		draw -= ready[i].weight
	}
	return chosen
}

type priorityPlan struct {
	selected       []int
	fallback       string
	freshTriggered bool
	freshBlocked   bool
	freshReleased  int
	triggerFresh   bool // whether to start/extend the hysteresis hold
}

// planPriority computes the candidate subset for soft/observe. When commit
// is false (observe, request-level retries/excludes, warm-spare eligibility
// checks) it never modifies the hysteresis state.
func (s *Store) planPriority(ready []priorityCandidate, settings PrioritySettings, simple bool, now time.Time, commit bool, gen uint64) priorityPlan {
	if settings.Mode == PriorityAuto {
		return s.planAutoPriority(ready, settings, simple, now, commit, gen)
	}
	var drainSel, stockSel, stockAll, freshSel, freshAll []int
	for i, c := range ready {
		switch {
		case c.drain:
			if !c.saturated {
				drainSel = append(drainSel, i)
			}
		case c.lifecycle == PriorityTierFresh:
			freshAll = append(freshAll, i)
			if !c.saturated {
				freshSel = append(freshSel, i)
			}
		default:
			// proven (non-drain) or unknown
			stockAll = append(stockAll, i)
			if !c.saturated {
				stockSel = append(stockSel, i)
			}
		}
	}
	hasNonDrainAll := len(stockAll) > 0 || len(freshAll) > 0

	// Simple one-shot requests prefer the low-balance drain pool when it has
	// an account that can take a connection right now; if not, they fall
	// through to the normal stock selection (and then fresh as the ordinary
	// rules allow).
	if simple && settings.DrainSimple && len(drainSel) > 0 {
		return priorityPlan{selected: drainSel, fallback: PriorityFallbackDrain}
	}

	noDrain := simple && settings.DrainSimple && len(drainSel) == 0
	withNoDrain := func(p priorityPlan) priorityPlan {
		if noDrain && p.fallback == PriorityFallbackNone {
			p.fallback = PriorityFallbackDrainEmpty
		}
		return p
	}

	if settings.ReserveFresh {
		// No existing non-fresh stock at all: fresh keeps the pool from a
		// false exhaustion. If fresh exists only saturated, the selected set
		// is empty and the caller queues for it rather than falling to drain.
		if len(stockAll) == 0 {
			if len(freshAll) > 0 {
				// All fresh accounts saturated: selected is empty so the
				// caller queues, and freshTriggered stays false because no
				// fresh account can actually take the request.
				return withNoDrain(priorityPlan{selected: freshSel, fallback: PriorityFallbackNoStockFresh, freshTriggered: len(freshSel) > 0})
			}
			return withNoDrain(priorityPlan{selected: drainSel, fallback: PriorityFallbackDrainFallback})
		}

		pressure, reason := s.freshReservePressure(ready, stockAll, settings, now)
		if !pressure && len(stockSel) == 0 && len(freshSel) > 0 {
			// All existing stock is saturated right now (or has no selectable
			// member) while fresh accounts have free connections: treat that
			// overflow as pressure to open fresh instead of making the caller
			// queue on saturated stock even when the free-connection trigger
			// is configured as 0.
			pressure, reason = true, PriorityFallbackFreeFresh
		}
		open := pressure
		hysteresis := false
		if !open && settings.HysteresisSec > 0 && s.freshHysteresisActive(now) {
			open = true
			hysteresis = true
		}
		if open {
			selected := make([]int, 0, len(stockSel)+len(freshSel))
			selected = append(selected, stockSel...)
			selected = append(selected, freshSel...)
			p := priorityPlan{selected: selected, fallback: reason, triggerFresh: pressure}
			if hysteresis {
				p.fallback = PriorityFallbackHysteresisFresh
			}
			// Only a fresh account that can actually take a connection is a
			// trigger: an all-saturated fresh pool is treated as no
			// selectable fresh (the caller queues), and must not open the
			// global hysteresis hold.
			if len(freshSel) > 0 {
				p.freshTriggered = true
			} else {
				p.triggerFresh = false
				p.fallback = PriorityFallbackNone
			}
			if p.fallback == "" {
				p.fallback = PriorityFallbackNone
			}
			if commit && p.triggerFresh && len(freshSel) > 0 {
				s.setFreshHysteresis(now, gen)
			}
			return withNoDrain(p)
		}
		p := priorityPlan{selected: stockSel, fallback: PriorityFallbackNone}
		if len(freshSel) > 0 {
			p.freshBlocked = true
			p.fallback = PriorityFallbackFreshBlocked
		}
		return withNoDrain(p)
	}

	// Reserve disabled: fresh is not held back, but drain accounts are still
	// not chosen as ordinary new conversations when any other candidate
	// exists, even one currently saturated (the caller then queues for it).
	normals := make([]int, 0, len(stockSel)+len(freshSel))
	normals = append(normals, stockSel...)
	normals = append(normals, freshSel...)
	if len(normals) > 0 {
		return withNoDrain(priorityPlan{selected: normals, fallback: PriorityFallbackNone})
	}
	if hasNonDrainAll {
		return withNoDrain(priorityPlan{fallback: PriorityFallbackNone})
	}
	if len(drainSel) > 0 {
		return priorityPlan{selected: drainSel, fallback: PriorityFallbackDrainFallback}
	}
	return withNoDrain(priorityPlan{fallback: PriorityFallbackDrainFallback})
}

// autoReleasedSnapshot returns the fresh accounts auto mode has already
// opened on previous committed picks.
func (s *Store) autoReleasedSnapshot() map[string]bool {
	s.priorityMu.Lock()
	defer s.priorityMu.Unlock()
	if len(s.autoReleased) == 0 {
		return nil
	}
	out := make(map[string]bool, len(s.autoReleased))
	for id := range s.autoReleased {
		out[id] = true
	}
	return out
}

// markAutoReleased records just-opened fresh accounts for future picks. The
// generation check drops a stale decision racing a configuration change.
func (s *Store) markAutoReleased(ids []string, gen uint64) {
	if len(ids) == 0 {
		return
	}
	s.priorityMu.Lock()
	defer s.priorityMu.Unlock()
	cur := s.priority.Load()
	if cur == nil || cur.gen != gen || cur.settings.Mode != PriorityAuto {
		return
	}
	if s.autoReleased == nil {
		s.autoReleased = make(map[string]bool)
	}
	for _, id := range ids {
		s.autoReleased[id] = true
	}
}

// planAutoPriority is the feedback-driven scheduler used by PriorityAuto.
// It does not trust burn history, fixed runway seconds or static free-connect
// thresholds: it measures the live connection utilisation of the already
// available stock, targets a small headroom proportional to that usage, and
// opens only enough fresh accounts to cover the measured deficit.
//
// Fresh accounts stay reserved until a real new-conversation pick commits
// them. Once opened they count as stock for capacity decisions even before
// their first turn, which prevents every concurrent pick from releasing
// another whole batch. Accounts opened in auto mode are remembered in the
// process; a restart loses only that small opened set, while accounts that
// actually started a turn remain proven through FirstUsedAt.
func (s *Store) planAutoPriority(ready []priorityCandidate, settings PrioritySettings, simple bool, now time.Time, commit bool, gen uint64) priorityPlan {
	released := s.autoReleasedSnapshot()
	var drainSel, stockSel, stockAll, freshSel, freshAll []int
	for i, c := range ready {
		switch {
		case c.drain:
			if !c.saturated {
				drainSel = append(drainSel, i)
			}
		case c.lifecycle == PriorityTierFresh:
			if released[c.id] {
				stockAll = append(stockAll, i)
				if !c.saturated {
					stockSel = append(stockSel, i)
				}
			} else {
				freshAll = append(freshAll, i)
				if !c.saturated {
					freshSel = append(freshSel, i)
				}
			}
		default:
			stockAll = append(stockAll, i)
			if !c.saturated {
				stockSel = append(stockSel, i)
			}
		}
	}

	// Simple one-shot requests prefer the adaptive tail-quota drain pool,
	// exactly like soft+drain_simple, but auto derives the tail ceiling from
	// each account's monthly limit (last ~10%) instead of a config knob.
	if simple && len(drainSel) > 0 {
		return priorityPlan{selected: drainSel, fallback: PriorityFallbackDrain}
	}
	noDrain := simple && len(drainSel) == 0
	withNoDrain := func(p priorityPlan) priorityPlan {
		if noDrain && p.fallback == PriorityFallbackNone {
			p.fallback = PriorityFallbackDrainEmpty
		}
		return p
	}

	if len(stockAll) == 0 && len(freshAll) == 0 {
		if len(drainSel) > 0 {
			return withNoDrain(priorityPlan{selected: drainSel, fallback: PriorityFallbackDrainFallback})
		}
		return withNoDrain(priorityPlan{fallback: PriorityFallbackNone})
	}

	perAccount := 5
	for _, i := range freshSel {
		if ready[i].loadKnown && ready[i].capacity > 0 {
			perAccount = ready[i].capacity
			break
		}
	}
	if perAccount < 1 {
		perAccount = 1
	}

	// Measure the stock that is already available (proven/unknown plus
	// already-opened fresh accounts). Unreleased fresh accounts are never
	// counted here, so their quota cannot hide a stock shortage.
	allStockKnown := len(stockAll) > 0
	freeSum, usedSum := 0, 0
	for _, i := range stockAll {
		c := ready[i]
		if !c.loadKnown {
			allStockKnown = false
			continue
		}
		cap := c.capacity
		if cap < 0 {
			cap = 0
		}
		free := c.free
		if free < 0 {
			free = 0
		}
		if free > cap {
			free = cap
		}
		freeSum += free
		usedSum += cap - free
	}
	// Keep about 10% of live stock connections free as burst headroom; at
	// low traffic that floor is one connection. This is derived from
	// observed usage, not from a fixed concurrency or seconds threshold.
	targetFree := 1
	if usedSum > 0 {
		targetFree = (usedSum + 9) / 10
		if targetFree < 1 {
			targetFree = 1
		}
	}

	needCapacity := 0
	switch {
	case len(stockAll) == 0:
		needCapacity = perAccount
	case len(stockSel) == 0 && len(freshSel) > 0:
		needCapacity = perAccount
		if allStockKnown && targetFree-freeSum > needCapacity {
			needCapacity = targetFree - freeSum
		}
	case allStockKnown && freeSum < targetFree:
		needCapacity = targetFree - freeSum
	}
	// Unknown load readings deliberately do not force fresh open while
	// selectable stock still exists (a restart must not dump every fresh
	// account into rotation because a burn/load reading is unavailable).

	var releaseIdx []int
	if needCapacity > 0 && len(freshSel) > 0 {
		order := append([]int(nil), freshSel...)
		sort.Slice(order, func(a, b int) bool { return ready[order[a]].id < ready[order[b]].id })
		added := 0
		for _, i := range order {
			releaseIdx = append(releaseIdx, i)
			cap := ready[i].capacity
			if !ready[i].loadKnown || cap <= 0 {
				cap = perAccount
			}
			added += cap
			if added >= needCapacity {
				break
			}
		}
	}
	// Only a real new-conversation first selection may open fresh accounts.
	// Warm-spare dials, eligibility probes, retries with Exclude and
	// AccountAllowedForNewTurn pass commit=false and may only use stock
	// (including fresh accounts already opened earlier).
	var opened []int
	if commit && len(releaseIdx) > 0 {
		opened = releaseIdx
		ids := make([]string, len(opened))
		for j, i := range opened {
			ids[j] = ready[i].id
		}
		s.markAutoReleased(ids, gen)
	}

	selected := make([]int, 0, len(stockSel)+len(opened))
	selected = append(selected, stockSel...)
	selected = append(selected, opened...)
	plan := priorityPlan{selected: selected, freshReleased: len(opened)}
	switch {
	case len(opened) > 0 && len(stockAll) == 0:
		plan.fallback = PriorityFallbackNoStockFresh
		plan.freshTriggered = true
	case len(opened) > 0:
		plan.fallback = PriorityFallbackAutoFresh
		plan.freshTriggered = true
	case len(freshSel) > 0:
		plan.fallback = PriorityFallbackFreshBlocked
		plan.freshBlocked = true
	default:
		plan.fallback = PriorityFallbackNone
	}
	return withNoDrain(plan)
}

// freshReservePressure evaluates whether existing stock has enough capacity
// for fresh accounts to stay reserved. Unavailable load/runway readings fall
// back to allowing fresh (the conservative choice for not starving traffic).
// The runway is computed from the stock candidates only: reserved fresh
// accounts and drain accounts never hide a stock shortage.
func (s *Store) freshReservePressure(ready []priorityCandidate, stock []int, settings PrioritySettings, now time.Time) (bool, string) {
	if settings.MinFreeConnections > 0 {
		freeSum, capSum := 0, 0
		unknown := false
		for _, i := range stock {
			if !ready[i].loadKnown {
				unknown = true
				continue
			}
			free, capacity := ready[i].free, ready[i].capacity
			if free < 0 {
				free = 0
			}
			freeSum += free
			capSum += capacity
		}
		if unknown || capSum <= 0 {
			return true, PriorityFallbackCapacityUnknown
		}
		if freeSum < settings.MinFreeConnections {
			return true, PriorityFallbackFreeFresh
		}
	}
	if settings.MinRunwaySec > 0 {
		return s.stockReserveRunwayPressure(ready, stock, settings, now)
	}
	return false, ""
}

// stockReserveRunwayPressure computes the monthly runway of the stock
// candidates only, using capacity.go's exhausted/trial rules and the pool's
// observed monthly burn rate over its minimum window. Missing stock readings
// and an unknown burn rate conservatively allow fresh; a trial ending within
// the runway threshold or before the monthly reset is pressure too.
func (s *Store) stockReserveRunwayPressure(ready []priorityCandidate, stock []int, settings PrioritySettings, now time.Time) (bool, string) {
	minSec := int64(settings.MinRunwaySec)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var unitsLeft int64
	for _, i := range stock {
		rt := s.runtime[ready[i].id]
		if rt == nil || rt.quota == nil || rt.quota.MonthlyLimit <= 0 || rt.quota.UpdatedAt <= 0 {
			return true, PriorityFallbackRunwayUnknown
		}
		q := rt.quota
		updated := time.Unix(q.UpdatedAt, 0)
		age := now.Sub(updated)
		if age < 0 || age > quotaDrainMaxAge {
			return true, PriorityFallbackRunwayUnknown
		}
		if q.MonthlyResetsAt > 0 && now.Unix() >= q.MonthlyResetsAt && q.UpdatedAt < q.MonthlyResetsAt {
			return true, PriorityFallbackRunwayUnknown
		}
		if q.TrialExpiresAt > 0 {
			if q.TrialExpiresAt <= now.Unix() {
				// The trial has already ended: this account keeps no quota.
				continue
			}
			if q.MonthlyResetsAt > q.TrialExpiresAt || q.TrialExpiresAt-now.Unix() <= minSec {
				return true, PriorityFallbackTrialFresh
			}
		}
		if monthlyExhausted(q) {
			continue
		}
		left, ok := quotaRemainingUnits(q.MonthlyUsed, q.MonthlyLimit, q.MonthlyPercent)
		if !ok {
			continue
		}
		unitsLeft += left
	}
	units, window := s.capacity.burn(now)
	if window < capacityMinWindow || units <= 0 {
		return true, PriorityFallbackRunwayUnknown
	}
	burnPerHour := float64(units) / window.Hours()
	runwaySec := float64(unitsLeft) / burnPerHour * 3600
	if runwaySec < float64(minSec) {
		return true, PriorityFallbackRunwayFresh
	}
	return false, ""
}

func (s *Store) freshHysteresisActive(now time.Time) bool {
	if now.IsZero() {
		return false
	}
	s.priorityMu.Lock()
	defer s.priorityMu.Unlock()
	return now.Before(s.freshOpenUntil)
}

func (s *Store) setFreshHysteresis(now time.Time, gen uint64) {
	s.priorityMu.Lock()
	defer s.priorityMu.Unlock()
	cur := s.priority.Load()
	if cur == nil || cur.gen != gen || cur.settings.Mode != PrioritySoft || cur.settings.HysteresisSec <= 0 {
		return
	}
	until := now.Add(time.Duration(cur.settings.HysteresisSec) * time.Second)
	if until.After(s.freshOpenUntil) {
		s.freshOpenUntil = until
	}
}

// AccountAllowedForNewTurn reports whether the priority policy would include
// id in the preferred candidate set for a new conversation. It is used to
// validate an already-dialed warm spare without changing the draw or
// advancing hysteresis. In off/observe it always returns true (selection is
// unchanged there).
func (s *Store) AccountAllowedForNewTurn(id string, opts PickOptions) (allowed, drainSelected bool) {
	if !opts.Selector.Permits(id) {
		return false, false
	}
	if opts.OnlyAccount != "" && id != opts.OnlyAccount {
		return false, false
	}
	if opts.Allowed != nil && !opts.Allowed[id] {
		return false, false
	}
	settings, gen := s.prioritySnapshot()
	if settings.Mode != PrioritySoft && settings.Mode != PriorityAuto {
		return true, false
	}
	now := time.Now()
	ready, hasEnabled := s.readyCandidates(opts, settings, now)
	if !hasEnabled || len(ready) == 0 {
		return false, false
	}
	plan := s.planPriority(ready, settings, opts.Simple, now, false, gen)
	if len(plan.selected) == 0 {
		return false, false
	}
	for _, i := range plan.selected {
		if ready[i].id == id {
			return true, ready[i].drain
		}
	}
	return false, false
}
