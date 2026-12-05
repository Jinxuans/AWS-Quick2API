package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

const (
	// searchTimeout bounds one search; the result says when it ran out.
	searchTimeout = 8 * time.Second
	// maxConcurrentSearches keeps scans of a large log from piling up.
	maxConcurrentSearches = 2
)

var searchSlots = make(chan struct{}, maxConcurrentSearches)

// requestSearchResponse is a search's hits plus what the console needs to
// explain them: the logging mode and how long text is kept.
type requestSearchResponse struct {
	Q string `json:"q"`
	*convlog.SearchResult
	Mode        string `json:"mode"`
	ContentDays int    `json:"content_days"`
	ElapsedMs   int64  `json:"elapsed_ms"`
}

// handleAdminRequestSearch finds text in the recorded conversations. It is
// registered behind withAdminAuth like the content endpoint it searches: a
// signed-in administrator or an admin API key, never an inference key.
func (s *Server) handleAdminRequestSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	if s.convlog == nil {
		writeOpenAIError(w, http.StatusNotFound, "request_log_disabled", "invalid_request_error", "Request logging is off (request_log=false).")
		return
	}
	mode := s.contentLogMode()
	if mode == config.ContentOff {
		writeOpenAIError(w, http.StatusNotFound, "request_log_content_disabled", "invalid_request_error",
			"Conversation content logging is off (request_log_content=off).")
		return
	}

	params := r.URL.Query()
	q := strings.TrimSpace(params.Get("q"))
	if q == "" {
		writeOpenAIError(w, http.StatusBadRequest, "missing_query", "invalid_request_error", "Query parameter q is required.")
		return
	}
	query := convlog.SearchQuery{Q: q, Scope: params.Get("scope")}
	switch query.Scope {
	case convlog.ScopeAll, convlog.ScopeInput, convlog.ScopeReply:
	default:
		writeOpenAIError(w, http.StatusBadRequest, "invalid_scope", "invalid_request_error", "scope must be empty, input or reply.")
		return
	}
	if v := params.Get("since"); v != "" {
		sec, err := strconv.ParseInt(v, 10, 64)
		if err != nil || sec < 0 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_since", "invalid_request_error", "since must be a Unix time in seconds.")
			return
		}
		query.Since = time.Unix(sec, 0)
	}
	if v := params.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_limit", "invalid_request_error", "limit must be a positive number.")
			return
		}
		query.Limit = n
	}

	select {
	case searchSlots <- struct{}{}:
		defer func() { <-searchSlots }()
	default:
		w.Header().Set("Retry-After", "2")
		writeOpenAIError(w, http.StatusTooManyRequests, "search_busy", "rate_limit_error", "Other searches are running; try again in a moment.")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), searchTimeout)
	defer cancel()
	started := time.Now()
	result, err := s.convlog.SearchContent(ctx, query)
	if errors.Is(err, convlog.ErrEmptyQuery) || errors.Is(err, convlog.ErrQueryTooLong) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_query", "invalid_request_error", err.Error())
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "search_failed", "api_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, requestSearchResponse{
		Q:            q,
		SearchResult: result,
		Mode:         mode,
		ContentDays:  s.conf().RequestLogContentDays,
		ElapsedMs:    time.Since(started).Milliseconds(),
	})
}
