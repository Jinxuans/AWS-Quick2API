package server

import (
	"net/http"
	"strings"
)

// keyByID finds an inference key the way the console names it: the short hash
// the policy store and the config view use.
func (s *Server) keyByID(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	for _, key := range s.conf().APIKeys {
		if keyID(key) == id {
			return key, true
		}
	}
	return "", false
}

// handleAdminKeyCopy returns one inference key in full for the console's copy
// button; the key list itself only carries masked keys. It hands out the
// secret, so it is reachable only from a signed-in administrator: an admin API
// key is made to be pasted into scripts, not to read keys.
func (s *Server) handleAdminKeyCopy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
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
	key, ok := s.keyByID(strings.TrimSpace(req.ID))
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "key_not_found", "invalid_request_error", "no such key")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"key": key})
}
