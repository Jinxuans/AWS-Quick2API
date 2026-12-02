package server

import (
	"errors"
	"net/http"
	"strings"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

// requestContent is one request's recorded conversation text. Messages align
// 1:1 with the request's message events in /admin/requests/detail.
type requestContent struct {
	Req      string                   `json:"req"`
	Mode     string                   `json:"mode"`
	System   *convlog.ContentSystem   `json:"system"`
	Messages []convlog.ContentMessage `json:"messages"`
}

// handleAdminRequestContent returns one request's recorded conversation text.
// Registered behind withAdminAuth: a signed-in administrator or an admin API
// key reads it; inference keys never do.
func (s *Server) handleAdminRequestContent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	mode := s.contentLogMode()
	if mode == config.ContentOff {
		writeOpenAIError(w, http.StatusNotFound, "request_log_content_disabled", "invalid_request_error",
			"Conversation content logging is off (request_log_content=off).")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeOpenAIError(w, http.StatusBadRequest, "missing_id", "invalid_request_error", "Query parameter id is required.")
		return
	}
	content, err := s.convlog.LookupContent(id)
	if errors.Is(err, convlog.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "request_content_not_found", "invalid_request_error",
			"No conversation text is recorded for this request: it succeeded under request_log_content=errors, predates the setting, or its text has expired.")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_log_unreadable", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, requestContent{Req: content.Req, Mode: mode, System: content.System, Messages: content.Messages})
}
