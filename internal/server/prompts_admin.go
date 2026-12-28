package server

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"

	"quick2api/internal/prompts"
	"quick2api/internal/promptstore"
)

// EnablePromptStore attaches the persistent prompt override store. Call it
// before the server takes requests; a missing file starts from the built-in
// defaults.
func (s *Server) EnablePromptStore(path string) error {
	store, err := promptstore.Open(path)
	if err != nil {
		return err
	}
	s.promptStore = store
	return nil
}

// promptItemView is one group of the console's prompt inspector. Text is the
// wording in effect (trimmed for editable groups; a sample render for
// protocol groups whose exact text depends on the request).
type promptItemView struct {
	ID               string `json:"id"`
	Category         string `json:"category"`
	Text             string `json:"text"`
	Default          string `json:"default"`
	MaxLen           int    `json:"max_len"`
	Bytes            int    `json:"bytes"`
	Customized       bool   `json:"customized"`
	HasDefaultUpdate bool   `json:"has_default_update"`
}

type promptsView struct {
	Items []promptItemView `json:"items"`
}

// promptItems joins the catalog's wording with the overrides in effect.
func (s *Server) promptItems() promptsView {
	snap := s.promptStore.Snapshot()
	groups := prompts.Catalog()
	items := make([]promptItemView, 0, len(groups))
	for _, g := range groups {
		item := promptItemView{
			ID: g.ID, Category: g.Category, Text: g.Text,
			Default: g.Default, MaxLen: g.MaxLen, Bytes: len(g.Text),
		}
		if g.Category == prompts.CategoryEditable {
			if o, ok := snap[g.ID]; ok {
				item.Customized = true
				item.HasDefaultUpdate = o.BaseHash != "" && o.BaseHash != promptstore.DefaultHash(g.Default)
			}
		}
		items = append(items, item)
	}
	return promptsView{Items: items}
}

// handleAdminPrompts lists the gateway's injected prompt groups and saves
// overrides of the editable ones. Saving applies to the next turn at once;
// pooled sessions are closed so they do not keep answering under the old
// prompt.
func (s *Server) handleAdminPrompts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.promptItems())
	case http.MethodPut:
		s.putAdminPrompts(w, r)
	default:
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET and PUT are allowed.")
	}
}

func (s *Server) putAdminPrompts(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Overrides   map[string]string `json:"overrides"`
		Acknowledge []string          `json:"acknowledge"`
	}
	if err := decodeStrictJSON(r, 1<<20, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	changed, err := s.promptStore.Update(req.Overrides, req.Acknowledge)
	if err != nil {
		if errors.Is(err, promptstore.ErrInvalid) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, "prompt_save_failed", "server_error", err.Error())
		return
	}
	if changed {
		s.invalidatePromptSessions()
		ids := make([]string, 0, len(req.Overrides)+len(req.Acknowledge))
		for id := range req.Overrides {
			ids = append(ids, id)
		}
		ids = append(ids, req.Acknowledge...)
		slices.Sort(ids)
		ids = slices.Compact(ids)
		log.Printf("[admin] prompt overrides saved: %s", strings.Join(ids, ", "))
	}
	writeJSON(w, http.StatusOK, s.promptItems())
}

// invalidatePromptSessions closes every account's pooled and dormant
// conversations after a prompt change, so the next turn starts a session
// under the wording now in effect instead of continuing one built under the
// old wording.
func (s *Server) invalidatePromptSessions() {
	if s.manager == nil || s.store == nil {
		return
	}
	for _, acct := range s.store.AccountsSnapshot() {
		s.manager.InvalidateConn(acct.ID)
	}
}
