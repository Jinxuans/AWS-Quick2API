package quick

import (
	"context"
	"errors"
	"log"
	"time"
)

const (
	// quotaTurns re-measures an account after this many completed turns,
	// whatever its snapshot's age: the accounts in use change fastest.
	quotaTurns = 20
	// quotaTick is how often the refresher looks for accounts that are due.
	quotaTick = 20 * time.Second
	// quotaPerTick bounds the accounts measured per tick, so a large pool's
	// usage requests spread out instead of going out at once.
	quotaPerTick = 2
	// quotaRetry spaces out attempts for an account whose last one failed.
	quotaRetry   = 5 * time.Minute
	quotaTimeout = 20 * time.Second
)

// StartQuotaRefresher keeps every enabled account's quota snapshot current,
// so account selection and quota_stop_percent work from live numbers. An
// account is measured when its snapshot is missing, older than interval, or
// quotaTurns turns behind. interval <= 0 pauses it until
// SetQuotaRefreshInterval sets one.
func (m *Manager) StartQuotaRefresher(ctx context.Context, interval time.Duration) {
	m.SetQuotaRefreshInterval(interval)
	go func() {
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

// refreshDueQuotas measures up to quotaPerTick due accounts, skipping those
// whose last attempt failed within quotaRetry.
func (m *Manager) refreshDueQuotas(ctx context.Context, interval time.Duration, failed map[string]time.Time, now time.Time) {
	measured := 0
	for _, id := range m.store.QuotaDue(now, interval, quotaTurns) {
		if measured == quotaPerTick || ctx.Err() != nil {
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
