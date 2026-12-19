package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
)

// batchSuspendState is the aggregated-alert state alertBatchSuspend keeps
// for one import batch (gateway-ban-hardening-plan.md task 2): which
// accounts of the batch have newly turned auth_state=suspended within the
// alert window, each keyed by account ID so a repeat notification of the
// same account (a re-login, a re-import, a flapping suspend/re-enable)
// never counts twice, and when the batch last raised the aggregated alert.
//
// Once lastAlertAt is set, the batch keeps that fact even after every
// tracked event has aged out of the window and been swept away: a lone
// suspension arriving long after the first alert must still find
// lastAlertAt and re-alert once the throttle window has passed, rather
// than needing batch_suspend_alert_count fresh events all over again.
type batchSuspendState struct {
	// events maps an account ID to its latest suspend notification inside
	// the still-relevant window; before the first alert, len(events) is
	// the batch's current count toward batch_suspend_alert_count. After
	// the first alert it is no longer what gates a repeat: see
	// alertBatchSuspend.
	events      map[string]time.Time
	lastAlertAt time.Time
}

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

// alertAuthLost raises account_auth_lost for one account, once per account,
// and, for a suspension, folds it into its automatically recorded import
// batch for the aggregated account_auth_lost_batch alert (alertBatchSuspend).
func (s *Server) alertAuthLost(acct auth.Account, state string) {
	s.alerts.NotifyKeyed("account:"+acct.ID, "account_auth_lost", "critical",
		"An account's sign-in was revoked or suspended and it left the pool.",
		map[string]any{"account_id": acct.ID, "email": acct.Email, "reason": state})
	if state == auth.AuthSuspended {
		s.alertBatchSuspend(acct)
	}
}

// alertBatchSuspend raises account_auth_lost_batch once a batch of accounts
// imported together (grouped by their automatically recorded ImportedAt, no
// visible batch/source label) collects batch_suspend_alert_count distinct
// accounts that newly turned auth_state=suspended within
// batch_suspend_alert_window_sec of each other, and again, with updated
// counts, every time at least that long has passed since the batch's last
// aggregated alert and a further suspension in it arrives: it does not
// re-fire just because the window elapsed with nothing new to report. A
// repeat notification of the same account (a re-login, a re-import, a
// flapping suspend/re-enable) is folded into its one entry rather than
// counted again. It is in addition to, not instead of, the existing
// per-account account_auth_lost alert, and it never pauses, deletes or
// re-enables an account (docs/internal/gateway-ban-hardening-plan.md task
// 2). An account whose import time is unknown never joins a batch and never
// contributes to this alert.
// alertBatchSuspend's condition after the batch's first alert deliberately
// does not require batch_suspend_alert_count fresh events: once the
// still-relevant window has elapsed since the first alert, sweep has
// already dropped the events that earned it, so demanding the same count
// again would mean a lone later suspension could never re-alert. Instead,
// once lastAlertAt is non-zero, any further newly-suspended account in the
// batch re-alerts as soon as batch_suspend_alert_window_sec has passed
// since the last alert, matching the documented "再有账号被停用，至少要过
// 这么多秒才会再提醒一次" throttle semantics.
func (s *Server) alertBatchSuspend(acct auth.Account) {
	cfg := s.conf()
	count := cfg.BatchSuspendAlertCount
	if count <= 0 {
		return
	}
	importedAt := s.store.ImportedAt(acct.ID)
	if importedAt <= 0 {
		return
	}
	bucketSec := cfg.ImportBatchBucketSec
	if bucketSec <= 0 {
		bucketSec = config.DefaultImportBatchBucketSec
	}
	windowSec := cfg.BatchSuspendAlertWindowSec
	if windowSec <= 0 {
		windowSec = config.DefaultBatchSuspendAlertWindowSec
	}
	window := time.Duration(windowSec) * time.Second
	bucketStart := auth.ImportBucket(importedAt, int64(bucketSec))
	now := time.Now()

	s.batchMu.Lock()
	s.sweepBatchSuspendsLocked(now, window)
	st := s.batchSuspends[bucketStart]
	if st == nil {
		st = &batchSuspendState{events: make(map[string]time.Time)}
		s.batchSuspends[bucketStart] = st
	}
	st.events[acct.ID] = now

	var shouldAlert bool
	if st.lastAlertAt.IsZero() {
		// Not yet alerted for this batch: need batch_suspend_alert_count
		// distinct accounts inside the still-relevant window.
		shouldAlert = len(st.events) >= count
	} else {
		// Already alerted once: any further suspension in the batch
		// updates the alert, but only after the throttle window has
		// passed since the last one.
		shouldAlert = now.Sub(st.lastAlertAt) >= window
	}
	if shouldAlert {
		st.lastAlertAt = now
	}
	s.batchMu.Unlock()

	if !shouldAlert {
		return
	}

	suspended, total := s.store.ImportBatchTotals(int64(bucketSec), importedAt)
	samples := s.store.ImportBatchSamples(int64(bucketSec), importedAt, 5)
	sampleText := "none"
	if len(samples) > 0 {
		sampleText = strings.Join(samples, ", ")
	}
	bucketEnd := bucketStart + int64(bucketSec)
	message := fmt.Sprintf(
		"Import batch %s to %s: %d of %d accounts are now auth_state=suspended (sample account ids: %s).",
		time.Unix(bucketStart, 0).UTC().Format(time.RFC3339),
		time.Unix(bucketEnd, 0).UTC().Format(time.RFC3339),
		suspended, total, sampleText,
	)
	s.alerts.NotifyKeyedEvery(fmt.Sprintf("batch_suspend:%d", bucketStart), "account_auth_lost_batch", "critical", message,
		map[string]any{
			"batch_bucket_start": bucketStart,
			"batch_bucket_end":   bucketEnd,
			"suspended":          suspended,
			"total":              total,
			"sample_account_ids": samples,
		}, 0) // this function already decides when to re-alert; the notifier must not also throttle it
}

// sweepBatchSuspendsLocked drops, from every batch's tracked suspend
// notifications, an entry whose account either fell outside window or is no
// longer auth_state=suspended (re-enabled since it was last notified). A
// batch that has never alerted is forgotten once it has no live entries,
// since nothing is lost by recomputing it from scratch the next time an
// account of it is newly suspended. A batch that already alerted is kept
// regardless of whether it still has live entries: its lastAlertAt is what
// lets a lone later suspension re-alert once the throttle window has
// passed (alertBatchSuspend), and dropping it the moment events empties out
// would defeat that. This still does not grow without bound: the state is
// one entry per distinct import batch the process has ever seen a
// suspension in, not one per event. Caller holds s.batchMu.
func (s *Server) sweepBatchSuspendsLocked(now time.Time, window time.Duration) {
	cutoff := now.Add(-window)
	for bucket, st := range s.batchSuspends {
		for id, t := range st.events {
			if t.Before(cutoff) {
				delete(st.events, id)
				continue
			}
			if cur, ok := s.store.GetAccount(id); !ok || cur.AuthState != auth.AuthSuspended {
				delete(st.events, id)
			}
		}
		if len(st.events) == 0 && st.lastAlertAt.IsZero() {
			delete(s.batchSuspends, bucket)
		}
	}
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

// The alert thresholds.
const (
	// alertPoolMin is the usable-account count below which pool_low fires.
	alertPoolMin = 3
	// alertRunwayHours makes pool_runway_low fire when the estimated monthly
	// runway is shorter than this many hours.
	alertRunwayHours = 24
	// alertTrialDays makes trial_ending fire when free trials end within this
	// many days.
	alertTrialDays = 7
	// alertMinInterval suppresses a repeat of one event.
	alertMinInterval = 15 * time.Minute
)

// evaluateAlerts raises pool_low and error_rate when they start, and one
// recovered when neither holds any more.
func (s *Server) evaluateAlerts() {
	if s.alerts == nil {
		return
	}
	s.alertMu.Lock()
	defer s.alertMu.Unlock()

	usable := s.usableAccounts()
	poolLow := usable < alertPoolMin
	if poolLow && !s.alertPoolLow {
		s.alerts.Notify("pool_low", "warning",
			fmt.Sprintf("Only %d usable accounts are left (fewer than %d).", usable, alertPoolMin),
			map[string]any{"usable": usable, "minimum": alertPoolMin})
	}

	now := time.Now()
	s.alertRunway(s.store.Capacity(now))
	s.alertTrials(s.store.TrialsEndingWithin(now, alertTrialDays*24*time.Hour))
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
			map[string]any{"usable": s.usableAccounts(), "minimum": alertPoolMin})
	}
	s.alertPoolLow = poolLow
	s.alertErrorRate = errorRate
}

// alertRunway raises pool_runway_low when the burn history is long enough to
// mean something and the estimated monthly runway is shorter than
// alertRunwayHours. It repeats at most once every six hours.
func (s *Server) alertRunway(capacity auth.Capacity) {
	if capacity.RunwayHours == nil || capacity.BurnWindowHours < 1 ||
		*capacity.RunwayHours >= alertRunwayHours {
		return
	}
	next := "no known reset"
	if capacity.NextResetAt > 0 {
		next = fmt.Sprintf("%s (+%d units)", formatIn(capacity.NextResetAt, s.conf().Location()), capacity.NextResetUnits)
	}
	message := fmt.Sprintf("Monthly quota runway is %.1f hours; next restore %s.", *capacity.RunwayHours, next)
	s.alerts.NotifyKeyedEvery("pool_runway_low", "pool_runway_low", "warning", message, map[string]any{
		"monthly_units_left": capacity.MonthlyUnitsLeft,
		"burn_per_hour":      capacity.BurnPerHour,
		"burn_window_hours":  capacity.BurnWindowHours,
		"runway_hours":       *capacity.RunwayHours,
		"next_reset_at":      capacity.NextResetAt,
		"next_reset_units":   capacity.NextResetUnits,
		"threshold_hours":    alertRunwayHours,
	}, 6*time.Hour)
}

// alertTrials raises trial_ending while usable accounts' free trials end
// within alertTrialDays: after that they have no quota, and their monthly
// reset restores none. It repeats at most once a day.
func (s *Server) alertTrials(ending auth.TrialsEnding) {
	if ending.Accounts == 0 {
		return
	}
	message := fmt.Sprintf("%d accounts' free trials end within %d days, the first at %s; %d monthly units are left on them.",
		ending.Accounts, alertTrialDays, formatIn(ending.FirstEnds, s.conf().Location()), ending.UnitsLeft)
	s.alerts.NotifyKeyedEvery("trial_ending", "trial_ending", "warning", message, map[string]any{
		"accounts":    ending.Accounts,
		"first_ends":  ending.FirstEnds,
		"units_left":  ending.UnitsLeft,
		"within_days": alertTrialDays,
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
