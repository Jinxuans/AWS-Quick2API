package quick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"

	"quick2api/internal/auth"
)

// Every conversation the gateway opens is incognito, which keeps Quick's
// memory out of it: on 44 pool accounts checked 2026-12-12, each held only
// the seven feed-preference facts Quick seeds a new account with. Agent
// files are another matter. The model's file tools keep them per account,
// not per conversation, and an incognito conversation reads what another one
// wrote: a file one session saved was listed and printed in the next. On a
// pool account the clients would share them, so the guard deletes them,
// shortly after a turn in which one of Quick's own tools ran and in a sweep
// over the pool. Quick's API deletes files only; an emptied folder stays,
// and is counted. The sweep also resets the account's memories once one of
// them came from a conversation, which incognito should never let Quick
// write. The reset is account-wide: Quick's reset call takes no memory ids.

// agentFilesOwner is the agent whose files the gateway's conversations use:
// they all talk to Quick's default agent.
const agentFilesOwner = "SYSTEM"

const (
	// isolationFirstRun delays the first sweep after start.
	isolationFirstRun = 3 * time.Minute
	isolationTick     = time.Minute
	isolationTimeout  = 2 * time.Minute
	// isolationWorkers is how many accounts a sweep checks at once.
	isolationWorkers = 4
	// seedMemorySource marks the facts Quick seeds a new account with.
	seedMemorySource = "label_bootstrap"
)

// isolationAfterTurn is how long after a turn that ran Quick's own tools its
// account is checked, so the tool's write has landed. A var for tests.
var isolationAfterTurn = 5 * time.Second

// IsolationResult is one check of an account.
type IsolationResult struct {
	Removed      int
	Failed       int
	EmptyFolders int
	// Memories counts memories Quick drew from conversations, found and
	// reset; seed facts are not counted.
	Memories int
}

type agentFileEntry struct {
	Name     string           `json:"name"`
	Path     string           `json:"path"`
	Type     string           `json:"type"`
	Children []agentFileEntry `json:"children"`
}

// agentFiles lists the paths of the account's agent files and counts its
// folders.
func (m *Manager) agentFiles(ctx context.Context, acct auth.Account) (files []string, folders int, err error) {
	raw, err := m.invokeAgent(ctx, acct, http.MethodGet, "api/agent-files/"+agentFilesOwner+"/files", nil)
	if err != nil {
		return nil, 0, err
	}
	var listing struct {
		Entries []agentFileEntry `json:"entries"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return nil, 0, fmt.Errorf("agent files listing: %w", err)
	}
	var walk func(entries []agentFileEntry, parent string)
	walk = func(entries []agentFileEntry, parent string) {
		for _, entry := range entries {
			path := entry.Path
			if path == "" {
				path = entry.Name
				if parent != "" {
					path = parent + "/" + entry.Name
				}
			}
			if entry.Type == "folder" {
				folders++
				walk(entry.Children, path)
				continue
			}
			if path != "" {
				files = append(files, path)
			}
		}
	}
	walk(listing.Entries, "")
	return files, folders, nil
}

// conversationMemories counts the account's memories that did not come with
// the account: Quick's seed facts carry no session and source label_bootstrap.
func (m *Manager) conversationMemories(ctx context.Context, acct auth.Account) (int, error) {
	raw, err := m.invokeAgent(ctx, acct, http.MethodGet, "api/memory", nil)
	if err != nil {
		return 0, err
	}
	var doc struct {
		Memories []struct {
			Source    string `json:"source"`
			SessionID string `json:"session_id"`
		} `json:"memories"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return 0, fmt.Errorf("memory listing: %w", err)
	}
	n := 0
	for _, memory := range doc.Memories {
		if memory.Source != seedMemorySource || memory.SessionID != "" {
			n++
		}
	}
	return n, nil
}

// CheckIsolation deletes the account's agent files and, with memories set,
// resets the account's memories when any came from a conversation.
func (m *Manager) CheckIsolation(ctx context.Context, acct auth.Account, memories bool) (IsolationResult, error) {
	var result IsolationResult
	files, folders, err := m.agentFiles(ctx, acct)
	if err != nil {
		return result, err
	}
	for _, path := range files {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		if _, err := m.invokeAgentQuery(ctx, acct, http.MethodDelete, "api/agent-files/"+agentFilesOwner+"/file", map[string]string{"name": path}, nil); err != nil {
			result.Failed++
			continue
		}
		result.Removed++
	}
	result.EmptyFolders = folders
	if memories {
		n, err := m.conversationMemories(ctx, acct)
		if err != nil {
			return result, err
		}
		if n > 0 {
			if _, err := m.invokeAgent(ctx, acct, http.MethodPost, "api/memory/reset", map[string]any{}); err != nil {
				return result, fmt.Errorf("reset %d conversation memories: %w", n, err)
			}
			result.Memories = n
		}
	}
	return result, nil
}

// guardAccount checks one account by id and records the result. memories
// adds the memory check to the agent files one.
func (m *Manager) guardAccount(ctx context.Context, id string, memories bool) (IsolationResult, error) {
	if _, busy := m.isolationBusy.LoadOrStore(id, true); busy {
		return IsolationResult{}, errIsolationBusy
	}
	defer m.isolationBusy.Delete(id)
	acct, err := m.store.EnsureFresh(ctx, id, false)
	if err != nil {
		return IsolationResult{}, err
	}
	result, err := m.CheckIsolation(ctx, acct, memories)
	m.store.SetIsolation(id, result.Removed, result.Failed, result.EmptyFolders, result.Memories > 0)
	if result.Removed > 0 || result.Failed > 0 || result.Memories > 0 {
		log.Printf("[isolation] account=%s removed %d agent file(s), %d failed, %d empty folder(s) left, %d conversation memories reset",
			id, result.Removed, result.Failed, result.EmptyFolders, result.Memories)
	}
	return result, err
}

var errIsolationBusy = errors.New("isolation check already running")

// SetIsolationInterval sets how often the sweep checks every account; <= 0
// stops the sweep and the check after turns.
func (m *Manager) SetIsolationInterval(interval time.Duration) {
	m.isolationEvery.Store(int64(interval))
}

// StartIsolationSweeper checks every usable account every interval (see
// SetIsolationInterval), the first time isolationFirstRun after start.
func (m *Manager) StartIsolationSweeper(ctx context.Context, interval time.Duration) {
	m.SetIsolationInterval(interval)
	go func() {
		next := time.Now().Add(isolationFirstRun)
		timer := time.NewTimer(isolationTick)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if every := time.Duration(m.isolationEvery.Load()); every > 0 && !time.Now().Before(next) {
				m.sweepIsolation(ctx)
				next = time.Now().Add(every)
			}
			timer.Reset(isolationTick)
		}
	}()
}

// sweepIsolation checks every usable account once, isolationWorkers at a time.
func (m *Manager) sweepIsolation(ctx context.Context) {
	var ids []string
	for _, acct := range m.store.AccountsSnapshot() {
		if !acct.Disabled && acct.AuthState == "" {
			ids = append(ids, acct.ID)
		}
	}
	var removed, memories, failed atomic.Int64
	began := time.Now()
	runOutpostPool(isolationWorkers, len(ids), func(i int) {
		if ctx.Err() != nil {
			return
		}
		cctx, cancel := context.WithTimeout(ctx, isolationTimeout)
		defer cancel()
		result, err := m.guardAccount(cctx, ids[i], true)
		if errors.Is(err, errIsolationBusy) {
			return
		}
		if err != nil {
			failed.Add(1)
			log.Printf("[isolation] account=%s: %v", ids[i], err)
		}
		removed.Add(int64(result.Removed))
		memories.Add(int64(result.Memories))
	})
	log.Printf("[isolation] sweep checked %d account(s) in %s: %d agent file(s) removed, %d conversation memories reset, %d failed",
		len(ids), time.Since(began).Round(time.Second), removed.Load(), memories.Load(), failed.Load())
}

// noteQuickTools checks the account's agent files soon after a turn in which
// one of Quick's own tools ran: those are the tools that write them.
func (m *Manager) noteQuickTools(accountID string) {
	if m.isolationEvery.Load() <= 0 || accountID == "" {
		return
	}
	if _, queued := m.isolationQueued.LoadOrStore(accountID, true); queued {
		return
	}
	go func() {
		defer m.isolationQueued.Delete(accountID)
		timer := time.NewTimer(isolationAfterTurn)
		defer timer.Stop()
		// A sweep holding the account may have listed its files before
		// this turn wrote one, so a busy account is tried again.
		for range 3 {
			select {
			case <-m.janitorStop:
				return
			case <-timer.C:
			}
			ctx, cancel := context.WithTimeout(context.Background(), isolationTimeout)
			_, err := m.guardAccount(ctx, accountID, false)
			cancel()
			if !errors.Is(err, errIsolationBusy) {
				if err != nil {
					log.Printf("[isolation] account=%s after a turn with Quick tools: %v", accountID, err)
				}
				return
			}
			timer.Reset(isolationAfterTurn)
		}
	}()
}
