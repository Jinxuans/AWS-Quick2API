package server

import (
	"net/http"
	"strings"
	"testing"
)

// Like /metrics, the profiles take administrator credentials only, and the
// unauthenticated copy net/http/pprof puts on the default mux is not served.
func TestAdminPprofAuthMatrix(t *testing.T) {
	srv := newTestServer(t)
	for _, tc := range []struct {
		name   string
		key    string
		status int
	}{
		{"no auth", "", http.StatusUnauthorized},
		{"inference key", "sk-test-secret", http.StatusUnauthorized},
		{"admin key", "sk-test-admin", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/admin/debug/pprof/", "/admin/debug/pprof/goroutine?debug=1", "/admin/debug/pprof/cmdline"} {
				if w := serve(t, srv, http.MethodGet, path, tc.key, "", nil); w.Code != tc.status {
					t.Errorf("%s: status = %d, want %d", path, w.Code, tc.status)
				}
			}
		})
	}
	if w := serve(t, srv, http.MethodGet, "/debug/pprof/", "sk-test-admin", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("/debug/pprof/: status = %d, want 404", w.Code)
	}
}

// Each path under the /admin prefix reaches its own profile, not the list.
func TestAdminPprofServesEachProfile(t *testing.T) {
	srv := newTestServer(t)
	get := func(path string) string {
		t.Helper()
		w := serve(t, srv, http.MethodGet, path, "sk-test-admin", "", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d: %s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if body := get("/admin/debug/pprof/"); !strings.Contains(body, "goroutine?debug=2") {
		t.Errorf("the list lacks the goroutine dump link:\n%s", body)
	}
	if body := get("/admin/debug/pprof/goroutine?debug=1"); !strings.HasPrefix(body, "goroutine profile: total") {
		t.Errorf("goroutine profile = %.80q", body)
	}
	// A CPU profile is gzipped protobuf.
	if body := get("/admin/debug/pprof/profile?seconds=1"); !strings.HasPrefix(body, "\x1f\x8b") {
		t.Errorf("CPU profile does not start with the gzip magic: %.16q", body)
	}
}
