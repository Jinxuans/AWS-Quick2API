package auth

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// An account's file holds, besides its credentials, the part of its runtime
// state that is worth keeping across a restart: an active cooldown, the
// latest quota reading and the decaying failure and first-turn counts. The
// state lives under one "runtime" key, so it moves, is backed up and is
// deleted with the account. It is not part of Account: the console's
// exports and status never carry it.
//
// The gateway writes it lazily. A change only marks the account dirty;
// FlushState writes the dirty accounts every few seconds and once more on
// shutdown, so a busy pool does not rewrite credential files per request.
// Any other write of the account's file (a token refresh, a toggle) carries
// the current state along.

// RuntimeState is what an account file keeps of the account's runtime state.
// Times are Unix seconds.
type RuntimeState struct {
	SavedAt       int64      `json:"saved_at"`
	CooldownUntil int64      `json:"cooldown_until,omitempty"`
	CooldownKind  string     `json:"cooldown_kind,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	Quota         *QuotaInfo `json:"quota,omitempty"`
	// Failures counts connection failures as of FailedAt, before decay.
	Failures float64 `json:"failures,omitempty"`
	FailedAt int64   `json:"failed_at,omitempty"`
	// PreloadHits and PreloadMisses count watched first turns as of
	// PreloadAt, before decay.
	PreloadHits   float64 `json:"preload_hits,omitempty"`
	PreloadMisses float64 `json:"preload_misses,omitempty"`
	PreloadAt     int64   `json:"preload_at,omitempty"`
	// ImportedAt is when the account was first added to the store (Unix
	// seconds), set once by UpsertAccounts and never overwritten by a later
	// re-import, login or update. 0 means unknown: an account stored before
	// this field existed, which is never backfilled. It is hidden the same
	// way the rest of RuntimeState is: never part of Account, never in the
	// console's account export or status, and used only to group accounts
	// into import batches for alerts.go's aggregated suspension alert
	// (docs/internal/gateway-ban-hardening-plan.md task 2).
	ImportedAt int64 `json:"imported_at,omitempty"`
	// FirstUsedAt is when a turn first actually ran on the account in this
	// gateway (Unix seconds), set once by NoteFirstUse and never overwritten
	// by a later use, login, reload or re-import. 0 means never used here.
	// Hidden like the rest of RuntimeState: never part of Account,
	// AccountStatus or any console export, and used only for soft
	// scheduling priority (docs/internal/gateway-ban-hardening-plan.md
	// task 3).
	FirstUsedAt int64 `json:"first_used_at,omitempty"`
	// UsageTracked marks an account whose lifecycle has been tracked since
	// it was first added: a newly imported account gets it set, so a later
	// FirstUsedAt == 0 reliably means "fresh, never used here" instead of
	// "unknown, stored before this field existed". Older accounts without
	// this marker (and without FirstUsedAt) are classified as unknown and
	// treated as ordinary candidates, never as fresh.
	UsageTracked bool `json:"usage_tracked,omitempty"`
}

// accountFile is an account's file: the account's fields with the runtime
// state beside them.
type accountFile struct {
	*Account
	Runtime *RuntimeState `json:"runtime,omitempty"`
}

// stateMaxAge is how long decaying counts are kept: past it they have
// decayed to nothing for any sensible half-life.
const stateMaxAge = 7 * 24 * time.Hour

// stateFlushBatch bounds how many files FlushState writes while holding the
// store's lock, so selection and status are not stalled by a long flush.
const stateFlushBatch = 16

// state is the part of rt that survives a restart, or nil when none of it
// is worth a line in the file.
func (rt *accountRuntime) state(now time.Time) *RuntimeState {
	if rt == nil {
		return nil
	}
	st := RuntimeState{SavedAt: now.Unix()}
	keep := false
	if rt.cooldownUntil.After(now) {
		st.CooldownUntil = rt.cooldownUntil.Unix()
		st.CooldownKind = rt.cooldownKind
		st.LastError = rt.lastError
		keep = true
	}
	if rt.quota != nil {
		q := *rt.quota
		st.Quota = &q
		keep = true
	}
	if !rt.failedAt.IsZero() && now.Sub(rt.failedAt) < stateMaxAge && decayedFailures(rt.failures, rt.failedAt, now) >= 0.05 {
		st.Failures = rt.failures
		st.FailedAt = rt.failedAt.Unix()
		keep = true
	}
	if !rt.preloadAt.IsZero() && now.Sub(rt.preloadAt) < stateMaxAge && rt.preloadHits+rt.preloadMisses > 0 {
		st.PreloadHits = rt.preloadHits
		st.PreloadMisses = rt.preloadMisses
		st.PreloadAt = rt.preloadAt.Unix()
		keep = true
	}
	if rt.importedAt > 0 {
		st.ImportedAt = rt.importedAt
		keep = true
	}
	if rt.firstUsedAt > 0 {
		st.FirstUsedAt = rt.firstUsedAt
		keep = true
	}
	if rt.usageTracked {
		st.UsageTracked = true
		keep = true
	}
	if !keep {
		return nil
	}
	return &st
}

// restore loads what an account file kept. A cooldown that has ended is
// dropped; the counts keep their timestamps, so the time the gateway was
// down decays them like any other time.
func (rt *accountRuntime) restore(st *RuntimeState, now time.Time) {
	if st == nil {
		return
	}
	if st.CooldownUntil > 0 {
		if until := time.Unix(st.CooldownUntil, 0); until.After(now) {
			rt.cooldownUntil = until
			rt.cooldownKind = st.CooldownKind
			rt.lastError = st.LastError
		}
	}
	if st.Quota != nil {
		q := *st.Quota
		rt.quota = &q
	}
	if st.Failures > 0 && st.FailedAt > 0 {
		rt.failures = st.Failures
		rt.failedAt = time.Unix(st.FailedAt, 0)
	}
	if st.PreloadAt > 0 && st.PreloadHits+st.PreloadMisses > 0 {
		rt.preloadHits = st.PreloadHits
		rt.preloadMisses = st.PreloadMisses
		rt.preloadAt = time.Unix(st.PreloadAt, 0)
	}
	if st.ImportedAt > 0 {
		rt.importedAt = st.ImportedAt
	}
	if st.FirstUsedAt > 0 {
		rt.firstUsedAt = st.FirstUsedAt
	}
	if st.UsageTracked {
		rt.usageTracked = true
	}
}

// stateAfterLogin is the state an account keeps when it signs in again: a
// cooldown caused by the old token ends with it; the quota and the rest are
// about the account and stay.
func stateAfterLogin(st *RuntimeState) *RuntimeState {
	if st == nil {
		return nil
	}
	out := *st
	if out.CooldownKind == CooldownAuthFailed {
		out.CooldownUntil, out.CooldownKind, out.LastError = 0, "", ""
	}
	return &out
}

// fileStamp is the modification time of the file an account is stored in.
func (s *Store) fileStamp(name string) (time.Time, bool) {
	info, err := os.Stat(filepath.Join(s.dir, name))
	if err != nil {
		return time.Time{}, false
	}
	return info.ModTime(), true
}

// editedOutsideLocked reports whether a's file was changed, replaced or
// removed by something other than this store since the store last read or
// wrote it. A lazy state write must not overwrite such an edit before a
// reload has picked it up; the credential writes keep their own behavior.
func (s *Store) editedOutsideLocked(a *Account) bool {
	name := s.files[a.ID]
	if name == "" {
		return false
	}
	stamp, ok := s.fileStamp(name)
	if !ok {
		return true
	}
	known := s.stamps[a.ID]
	return !known.IsZero() && !stamp.Equal(known)
}

// FlushState writes the runtime state of every account that changed since
// its file was last written (none once the store is read-only). It returns
// how many files it wrote. An account whose file was edited outside the store
// stays unwritten until a reload.
func (s *Store) FlushState() (written int, err error) {
	if s.readOnly.Load() {
		return 0, nil
	}
	tried := make(map[string]bool)
	for {
		s.mu.Lock()
		batch := 0
		for _, a := range s.accounts {
			rt := s.runtime[a.ID]
			if rt == nil || !rt.dirty || tried[a.ID] {
				continue
			}
			tried[a.ID] = true
			batch++
			if s.editedOutsideLocked(a) {
				if !rt.skipNoted {
					rt.skipNoted = true
					log.Printf("[auth] account file %s changed outside the gateway; its runtime state is saved after the next reload", s.files[a.ID])
				}
			} else if perr := s.persistLocked(a); perr != nil {
				if err == nil {
					err = fmt.Errorf("save runtime state of %s: %w", a.ID, perr)
				}
			} else {
				written++
			}
			if batch == stateFlushBatch {
				break
			}
		}
		s.mu.Unlock()
		if batch < stateFlushBatch {
			return written, err
		}
	}
}

// StartStateFlusher writes changed runtime state every interval until ctx
// ends. The caller flushes once more after its last request has finished.
func (s *Store) StartStateFlusher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := s.FlushState(); err != nil {
					log.Printf("[auth] WARNING: %v", err)
				}
			}
		}
	}()
}
