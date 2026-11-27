package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"quick2api/internal/auth"
)

// cloudSkillsTimeout bounds one action: switching every skill takes one
// Quick round trip per skill, about 50 on a fresh account.
const cloudSkillsTimeout = 3 * time.Minute

// cloudSkillsSweepInterval re-checks every account with
// cloud_skills_auto_disable on: Quick releases can add skills that start on.
const cloudSkillsSweepInterval = 24 * time.Hour

var errNothingToRestore = errors.New("the gateway has not switched off any built-in skill on this account")

// busyAccounts lets one built-in skill action run per account at a time, so
// a double click or the background sweep cannot interleave two passes over
// the same switches.
type busyAccounts struct {
	mu   sync.Mutex
	busy map[string]bool
}

func (b *busyAccounts) acquire(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busy[id] {
		return false
	}
	if b.busy == nil {
		b.busy = make(map[string]bool)
	}
	b.busy[id] = true
	return true
}

func (b *busyAccounts) release(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.busy, id)
}

// cloudSkillsQueue holds the accounts waiting for the background sweep, each
// at most once, in arrival order.
type cloudSkillsQueue struct {
	mu      sync.Mutex
	pending []string
	queued  map[string]bool
	wake    chan struct{}
}

func newCloudSkillsQueue() *cloudSkillsQueue {
	return &cloudSkillsQueue{queued: map[string]bool{}, wake: make(chan struct{}, 1)}
}

func (q *cloudSkillsQueue) add(ids ...string) {
	q.mu.Lock()
	for _, id := range ids {
		if id != "" && !q.queued[id] {
			q.queued[id] = true
			q.pending = append(q.pending, id)
		}
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *cloudSkillsQueue) next() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.pending) == 0 {
		return "", false
	}
	id := q.pending[0]
	q.pending = q.pending[1:]
	delete(q.queued, id)
	return id, true
}

// queueCloudSkills hands accounts to the background sweep; a no-op unless
// cloud_skills_auto_disable is on.
func (s *Server) queueCloudSkills(ids ...string) {
	if s.conf().CloudSkillsAutoDisable && len(ids) > 0 {
		s.skillSweep.add(ids...)
	}
}

// StartCloudSkillsSweeper switches off the built-in skills of every enabled
// account now, of each account added later, and of every account again once
// a day. Accounts an admin restored are left alone. One account at a time,
// off the request path. It idles while cloud_skills_auto_disable is off;
// turning the setting on queues every account (applyConfig).
func (s *Server) StartCloudSkillsSweeper(ctx context.Context) {
	if s.conf().CloudSkillsAutoDisable {
		log.Printf("[cloud-skills] auto-disable on: sweeping every account now and every %s", cloudSkillsSweepInterval)
	}
	s.queueCloudSkills(s.enabledAccountIDs()...)
	go func() {
		ticker := time.NewTicker(cloudSkillsSweepInterval)
		defer ticker.Stop()
		for {
			s.drainCloudSkills(ctx)
			select {
			case <-ctx.Done():
				return
			case <-s.skillSweep.wake:
			case <-ticker.C:
				s.queueCloudSkills(s.enabledAccountIDs()...)
			}
		}
	}()
}

func (s *Server) enabledAccountIDs() []string {
	var ids []string
	for _, st := range s.store.Statuses() {
		if !st.Disabled {
			ids = append(ids, st.ID)
		}
	}
	return ids
}

// drainCloudSkills switches off the queued accounts' skills one by one.
// Failures are logged and wait for the next sweep.
func (s *Server) drainCloudSkills(ctx context.Context) {
	for id, ok := s.skillSweep.next(); ok; id, ok = s.skillSweep.next() {
		if ctx.Err() != nil || !s.conf().CloudSkillsAutoDisable {
			return
		}
		acct, found := s.store.GetAccount(id)
		if !found || acct.Disabled || acct.CloudSkillsManual {
			continue
		}
		if !s.skillOps.acquire(id) {
			continue // an admin action on this account is running and decides
		}
		actx, cancel := context.WithTimeout(ctx, cloudSkillsTimeout)
		switched, st, err := s.runCloudSkills(actx, id, "disable")
		cancel()
		s.skillOps.release(id)
		switch {
		case err != nil:
			log.Printf("[cloud-skills] auto-disable account=%s failed after %d switch(es); retrying at the next sweep: %v", id, switched, err)
		case switched > 0 && st.CloudSkills != nil:
			log.Printf("[cloud-skills] auto-disable account=%s switched=%d enabled=%d/%d", id, switched, len(st.CloudSkills.Enabled), st.CloudSkills.Total)
		}
	}
}

// runCloudSkills performs one action on an account's built-in skills and
// persists its outcome. The caller holds s.skillOps for the account.
//   - check reads which skills are on.
//   - disable switches off every one still on, adds them to the account's
//     restore list (also after a failure partway, so restore can undo it),
//     and returns the account to automatic handling.
//   - restore switches the restore list back on and marks the account
//     manual, so automatic switching-off leaves it alone.
//
// switched counts the switches made; status is the account afterwards.
func (s *Server) runCloudSkills(ctx context.Context, id, action string) (switched int, status auth.AccountStatus, err error) {
	acct, err := s.store.EnsureFresh(ctx, id, false)
	if err != nil {
		return 0, auth.AccountStatus{}, err
	}
	var (
		state   *auth.CloudSkills
		restore = acct.CloudSkillsRestore
		manual  = acct.CloudSkillsManual
		persist bool
		opErr   error
	)
	switch action {
	case "check":
		state, opErr = s.manager.CloudSkills(ctx, acct)
	case "disable":
		var off *auth.CloudSkillsRestore
		off, state, opErr = s.manager.DisableCloudSkills(ctx, acct)
		if off != nil {
			switched = len(off.Skills) + len(off.Integrations)
		}
		if switched > 0 {
			restore = restore.Merge(off)
		}
		persist = switched > 0 || manual
		manual = false
	case "restore":
		if acct.CloudSkillsRestore.Empty() {
			return 0, auth.AccountStatus{}, errNothingToRestore
		}
		restore, state, opErr = s.manager.RestoreCloudSkills(ctx, acct, acct.CloudSkillsRestore)
		if restore == nil {
			restore = acct.CloudSkillsRestore
		}
		before := acct.CloudSkillsRestore
		switched = len(before.Skills) + len(before.Integrations) - len(restore.Skills) - len(restore.Integrations)
		persist, manual = true, true
	}
	if persist {
		st, err := s.store.SetCloudSkillsState(id, restore, manual)
		if err != nil {
			return switched, auth.AccountStatus{}, errors.Join(opErr, err)
		}
		status = st
	}
	if state != nil {
		if st, err := s.store.SetCloudSkills(id, state); err == nil {
			status = st
		}
	}
	return switched, status, opErr
}

// handleAdminCloudSkills checks, switches off or restores an account's
// built-in Quick skills: {"id", "action": "check" | "disable" | "restore"}.
// The gateway's sessions use none of them, and each enabled skill adds its
// entry to every turn's prompt.
func (s *Server) handleAdminCloudSkills(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID     string `json:"id"`
		Action string `json:"action"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Account `id` is required.")
		return
	}
	if req.Action != "check" && req.Action != "disable" && req.Action != "restore" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "`action` must be check, disable or restore.")
		return
	}
	if _, ok := s.store.GetAccount(req.ID); !ok {
		writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
		return
	}
	if !s.skillOps.acquire(req.ID) {
		writeOpenAIError(w, http.StatusConflict, "busy", "invalid_request_error", "Another built-in skill action is still running on this account.")
		return
	}
	defer s.skillOps.release(req.ID)

	ctx, cancel := context.WithTimeout(r.Context(), cloudSkillsTimeout)
	defer cancel()
	switched, status, err := s.runCloudSkills(ctx, req.ID, req.Action)
	if errors.Is(err, errNothingToRestore) {
		writeOpenAIError(w, http.StatusBadRequest, "nothing_to_restore", "invalid_request_error", "The gateway has not switched off any built-in skill on this account.")
		return
	}
	if err != nil {
		log.Printf("[admin] cloud skills %s account=%s failed after %d switch(es): %v", req.Action, req.ID, switched, err)
		writeOpenAIError(w, http.StatusBadGateway, "cloud_skills_failed", "api_error", err.Error())
		return
	}
	if cs := status.CloudSkills; cs != nil {
		log.Printf("[admin] cloud skills %s account=%s switched=%d enabled=%d/%d", req.Action, req.ID, switched, len(cs.Enabled), cs.Total)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"switched": switched,
		"account":  status,
	})
}
