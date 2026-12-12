package quick

import "crypto/sha256"

// The experiments (device_pool, staging_mode import, quick_system_prompt and
// prompt_affinity_sec) apply only to the accounts of the experiment cohort;
// the other accounts are the control. Compared over the same hours, the two
// differ by the experiment alone, where a window before a switch and one
// after it also differ in load and in where the accounts are in their quota
// cycles. An account is in the cohort while its bucket, fixed by its id, is
// below experiment_percent.

// The cohorts, as the request log and the admin account views name them.
const (
	CohortExperiment = "exp"
	CohortControl    = "ctl"
)

// accountBucket is the account's place in [0, 100): the sha256 of its id,
// read as a big-endian number, mod 100. An operator works it out the same way,
// for example int(hashlib.sha256(id.encode()).hexdigest(), 16) % 100.
func accountBucket(accountID string) int {
	sum := sha256.Sum256([]byte(accountID))
	bucket := 0
	for _, b := range sum {
		bucket = (bucket<<8 + int(b)) % 100
	}
	return bucket
}

// SetExperimentPercent sets the share of accounts, 0 to 100, in the
// experiment cohort.
func (m *Manager) SetExperimentPercent(percent int) {
	m.experimentPercent.Store(int64(min(max(percent, 0), 100)))
}

// experimental reports an account of the experiment cohort: the experiments
// that are on apply to its conversations.
func (m *Manager) experimental(accountID string) bool {
	return accountBucket(accountID) < int(m.experimentPercent.Load())
}

// Cohort names the account's cohort, CohortExperiment or CohortControl.
func (m *Manager) Cohort(accountID string) string {
	if m.experimental(accountID) {
		return CohortExperiment
	}
	return CohortControl
}
