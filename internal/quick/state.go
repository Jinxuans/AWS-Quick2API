package quick

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"quick2api/internal/tempfiles"
)

// The session state file lets a restarted gateway resume the cloud sessions
// the previous process left behind instead of importing their histories, and
// delete the ones it cannot resume instead of orphaning them. It is rewritten
// whenever the pool changes, so a killed process leaves a state at most
// stateSaveInterval old; a turn's start is written at once, so a session
// killed mid-turn is deleted rather than resumed behind a user message the
// gateway never recorded.
//
// Every idle resumable pooled session is saved as dormant: a killed process
// leaves its cloud session intact, and a clean shutdown turns it dormant
// anyway. Every other session the process holds, in use or not resumable, is
// saved as a pending delete. The file holds ids only, never credentials.

const (
	stateVersion      = 1
	stateSaveInterval = time.Second
	// stickRestored marks a prefix routed to a session restored from the
	// state file.
	stickRestored = "restored"
)

type savedState struct {
	Version int            `json:"version"`
	Dormant []dormantState `json:"dormant,omitempty"`
	Deletes []deleteState  `json:"deletes,omitempty"`
}

type dormantState struct {
	Key      string `json:"key"`
	StickKey string `json:"stick_key,omitempty"`
	Account  string `json:"account"`
	Thread   string `json:"thread"`
	Outpost  string `json:"outpost"`
	Working  string `json:"working"`
	// Device is the device's display name; files written before it existed
	// name the device after the thread.
	Device   string    `json:"device,omitempty"`
	UserMsgs int       `json:"user_msgs"`
	Since    time.Time `json:"since"`
}

type deleteState struct {
	Account string    `json:"account"`
	Thread  string    `json:"thread"`
	Since   time.Time `json:"since"`
}

// EnableSessionState restores the sessions saved at path by the previous
// process and keeps the file current from now on. Call it once, after the
// TTL setters. A missing file is a first start; an unreadable one is
// reported and replaced.
func (m *Manager) EnableSessionState(path string) (restored, deletes int, err error) {
	if path == "" {
		return 0, 0, nil
	}
	_, _ = tempfiles.Sweep(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp", tempfiles.StaleAge)
	data, readErr := os.ReadFile(path)
	switch {
	case errors.Is(readErr, os.ErrNotExist):
	case readErr != nil:
		err = fmt.Errorf("read session state %s: %w", path, readErr)
	default:
		var state savedState
		if jsonErr := json.Unmarshal(data, &state); jsonErr != nil || state.Version != stateVersion {
			err = fmt.Errorf("session state %s is unreadable or from another version; starting without it", path)
		} else {
			restored, deletes = m.restoreState(state, time.Now())
		}
	}
	m.stateMu.Lock()
	m.statePath = path
	m.stateMu.Unlock()
	go m.stateWriter()
	return restored, deletes, err
}

// SaveSessionState writes the session state now. Shutdown calls it first, so
// a process killed while draining requests still leaves a current file.
func (m *Manager) SaveSessionState() {
	if err := m.saveState(); err != nil {
		log.Printf("[quick-ws] save session state: %v", err)
	}
}

func (m *Manager) stateEnabled() bool {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	return m.statePath != ""
}

// kickState asks the writer to save now instead of at its next tick.
func (m *Manager) kickState() {
	select {
	case m.stateKick <- struct{}{}:
	default:
	}
}

func (m *Manager) stateWriter() {
	defer close(m.stateDone)
	ticker := time.NewTicker(stateSaveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.janitorStop:
			return
		case <-m.stateKick:
		case <-ticker.C:
		}
		m.SaveSessionState()
	}
}

// saveState writes the current state when it differs from the last write.
func (m *Manager) saveState() error {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.statePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(m.snapshotState(), "", "  ")
	if err != nil {
		return err
	}
	if bytes.Equal(data, m.stateLast) {
		return nil
	}
	if err := writeFileAtomic(m.statePath, data); err != nil {
		return err
	}
	m.stateLast = data
	return nil
}

// snapshotState lists what a restarted process should resume or delete, in a
// stable order so an unchanged pool writes nothing.
func (m *Manager) snapshotState() savedState {
	now := time.Now()
	keepDormant := m.dormancyTTL() > 0
	state := savedState{Version: stateVersion}
	kept := make(map[*conversation]bool)
	m.sessionsMu.Lock()
	for key, entry := range m.sessions {
		c := entry.conv
		if !keepDormant || !entry.resumable() || c.closed.Load() {
			continue
		}
		kept[c] = true
		state.Dormant = append(state.Dormant, dormantState{
			Key:      key,
			StickKey: c.currentStickKey(),
			Account:  c.acct.ID,
			Thread:   c.rootThread(),
			Outpost:  c.outpost,
			Working:  c.working,
			Device:   c.deviceName,
			UserMsgs: c.userMsgs,
			Since:    entry.lastUsed,
		})
	}
	m.sessionsMu.Unlock()
	m.liveMu.Lock()
	for c := range m.live {
		if !kept[c] {
			state.Deletes = append(state.Deletes, deleteState{Account: c.acct.ID, Thread: c.rootThread(), Since: now})
		}
	}
	m.liveMu.Unlock()
	m.dormantMu.Lock()
	for _, rec := range m.dormant {
		if !keepDormant {
			state.Deletes = append(state.Deletes, deleteState{Account: rec.accountID, Thread: rec.thread, Since: rec.since})
			continue
		}
		state.Dormant = append(state.Dormant, dormantState{
			Key:      rec.key,
			StickKey: rec.stickKey,
			Account:  rec.accountID,
			Thread:   rec.thread,
			Outpost:  rec.outpost,
			Working:  rec.working,
			Device:   rec.device,
			UserMsgs: rec.userMsgs,
			Since:    rec.since,
		})
	}
	for accountID, list := range m.pendingDeletes {
		for _, item := range list {
			state.Deletes = append(state.Deletes, deleteState{Account: accountID, Thread: item.thread, Since: item.since})
		}
	}
	m.dormantMu.Unlock()
	sort.Slice(state.Dormant, func(i, j int) bool { return state.Dormant[i].Key < state.Dormant[j].Key })
	sort.Slice(state.Deletes, func(i, j int) bool {
		a, b := state.Deletes[i], state.Deletes[j]
		if a.Account != b.Account {
			return a.Account < b.Account
		}
		return a.Thread < b.Thread
	})
	return state
}

// restoreState files the saved sessions as dormant, routes their prefixes
// back to their accounts and queues the saved deletes. A session past the
// dormant TTL, or on a disabled account, is deleted instead; one on an
// account that is gone is forgotten, as no socket can reach it.
func (m *Manager) restoreState(state savedState, now time.Time) (restored, deletes int) {
	usable := func(accountID string) (exists, enabled bool) {
		if m.store == nil {
			return true, true
		}
		acct, ok := m.store.GetAccount(accountID)
		return ok, ok && !acct.Disabled
	}
	ttl := m.dormancyTTL()
	stickTTL := m.stickTTL()
	for _, d := range state.Deletes {
		if exists, _ := usable(d.Account); exists && m.queueDeleteSince(d.Account, d.Thread, d.Since) {
			deletes++
		}
	}
	for _, d := range state.Dormant {
		exists, enabled := usable(d.Account)
		if !exists || d.Key == "" || d.Thread == "" {
			continue
		}
		if !enabled || ttl <= 0 || now.Sub(d.Since) > ttl {
			if m.queueDeleteSince(d.Account, d.Thread, d.Since) {
				deletes++
			}
			continue
		}
		device := d.Device
		if device == "" {
			device = outpostName(d.Thread)
		}
		m.dormantMu.Lock()
		m.dormant[d.Key] = &dormantSession{
			key:       d.Key,
			stickKey:  d.StickKey,
			accountID: d.Account,
			thread:    d.Thread,
			outpost:   d.Outpost,
			working:   d.Working,
			device:    device,
			userMsgs:  d.UserMsgs,
			reason:    "restart",
			since:     d.Since,
		}
		m.dormantMu.Unlock()
		if d.StickKey != "" {
			m.stickMu.Lock()
			m.stick[d.StickKey] = stickyAccount{accountID: d.Account, expires: now.Add(stickTTL), state: stickRestored}
			m.stickMu.Unlock()
		}
		restored++
	}
	return restored, deletes
}

// trackLive records a conversation that holds a cloud session.
func (m *Manager) trackLive(c *conversation) {
	m.liveMu.Lock()
	m.live[c] = struct{}{}
	m.liveMu.Unlock()
}

func (m *Manager) untrackLive(c *conversation) {
	m.liveMu.Lock()
	delete(m.live, c)
	m.liveMu.Unlock()
}

// writeFileAtomic never leaves a torn file behind: the next start would
// read it as unreadable and orphan every session it listed.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
