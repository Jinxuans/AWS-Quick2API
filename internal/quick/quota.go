package quick

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"quick2api/internal/auth"
)

const (
	// quotaTurns re-measures an account after this many completed turns,
	// whatever its snapshot's age: the accounts in use change fastest.
	quotaTurns = 20
	// quotaTick is how often the refresher looks for accounts that are due.
	quotaTick = 20 * time.Second
	// quotaMaxPerMinute caps the refresher's reads, so a large pool's usage
	// requests spread out instead of going out at once.
	quotaMaxPerMinute = 30
	// quotaRetry spaces out attempts for an account whose last one failed.
	quotaRetry   = 5 * time.Minute
	quotaTimeout = 20 * time.Second
)

// StartQuotaRefresher keeps every enabled account's quota snapshot current,
// so account selection works from live numbers. An account is measured when
// its snapshot is missing, older than interval, or quotaTurns turns behind.
func (m *Manager) StartQuotaRefresher(ctx context.Context, interval time.Duration) {
	m.quotaEvery.Store(int64(interval))
	go func() {
		// Gateway accounts imported from the desktop app carry no edition yet;
		// refresh them first so the list shows their plan and overage quota
		// without waiting behind older social readings.
		m.refreshGatewayEditions(ctx)
		failed := map[string]time.Time{}
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if interval := time.Duration(m.quotaEvery.Load()); interval > 0 {
				m.refreshDueQuotas(ctx, interval, failed, time.Now())
			}
			timer.Reset(quotaTick)
		}
	}()
}

// refreshGatewayEditions refreshes gateway accounts whose stored edition is
// still empty (profile/usage carries the overage quota and currentUser carries
// the plan). It runs once at startup, a few accounts at a time.
func (m *Manager) refreshGatewayEditions(ctx context.Context) {
	if m.store == nil {
		return
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, st := range m.store.Statuses() {
		if st.Disabled || st.Provider != auth.ProviderGateway || st.Edition != "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := m.refreshQuota(ctx, id); err != nil {
				log.Printf("[quota] gateway edition refresh failed for account=%s: %v", id, err)
			}
		}(st.ID)
	}
	wg.Wait()
}

// quotaBatch is how many due accounts one tick measures so that a pass over
// the pool fits in interval, between one and what quotaMaxPerMinute allows.
func quotaBatch(due int, interval time.Duration) int {
	if due <= 0 {
		return 1
	}
	ticks := int(interval / quotaTick)
	if ticks < 1 {
		ticks = 1
	}
	per := (due + ticks - 1) / ticks
	capPerTick := max(int(quotaMaxPerMinute*quotaTick/time.Minute), 1)
	return min(max(per, 1), capPerTick)
}

// refreshDueQuotas measures one tick's batch of due accounts, skipping those
// whose last attempt failed within quotaRetry.
func (m *Manager) refreshDueQuotas(ctx context.Context, interval time.Duration, failed map[string]time.Time, now time.Time) {
	measured := 0
	due := m.store.QuotaDue(now, interval, quotaTurns)
	batch := quotaBatch(len(due), interval)
	for _, id := range due {
		if measured == batch || ctx.Err() != nil {
			return
		}
		if at, ok := failed[id]; ok && now.Sub(at) < quotaRetry {
			continue
		}
		measured++
		if err := m.refreshQuota(ctx, id); err != nil {
			failed[id] = now
			log.Printf("[quota] refresh failed for account=%s: %v", id, err)
			continue
		}
		delete(failed, id)
	}
}

// refreshQuota reads one account's profile/usage and records it, which also
// applies any quota cooldown it calls for.
func (m *Manager) refreshQuota(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	acct, err := m.store.EnsureFresh(ctx, id, false)
	if err != nil {
		return err
	}
	raw, err := m.FetchUsage(ctx, acct)
	if err != nil {
		return err
	}
	quota := ParseQuota(raw)
	if quota == nil {
		return errors.New("profile/usage reported no quota")
	}
	if kind, dur := m.store.UpdateQuota(id, quota); kind != "" {
		log.Printf("[quota] account=%s %s, cooling down %s (monthly %d%%, session %d%%)",
			id, kind, dur.Round(time.Second), quota.MonthlyPercent, quota.SessionPercent)
	}
	return nil
}
