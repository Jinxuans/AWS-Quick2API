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

// outpostsAccount reads {"id"} from a POST and checks the account exists. It
// has answered the request when ok is false.
func (s *Server) outpostsAccount(w http.ResponseWriter, r *http.Request) (id string, ok bool) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return "", false
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return "", false
	}
	id = strings.TrimSpace(req.ID)
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Account `id` is required.")
		return "", false
	}
	if _, found := s.store.GetAccount(id); !found {
		writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
		return "", false
	}
	return id, true
}

// writeAccountStatus answers with the account's current status.
func (s *Server) writeAccountStatus(w http.ResponseWriter, id string, code int, status string) {
	for _, st := range s.store.Statuses() {
		if st.ID == id {
			writeJSON(w, code, map[string]any{"status": status, "account": st})
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "account_not_found", "invalid_request_error", "Account not found.")
}

func writeOutpostsBusy(w http.ResponseWriter) {
	writeOpenAIError(w, http.StatusConflict, "busy", "invalid_request_error", "The account's device records are being read or cleaned already.")
}

// handleAdminOutposts reads an account's device records in Quick for the
// console: {"id"}. It counts them by kind and removes nothing; the answer is
// the account's status with the reading in it.
func (s *Server) handleAdminOutposts(w http.ResponseWriter, r *http.Request) {
	id, ok := s.outpostsAccount(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), outpostsScanTimeout)
	defer cancel()
	info, err := s.manager.ScanOutposts(ctx, id)
	if errors.Is(err, quick.ErrOutpostsBusy) {
		writeOutpostsBusy(w)
		return
	}
	if err != nil {
		log.Printf("[admin] device records account=%s: %v", id, err)
		writeOpenAIError(w, http.StatusBadGateway, "outposts_failed", "api_error", err.Error())
		return
	}
	log.Printf("[admin] device records account=%s total=%d gateway=%d empty=%d removable=%d", id, info.Total, info.Gateway, info.Empty, info.Removable)
	s.writeAccountStatus(w, id, http.StatusOK, "ok")
}

// handleAdminOutpostsClean starts removing an account's dead device records
// now: {"id"}. A backlog takes minutes (a removal a second), so the answer
// is 202 with the account's status, which carries `outposts_busy` and the
// shrinking reading until the work ends; the console polls it. It removes
// even while outpost_cleanup_dry_run is on, since this is an admin's
// explicit request. 409 while the account's records are being read or
// cleaned already.
func (s *Server) handleAdminOutpostsClean(w http.ResponseWriter, r *http.Request) {
	id, ok := s.outpostsAccount(w, r)
	if !ok {
		return
	}
	if err := s.manager.StartOutpostCleanup(id); err != nil {
		if errors.Is(err, quick.ErrOutpostsBusy) {
			writeOutpostsBusy(w)
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, "outposts_failed", "api_error", err.Error())
		return
	}
	log.Printf("[admin] device cleanup started account=%s", id)
	s.writeAccountStatus(w, id, http.StatusAccepted, "started")
}
