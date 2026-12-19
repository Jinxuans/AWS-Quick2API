package auth

// This file groups accounts by their automatically recorded import time
// (RuntimeState.ImportedAt, runtimestate.go) into time buckets, so alerts.go
// can raise one aggregated alert for a batch of accounts that were imported
// together and then suspended together, without any visible batch/source
// label (docs/internal/gateway-ban-hardening-plan.md task 2). None of this
// is part of Account, AccountStatus or any console export.

// ImportBucket aligns t (Unix seconds) to the bucket bucketSec wide that
// groups import times into batches, measured from the Unix epoch (already
// UTC) so the same bucket boundaries apply everywhere. t <= 0 (an unknown
// import time) or bucketSec <= 0 reports 0, the "no batch" sentinel: an
// account with an unknown import time never joins or forms a batch.
func ImportBucket(t, bucketSec int64) int64 {
	if t <= 0 || bucketSec <= 0 {
		return 0
	}
	return (t / bucketSec) * bucketSec
}

// ImportedAt returns the account's automatically recorded import time (Unix
// seconds), or 0 when it is unknown: an account stored before this field
// existed, or an id the store does not have. It is never part of
// AccountStatus or any console export; callers (alerts.go) use it only to
// group accounts into import batches.
func (s *Store) ImportedAt(id string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if rt, ok := s.runtime[id]; ok {
		return rt.importedAt
	}
	return 0
}

// ImportBatchTotals reports, for the import batch importedAt falls into
// (ImportBucket(importedAt, bucketSec)), how many of its accounts are
// currently auth_state=suspended and how many accounts the batch has in
// total. importedAt <= 0 (unknown) always reports 0, 0: an unknown import
// time never forms or joins a batch, so it never participates in the
// batch-level alert threshold.
func (s *Store) ImportBatchTotals(bucketSec, importedAt int64) (suspended, total int) {
	if importedAt <= 0 {
		return 0, 0
	}
	bucket := ImportBucket(importedAt, bucketSec)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.accounts {
		rt := s.runtime[a.ID]
		if rt == nil || rt.importedAt <= 0 {
			continue
		}
		if ImportBucket(rt.importedAt, bucketSec) != bucket {
			continue
		}
		total++
		if a.AuthState == AuthSuspended {
			suspended++
		}
	}
	return suspended, total
}

// ImportBatchSamples returns up to limit account IDs, each reduced to its
// last 4 characters (or kept whole when shorter), from the currently
// auth_state=suspended accounts of the import batch importedAt falls into.
// importedAt <= 0 (unknown) always reports nil.
func (s *Store) ImportBatchSamples(bucketSec, importedAt int64, limit int) []string {
	if importedAt <= 0 || limit <= 0 {
		return nil
	}
	bucket := ImportBucket(importedAt, bucketSec)
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []string
	for _, a := range s.accounts {
		if len(out) >= limit {
			break
		}
		if a.AuthState != AuthSuspended {
			continue
		}
		rt := s.runtime[a.ID]
		if rt == nil || rt.importedAt <= 0 || ImportBucket(rt.importedAt, bucketSec) != bucket {
			continue
		}
		out = append(out, last4(a.ID))
	}
	return out
}

// last4 is id's last 4 characters, or id itself when it is not longer than
// that, for an alert that names a few sample accounts without a full ID.
// It counts runes, not bytes, so a non-ASCII ID is never cut in the middle
// of a multi-byte character into invalid UTF-8.
func last4(id string) string {
	r := []rune(id)
	if len(r) <= 4 {
		return id
	}
	return string(r[len(r)-4:])
}
