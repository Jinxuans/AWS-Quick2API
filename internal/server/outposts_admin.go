package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"quick2api/internal/quick"
)

// outpostsScanTimeout bounds one read of an account's device records: a
// page a second, so a few thousand records take under a minute.
const outpostsScanTimeout = 5 * time.Minute

// handleAdminOutposts reads an account's device records in Quick for the
// console: {"id"}. It counts them by kind and removes nothing; the answer is
// the account's status with the reading in it.
func (s *Server) handleAdminOutposts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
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
	if _, ok := s.store.GetAccount(req.ID); !ok {
		writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), outpostsScanTimeout)
	defer cancel()
	info, err := s.manager.ScanOutposts(ctx, req.ID)
	if errors.Is(err, quick.ErrOutpostsBusy) {
		writeOpenAIError(w, http.StatusConflict, "busy", "invalid_request_error", "The account's device records are being read or cleaned already.")
		return
	}
	if err != nil {
		log.Printf("[admin] device records account=%s: %v", req.ID, err)
		writeOpenAIError(w, http.StatusBadGateway, "outposts_failed", "api_error", err.Error())
		return
	}
	log.Printf("[admin] device records account=%s total=%d gateway=%d empty=%d removable=%d", req.ID, info.Total, info.Gateway, info.Empty, info.Removable)
	for _, status := range s.store.Statuses() {
		if status.ID == req.ID {
			writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "account": status})
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
}
