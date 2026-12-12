package server

import (
	"context"
	"fmt"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
)

// alertSample is the totals reading the error-rate window compares against.
type alertSample struct {
	at       time.Time
	requests int64
	success  int64
}

// StartAlerts starts the webhook notifier and the pool/error-rate monitor.
// The hooks that raise one-off events (pool exhausted, auth lost) work as
// soon as New has built the notifier; this starts delivery and the periodic
// checks. With alert_webhook_url empty, s.alerts is nil and every hook drops
// its event.
func (s *Server) StartAlerts(ctx context.Context) {
	if s.alerts == nil {
		return
	}
	s.store.SetAuthLostObserver(func(acct auth.Account, state string) {
		s.alertAuthLost(acct, state)
	})
	go s.alerts.Run(ctx)
	go s.watchAlerts(ctx)
}

// notePoolExhausted raises pool_exhausted when a request found every account
// cooling down. It only enqueues; it never blocks the request.
func (s *Server) notePoolExhausted(accounts int) {
	s.alerts.Notify("pool_exhausted", "critical",
		"Every account is cooling down; requests are being turned away.",
		map[string]any{"accounts": accounts})
}

// alertAuthLost raises account_auth_lost for one account, once per account.
func (s *Server) alertAuthLost(acct auth.Account, state string) {
	s.alerts.NotifyKeyed("account:"+acct.ID, "account_auth_lost", "critical",
		"An account's sign-in was revoked or suspended and it left the pool.",
		map[string]any{"account_id": acct.ID, "email": acct.Email, "reason": state})
}

// watchAlerts checks the pool and the five-minute success rate every 30 s.
func (s *Server) watchAlerts(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	s.evaluateAlerts()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.evaluateAlerts()
		}
	}
}

// evaluateAlerts raises pool_low and error_rate when they start, and one
// recovered when neither holds any more.
func (s *Server) evaluateAlerts() {
	if s.alerts == nil {
		return
	}
	cfg := s.conf()
	s.alertMu.Lock()
	defer s.alertMu.Unlock()

	poolLow := false
	if cfg.AlertPoolMin > 0 {
		usable := s.usableAccounts()
		poolLow = usable < cfg.AlertPoolMin
		if poolLow && !s.alertPoolLow {
			s.alerts.Notify("pool_low", "warning",
				fmt.Sprintf("Only %d usable accounts are left (alert_pool_min %d).", usable, cfg.AlertPoolMin),
				map[string]any{"usable": usable, "minimum": cfg.AlertPoolMin})
		}
	}

	now := time.Now()
	if cfg.AlertRunwayHours > 0 {
		s.alertRunway(s.store.Capacity(now), cfg)
	}
	if cfg.AlertTrialDays > 0 {
		s.alertTrials(s.store.TrialsEndingWithin(now, time.Duration(cfg.AlertTrialDays)*24*time.Hour), cfg)
	}
	snap := s.metrics.Snapshot()
	s.alertSamples = append(s.alertSamples, alertSample{at: now, requests: snap.Totals.Requests, success: snap.Totals.Success})
	cutoff := now.Add(-6 * time.Minute)
	keep := 0
	for keep < len(s.alertSamples) && s.alertSamples[keep].at.Before(cutoff) {
		keep++
	}
	s.alertSamples = s.alertSamples[keep:]

	// Compare with the newest sample at least five minutes old.
	var base *alertSample
	for i := len(s.alertSamples) - 1; i >= 0; i-- {
		if now.Sub(s.alertSamples[i].at) >= 5*time.Minute {
			base = &s.alertSamples[i]
			break
		}
	}
	errorRate := false
	if base != nil {
		requests := snap.Totals.Requests - base.requests
		success := snap.Totals.Success - base.success
		if requests >= 20 && success*2 < requests {
			errorRate = true
			if !s.alertErrorRate {
				s.alerts.Notify("error_rate", "warning",
					fmt.Sprintf("Success rate is %d%% over the last five minutes (%d requests).", success*100/requests, requests),
					map[string]any{"success": success, "requests": requests})
			}
		}
	}

	if (s.alertPoolLow || s.alertErrorRate) && !poolLow && !errorRate {
		s.alerts.Notify("recovered", "info", "The pool and the success rate are healthy again.",
			map[string]any{"usable": s.usableAccounts(), "minimum": cfg.AlertPoolMin})
	}
	s.alertPoolLow = poolLow
	s.alertErrorRate = errorRate
}

// alertRunway raises pool_runway_low when the burn history is long enough to
// mean something and the estimated monthly runway is shorter than
// alert_runway_hours. It repeats at most once every six hours, whatever
// alert_min_interval_sec says.
func (s *Server) alertRunway(capacity auth.Capacity, cfg *config.Config) {
	if capacity.RunwayHours == nil || capacity.BurnWindowHours < 1 ||
		*capacity.RunwayHours >= float64(cfg.AlertRunwayHours) {
		return
	}
	next := "no known reset"
	if capacity.NextResetAt > 0 {
		next = fmt.Sprintf("%s (+%d units)",
			time.Unix(capacity.NextResetAt, 0).UTC().Format("2006-01-02 15:04 MST"),
			capacity.NextResetUnits)
	}
	message := fmt.Sprintf("Monthly quota runway is %.1f hours; next restore %s.", *capacity.RunwayHours, next)
	s.alerts.NotifyKeyedEvery("pool_runway_low", "pool_runway_low", "warning", message, map[string]any{
		"monthly_units_left": capacity.MonthlyUnitsLeft,
		"burn_per_hour":      capacity.BurnPerHour,
		"burn_window_hours":  capacity.BurnWindowHours,
		"runway_hours":       *capacity.RunwayHours,
		"next_reset_at":      capacity.NextResetAt,
		"next_reset_units":   capacity.NextResetUnits,
		"alert_runway_hours": cfg.AlertRunwayHours,
	}, 6*time.Hour)
}

// alertTrials raises trial_ending while usable accounts' free trials end
// within alert_trial_days: after that they have no quota, and their monthly
// reset restores none. It repeats at most once a day.
func (s *Server) alertTrials(ending auth.TrialsEnding, cfg *config.Config) {
	if ending.Accounts == 0 {
		return
	}
	message := fmt.Sprintf("%d accounts' free trials end within %d days, the first at %s; %d monthly units are left on them.",
		ending.Accounts, cfg.AlertTrialDays, time.Unix(ending.FirstEnds, 0).UTC().Format("2006-01-02 15:04 MST"), ending.UnitsLeft)
	s.alerts.NotifyKeyedEvery("trial_ending", "trial_ending", "warning", message, map[string]any{
		"accounts":         ending.Accounts,
		"first_ends":       ending.FirstEnds,
		"units_left":       ending.UnitsLeft,
		"alert_trial_days": cfg.AlertTrialDays,
	}, 24*time.Hour)
}

func (s *Server) usableAccounts() int {
	usable := 0
	for _, st := range s.store.Statuses() {
		if !st.Disabled && st.AuthState == "" && st.CooldownRemainingSec <= 0 {
			usable++
		}
	}
	return usable
}
