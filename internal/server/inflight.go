package server

import (
	"net/http"
	"sort"
	"sync"
	"time"
)

// maxInflightListed bounds GET /admin/requests/inflight; total still counts
// every request.
const maxInflightListed = 200

// inflightEntry is one completion request that has not finished. The fields
// but account never change after the entry is registered; account is guarded
// by the registry's mutex.
type inflightEntry struct {
	id      string
	started time.Time
	model   string
	stream  bool
	session string
	account string
}

// inflightRegistry holds the requests being served, for the console's
// Requests page. The zero value is ready to use. It keeps no conversation
// text and no key material.
type inflightRegistry struct {
	mu      sync.Mutex
	entries map[string]*inflightEntry
}

// add registers e. The caller allocates e before the call, so the lock covers
// only the map insert.
func (g *inflightRegistry) add(e *inflightEntry) {
	g.mu.Lock()
	if g.entries == nil {
		g.entries = make(map[string]*inflightEntry)
	}
	g.entries[e.id] = e
	g.mu.Unlock()
}

// remove drops e; an entry that a later request with the same id replaced
// stays.
func (g *inflightRegistry) remove(e *inflightEntry) {
	g.mu.Lock()
	if g.entries[e.id] == e {
		delete(g.entries, e.id)
	}
	g.mu.Unlock()
}

// setAccount records the account the request's current attempt runs on.
func (g *inflightRegistry) setAccount(e *inflightEntry, account string) {
	if e == nil {
		return
	}
	g.mu.Lock()
	e.account = account
	g.mu.Unlock()
}

// inflightView is one request in the endpoint's answer.
type inflightView struct {
	ID        string `json:"id"`
	StartedAt int64  `json:"started_at"`
	ElapsedMs int64  `json:"elapsed_ms"`
	Model     string `json:"model"`
	AccountID string `json:"account_id"`
	Stream    bool   `json:"stream"`
	SessionID string `json:"session_id"`
}

// inflightPage is the body of GET /admin/requests/inflight.
type inflightPage struct {
	InFlight   []inflightView `json:"in_flight"`
	Total      int            `json:"total"`
	ServerTime int64          `json:"server_time"`
}

// snapshot lists the requests oldest first, at most limit of them, with the
// full count.
func (g *inflightRegistry) snapshot(now time.Time, limit int) inflightPage {
	g.mu.Lock()
	copied := make([]inflightEntry, 0, len(g.entries))
	for _, e := range g.entries {
		copied = append(copied, *e)
	}
	g.mu.Unlock()

	sort.Slice(copied, func(i, j int) bool {
		if !copied[i].started.Equal(copied[j].started) {
			return copied[i].started.Before(copied[j].started)
		}
		return copied[i].id < copied[j].id
	})
	page := inflightPage{Total: len(copied), ServerTime: now.UnixMilli()}
	if len(copied) > limit {
		copied = copied[:limit]
	}
	page.InFlight = make([]inflightView, 0, len(copied))
	for _, e := range copied {
		page.InFlight = append(page.InFlight, inflightView{
			ID:        e.id,
			StartedAt: e.started.Unix(),
			ElapsedMs: max(now.Sub(e.started).Milliseconds(), 0),
			Model:     e.model,
			AccountID: e.account,
			Stream:    e.stream,
			SessionID: e.session,
		})
	}
	return page
}

// trackInflight registers a request that has begun and returns the entry to
// pass to untrackInflight (deferred, so a panic removes it too). model is the
// request's label as the history records it: the catalog tier, never the
// client's string.
func (s *Server) trackInflight(id string, started time.Time, opts completionOptions, session string) *inflightEntry {
	e := &inflightEntry{
		id:      id,
		started: started,
		model:   clientModelName(opts.target.CanonicalID),
		stream:  opts.stream,
		session: session,
	}
	if opts.target.CanonicalID == "" {
		e.model = "unknown"
	}
	s.inflight.add(e)
	return e
}

// handleAdminRequestsInflight lists the completion requests being served,
// longest running first. Registered behind withAdminAuth.
func (s *Server) handleAdminRequestsInflight(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.inflight.snapshot(time.Now(), maxInflightListed))
}
