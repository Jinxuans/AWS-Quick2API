package server

import (
	"errors"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"unicode"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

// inlineMedia are the stored types a browser may show in place. Everything
// else is sent as a download: the bytes come from whoever called the gateway,
// and the console runs with the admin session, so a stored page or vector
// image must never be served as itself from the console's origin.
var inlineMedia = map[string]string{
	"png":  "image/png",
	"jpg":  "image/jpeg",
	"gif":  "image/gif",
	"webp": "image/webp",
}

// handleAdminRequestMedia returns one image or file a request carried, by the
// digest its content line names. Registered behind withAdminSession: API keys
// never read it.
func (s *Server) handleAdminRequestMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	if s.contentLogMode() == config.ContentOff {
		writeOpenAIError(w, http.StatusNotFound, "request_log_content_disabled", "invalid_request_error",
			"Conversation content logging is off (request_log_content=off).")
		return
	}
	query := r.URL.Query()
	digest := strings.TrimSpace(query.Get("digest"))
	if !convlog.ValidMediaDigest(digest) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_digest", "invalid_request_error", "Query parameter digest must be a lowercase hex sha256.")
		return
	}
	path, ext, err := s.convlog.MediaPath(digest)
	if errors.Is(err, convlog.ErrNotFound) {
		writeOpenAIError(w, http.StatusNotFound, "media_not_found", "invalid_request_error",
			"This attachment is not stored: it was too large, its request was not recorded, or it has expired.")
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_log_unreadable", "api_error", err.Error())
		return
	}
	file, err := os.Open(path)
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, "media_not_found", "invalid_request_error", "This attachment has expired.")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "request_log_unreadable", "api_error", err.Error())
		return
	}

	header := w.Header()
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	header.Set("Cross-Origin-Resource-Policy", "same-origin")
	if contentType, inline := inlineMedia[ext]; inline {
		header.Set("Content-Type", contentType)
		header.Set("Content-Disposition", "inline")
	} else {
		header.Set("Content-Type", "application/octet-stream")
		header.Set("Content-Disposition", downloadDisposition(query.Get("name"), digest, ext))
	}
	http.ServeContent(w, r, "", info.ModTime(), file)
}

// downloadDisposition names a download: the file's own name when the console
// passes it, reduced to a bare file name, else the digest. A name whose
// extension says another type than the one the file is stored as (ext) gets
// the stored one: a WAV sent as image-1.png downloads as image-1.wav.
func downloadDisposition(name, digest, ext string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if runes := []rune(name); len(runes) > 120 {
		name = string(runes[:120])
	}
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		name = digest[:12] + "." + ext
	} else if own := strings.ToLower(strings.TrimPrefix(path.Ext(name), ".")); ext != "bin" && own != ext && !(own == "jpeg" && ext == "jpg") {
		name = strings.TrimSuffix(name, path.Ext(name)) + "." + ext
	}
	if value := mime.FormatMediaType("attachment", map[string]string{"filename": name}); value != "" {
		return value
	}
	return "attachment"
}
