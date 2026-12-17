package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"quick2api/internal/reqhistory"
	"quick2api/internal/telemetry"
)

// requestHistoryPage is the body of GET /admin/requests.
type requestHistoryPage struct {
	Entries []telemetry.RequestRecord `json:"entries"`
	// NextCursor is "" when there are no older entries.
	NextCursor    string `json:"next_cursor"`
	RetentionDays int    `json:"retention_days"`
	// ScanLimited reports a scan that stopped at its cap before the page was
	// full; NextCursor continues from there.
	ScanLimited bool `json:"scan_limited"`
}

// handleAdminRequests pages through the request history, newest first, with
// the filters applied on the server. Registered behind withAdminAuth.
func (s *Server) handleAdminRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	values := r.URL.Query()
	query := reqhistory.Query{
		Limit:  reqhistory.DefaultLimit,
		Cursor: strings.TrimSpace(values.Get("cursor")),
		Filter: reqhistory.Filter{
			Model:   values.Get("model"),
			Status:  strings.TrimSpace(values.Get("status")),
			Session: values.Get("session"),
			Q:       strings.TrimSpace(values.Get("q")),
		},
	}
	if v := strings.TrimSpace(values.Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			query.Limit = min(max(n, 1), reqhistory.MaxLimit)
		}
	}
	page, err := s.history.Query(query)
	if errors.Is(err, reqhistory.ErrInvalidCursor) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_cursor", "invalid_request_error", "The cursor is not one this endpoint issued.")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_history_unreadable", "api_error", err.Error())
		return
	}
	retention := s.history.RetentionDays()
	if s.history == nil {
		retention = s.conf().RequestHistoryDays
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, requestHistoryPage{
		Entries:       page.Entries,
		NextCursor:    page.NextCursor,
		RetentionDays: retention,
		ScanLimited:   page.ScanLimited,
	})
}
