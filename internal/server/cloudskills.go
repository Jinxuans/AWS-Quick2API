package server

import (
	"context"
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

// busyAccounts lets one built-in skill action run per account at a time, so
// a double click cannot interleave two passes over the same switches.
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

// handleAdminCloudSkills checks, switches off or restores an account's
// built-in Quick skills: {"id", "action": "check" | "disable" | "restore"}.
// The gateway's sessions use none of them, and each enabled skill adds its
// entry to every turn's prompt. What "disable" switches off is persisted on
// the account so "restore" can switch exactly that back on.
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
	acct, err := s.store.EnsureFresh(ctx, req.ID, false)
	if err != nil {
		writeOpenAIError(w, http.StatusBadGateway, "token_refresh_failed", "api_error", err.Error())
		return
	}

	var (
		state    *auth.CloudSkills
		restore  *auth.CloudSkillsRestore
		switched int
		opErr    error
	)
	switch req.Action {
	case "check":
		state, opErr = s.manager.CloudSkills(ctx, acct)
	case "disable":
		var off *auth.CloudSkillsRestore
		off, state, opErr = s.manager.DisableCloudSkills(ctx, acct)
		if off != nil && len(off.Skills)+len(off.Integrations) > 0 {
			switched = len(off.Skills) + len(off.Integrations)
			restore = acct.CloudSkillsRestore.Merge(off)
		}
	case "restore":
		if acct.CloudSkillsRestore.Empty() {
			writeOpenAIError(w, http.StatusBadRequest, "nothing_to_restore", "invalid_request_error", "The gateway has not switched off any built-in skill on this account.")
			return
		}
		before := acct.CloudSkillsRestore
		restore, state, opErr = s.manager.RestoreCloudSkills(ctx, acct, before)
		if restore != nil {
			switched = len(before.Skills) + len(before.Integrations) - len(restore.Skills) - len(restore.Integrations)
		}
	}

	status := auth.AccountStatus{}
	if restore != nil {
		st, err := s.store.SetCloudSkillsRestore(req.ID, restore)
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "persist_failed", "api_error", err.Error())
			return
		}
		status = st
	}
	if state != nil {
		if st, err := s.store.SetCloudSkills(req.ID, state); err == nil {
			status = st
		}
	}
	if opErr != nil {
		log.Printf("[admin] cloud skills %s account=%s failed after %d switch(es): %v", req.Action, req.ID, switched, opErr)
		writeOpenAIError(w, http.StatusBadGateway, "cloud_skills_failed", "api_error", opErr.Error())
		return
	}
	log.Printf("[admin] cloud skills %s account=%s switched=%d enabled=%d/%d", req.Action, req.ID, switched, len(state.Enabled), state.Total)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"switched": switched,
		"account":  status,
	})
}
