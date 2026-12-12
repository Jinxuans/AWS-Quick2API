package quick

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"
)

// Quick keeps a prompt in the prompt cache of the account that sent it:
// another new conversation with the same system prompt reads it from the
// cache only on the same account, and only for a few minutes (production
// 12-10..12, report T15/T19: tool-less new conversations of one mode hit
// 85% within 10 s, 61% after 1-5 min, 39% after more than 5 min, and never
// on another account). Prompt affinity sends a new tool-less conversation to
// the account that served its prompt last, while the window lasts. With
// client tools the prompt names the conversation's own device, so no other
// conversation shares it. It is an experiment: only an account of the
// experiment cohort is preferred (cohort.go).

// maxAffinityPrompts bounds the prompts remembered at once.
const maxAffinityPrompts = 4096

type affinityEntry struct {
	accountID string
	at        time.Time
}

// SetPromptAffinity sets how long an account stays preferred for a prompt it
// served; 0 turns prompt affinity off.
func (m *Manager) SetPromptAffinity(window time.Duration) {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	m.affinityWindow = max(window, 0)
	if m.affinityWindow == 0 {
		clear(m.affinity)
	}
}

// PromptAffinity reports how long an account stays preferred for a prompt it
// served; 0 means prompt affinity is off.
func (m *Manager) PromptAffinity() time.Duration {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	return m.affinityWindow
}

// promptKey names a prompt by its agent mode and system prompt.
func promptKey(mode, system string) string {
	sum := sha256.Sum256([]byte(mode + "\x00" + system))
	return hex.EncodeToString(sum[:16])
}

// notePromptServed records that the account just served a tool-less turn of
// the prompt, which is now in its cache.
func (m *Manager) notePromptServed(mode, system, accountID string) {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	if m.affinityWindow == 0 {
		return
	}
	now := time.Now()
	key := promptKey(mode, system)
	if _, known := m.affinity[key]; !known && len(m.affinity) >= maxAffinityPrompts {
		oldest := ""
		for k, entry := range m.affinity {
			if now.Sub(entry.at) > m.affinityWindow {
				delete(m.affinity, k)
			} else if oldest == "" || entry.at.Before(m.affinity[oldest].at) {
				oldest = k
			}
		}
		if len(m.affinity) >= maxAffinityPrompts {
			delete(m.affinity, oldest)
		}
	}
	m.affinity[key] = affinityEntry{accountID: accountID, at: now}
}

// PromptAccount is the account that served the prompt within the window, ""
// when none did, it is in the control cohort or prompt affinity is off.
func (m *Manager) PromptAccount(mode, system string) string {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	entry, ok := m.affinity[promptKey(mode, system)]
	if !ok || time.Since(entry.at) > m.affinityWindow || !m.experimental(entry.accountID) {
		return ""
	}
	return entry.accountID
}

// affinityAccounts lists the accounts of the experiment cohort preferred for
// some prompt now, the one that served most recently first.
func (m *Manager) affinityAccounts() []string {
	m.affinityMu.Lock()
	defer m.affinityMu.Unlock()
	latest := make(map[string]time.Time)
	for _, entry := range m.affinity {
		if time.Since(entry.at) <= m.affinityWindow && entry.at.After(latest[entry.accountID]) && m.experimental(entry.accountID) {
			latest[entry.accountID] = entry.at
		}
	}
	ids := make([]string, 0, len(latest))
	for id := range latest {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return latest[ids[i]].After(latest[ids[j]]) })
	return ids
}
