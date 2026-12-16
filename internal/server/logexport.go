package server

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"quick2api/internal/telemetry"
)

// maxExportDays bounds how far back a log export reaches.
const maxExportDays = 30

// handleAdminLogsExport downloads a ZIP of the runtime log buffer and the
// request log's metadata files of the last days (?days=, default 1). Request
// log content files are never included: they hold conversation text.
func (s *Server) handleAdminLogsExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	days := 1
	if v := strings.TrimSpace(r.URL.Query().Get("days")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxExportDays {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", fmt.Sprintf("days must be between 1 and %d", maxExportDays))
			return
		}
		days = n
	}
	now := time.Now()
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="quick2api-logs-%s.zip"`, now.In(s.conf().Location()).Format("20060102-150405")))
	w.Header().Set("Cache-Control", "no-store")
	zw := zip.NewWriter(w)
	defer zw.Close()

	if f, err := zw.CreateHeader(&zip.FileHeader{Name: "runtime.log", Method: zip.Deflate, Modified: now}); err == nil {
		writeRuntimeLog(f, s.logs)
	}
	if s.convlog == nil {
		return
	}
	root := filepath.Join(s.conf().RequestLogDir, "sessions")
	since := now.Add(-time.Duration(days) * 24 * time.Hour)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".content.jsonl") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().Before(since) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		return addFile(zw, "requests/"+filepath.ToSlash(rel), path, info.ModTime())
	})
	if err != nil {
		log.Printf("[admin] log export stopped: %v", err)
	}
}

// writeRuntimeLog writes the whole buffer, which holds at most 1000 lines.
func writeRuntimeLog(w io.Writer, logs *telemetry.LogBuffer) {
	for _, e := range logs.Query(telemetry.LogQuery{Limit: 1000}).Entries {
		fmt.Fprintf(w, "%s %-5s [%s] %s\n", e.Time, strings.ToUpper(e.Level), e.Tag, e.Message)
	}
}

func addFile(zw *zip.Writer, name, path string, modified time.Time) error {
	src, err := os.Open(path)
	if err != nil {
		return nil // rotated away meanwhile
	}
	defer src.Close()
	dst, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: modified})
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	return err
}
