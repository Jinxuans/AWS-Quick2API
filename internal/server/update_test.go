package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"quick2api/internal/buildinfo"
	"quick2api/internal/update"
)

// fakeGitHub serves one release for linux/amd64 and counts the API calls.
type fakeGitHub struct {
	srv      *httptest.Server
	tag      string
	files    map[string][]byte
	apiCalls atomic.Int64
	// notFound is a repository without a release; hidden one GitHub does
	// not show at all (private, renamed or deleted).
	notFound, hidden bool
}

const newProgram = "the new program bytes"

func newFakeGitHub(t *testing.T, tag string) *fakeGitHub {
	t.Helper()
	g := &fakeGitHub{tag: tag, files: map[string][]byte{}}
	pkg := update.PackageName(tag, "linux", "amd64")
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	entry := strings.TrimSuffix(pkg, ".tar.gz") + "/quick2api"
	_ = tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o755, Size: int64(len(newProgram)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(newProgram))
	_ = tw.Close()
	_ = gz.Close()
	g.files[pkg] = out.Bytes()
	sum := sha256.Sum256(g.files[pkg])
	g.files["SHA256SUMS"] = []byte(hex.EncodeToString(sum[:]) + "  " + pkg + "\n")

	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			g.apiCalls.Add(1)
			switch {
			case g.hidden:
				http.NotFound(w, r)
				return
			case !strings.HasSuffix(r.URL.Path, "/releases/latest"):
				_, _ = w.Write([]byte(`{"full_name":"o/r"}`))
				return
			case g.notFound:
				http.NotFound(w, r)
				return
			}
			type asset struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
			}
			var assets []asset
			for name := range g.files {
				assets = append(assets, asset{Name: name, URL: g.srv.URL + "/dl/" + name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": g.tag, "html_url": "https://example.test/releases/" + g.tag, "body": "what changed",
				"published_at": "2026-12-01T00:00:00Z", "assets": assets,
			})
			return
		}
		data, ok := g.files[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

// updateServer is a server whose updater talks to the fake GitHub, running as
// version current from a temporary program file.
func updateServer(t *testing.T, g *fakeGitHub, current string) (*Server, *http.Cookie, string) {
	t.Helper()
	old := buildinfo.Version
	buildinfo.Version = current
	t.Cleanup(func() { buildinfo.Version = old })

	srv := newTestServer(t)
	exe := filepath.Join(t.TempDir(), "quick2api")
	if err := os.WriteFile(exe, []byte("the old program"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv.SetExecutable(exe)
	// The fake program is text, not something to run: a test of the preflight
	// installs its own.
	srv.update.preflight = func(context.Context, string) error { return nil }
	srv.update.newUpdater = func() (*update.Updater, error) {
		return &update.Updater{
			Repo: "o/r", APIBase: g.srv.URL, Client: g.srv.Client(), UserAgent: "test", GOOS: "linux", GOARCH: "amd64",
			Verify: func(context.Context, string, string) error { return nil },
		}, nil
	}
	return srv, adminCookie(t, srv), exe
}

func updAdmin(srv *Server, cookie *http.Cookie, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if cookie != nil {
		req.AddCookie(cookie)
	} else {
		req.Header.Set("Authorization", "Bearer "+srv.conf().AdminAPIKeys[0])
	}
	if method != http.MethodGet {
		req.Header.Set(adminCSRFHeader, adminCSRFValue)
		withConsoleOrigin(req)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func checkUpdate(t *testing.T, srv *Server, cookie *http.Cookie, query string) updateInfo {
	t.Helper()
	w := updAdmin(srv, cookie, http.MethodGet, "/admin/update/check"+query, "")
	if w.Code != http.StatusOK {
		t.Fatalf("check: %d %s", w.Code, w.Body.String())
	}
	var info updateInfo
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	return info
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdateCheckReportsANewerRelease(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")

	info := checkUpdate(t, srv, cookie, "")
	if info.Current != "v1.0.0" || !info.CurrentKnown || info.Latest != "v1.1.0" || !info.Available ||
		!info.HasPackage || !info.CanInstall || info.Notes != "what changed" ||
		info.URL != "https://example.test/releases/v1.1.0" || info.Repo != "o/r" || info.Error != "" {
		t.Fatalf("info = %+v", info)
	}
	if info.Platform == "" || info.PublishedAt != "2026-12-01T00:00:00Z" || info.CheckedAt == 0 || info.Seamless {
		t.Fatalf("info = %+v", info)
	}
}

func TestUpdateCheckAvailability(t *testing.T) {
	for _, c := range []struct {
		current   string
		known     bool
		available bool
	}{
		{"v1.0.0", true, true},
		{"v1.1.0", true, false},
		{"v2.0.0", true, false},
		{"v1.1.0-rc1", true, true},
		{"dev", false, true},
		{"staging", false, true},
	} {
		g := newFakeGitHub(t, "v1.1.0")
		srv, cookie, _ := updateServer(t, g, c.current)
		info := checkUpdate(t, srv, cookie, "")
		if info.CurrentKnown != c.known || info.Available != c.available {
			t.Errorf("current %q: known=%v available=%v, want %v %v", c.current, info.CurrentKnown, info.Available, c.known, c.available)
		}
	}
}

func TestUpdateCheckSaysWhyItFailed(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	g.notFound = true
	srv, cookie, _ := updateServer(t, g, "v1.0.0")
	info := checkUpdate(t, srv, cookie, "")
	if info.ErrorCode != "no_release" || info.Available || info.Latest != "" {
		t.Fatalf("info = %+v", info)
	}

	// A private repository is told apart from one without a release.
	g.hidden = true
	srv.update.lookupAt = time.Time{}
	if info := checkUpdate(t, srv, cookie, ""); info.ErrorCode != "repo_unreachable" || info.Available || info.Latest != "" {
		t.Fatalf("info = %+v", info)
	}

	// An address nothing answers on is a failed check, not a crash.
	srv.update.newUpdater = func() (*update.Updater, error) {
		return &update.Updater{Repo: "o/r", APIBase: "http://127.0.0.1:1", UserAgent: "t", GOOS: "linux", GOARCH: "amd64"}, nil
	}
	srv.update.lookupAt = time.Time{}
	if info := checkUpdate(t, srv, cookie, ""); info.ErrorCode != "check_failed" || info.Error == "" {
		t.Fatalf("info = %+v", info)
	}
}

// One lookup serves the checks of the next two minutes; the button can force
// a new one, but not more often than every few seconds.
func TestUpdateCheckCachesTheLookup(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")

	checkUpdate(t, srv, cookie, "")
	checkUpdate(t, srv, cookie, "")
	checkUpdate(t, srv, cookie, "?force=1")
	if n := g.apiCalls.Load(); n != 1 {
		t.Fatalf("three checks right after each other made %d GitHub calls, want 1", n)
	}
	srv.update.lookupAt = time.Now().Add(-30 * time.Second)
	checkUpdate(t, srv, cookie, "")
	if n := g.apiCalls.Load(); n != 1 {
		t.Fatalf("a normal check within the cache time made a call: %d", n)
	}
	checkUpdate(t, srv, cookie, "?force=1")
	if n := g.apiCalls.Load(); n != 2 {
		t.Fatalf("a forced check after the gap must look again: %d calls", n)
	}
	srv.update.lookupAt = time.Now().Add(-3 * time.Minute)
	checkUpdate(t, srv, cookie, "")
	if n := g.apiCalls.Load(); n != 3 {
		t.Fatalf("a stale cache must look again: %d calls", n)
	}
}

func TestUpdateCheckSaysWhenTheProgramCannotBeReplaced(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")
	srv.SetExecutable(filepath.Join(t.TempDir(), "no", "such", "dir", "quick2api"))
	info := checkUpdate(t, srv, cookie, "")
	if info.CanInstall || !strings.Contains(info.InstallError, "cannot write next to the program") {
		t.Fatalf("info = %+v", info)
	}
	srv.SetExecutable("")
	if info := checkUpdate(t, srv, cookie, ""); info.CanInstall || info.InstallError == "" {
		t.Fatalf("info = %+v", info)
	}
}

// Only a signed-in administrator reaches either endpoint.
func TestUpdateEndpointsRefuseAPIKeys(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, _, exe := updateServer(t, g, "v1.0.0")
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/update/check", ""},
		{http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`},
	} {
		for name, call := range map[string]*httptest.ResponseRecorder{
			"admin api key": updAdmin(srv, nil, c.method, c.path, c.body),
			"inference key": func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
				req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
				req.Header.Set(adminCSRFHeader, adminCSRFValue)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				return w
			}(),
			"nothing": func() *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
				return w
			}(),
		} {
			if call.Code != http.StatusForbidden || errorCode(call.Body.String()) != "admin_session_required" {
				t.Errorf("%s %s with %s: %d %s", c.method, c.path, name, call.Code, call.Body.String())
			}
		}
	}
	if read(t, exe) != "the old program" || g.apiCalls.Load() != 0 {
		t.Fatal("a refused request must do nothing")
	}
	// A session without the CSRF header cannot start an update either.
	cookie := adminCookie(t, srv)
	req := httptest.NewRequest(http.MethodPost, "/admin/update/apply", strings.NewReader(`{"tag":"v1.1.0"}`))
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden || errorCode(w.Body.String()) != "csrf_check_failed" || read(t, exe) != "the old program" {
		t.Fatalf("apply without the CSRF header: %d %s", w.Code, w.Body.String())
	}
}

func TestUpdateApplyRefusals(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, exe := updateServer(t, g, "v1.0.0")
	apply := func(body string) (int, string) {
		w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", body)
		return w.Code, errorCode(w.Body.String())
	}
	untouched := func(step string) {
		t.Helper()
		if read(t, exe) != "the old program" || srv.update.draining.Load() || srv.update.applying.Load() {
			t.Fatalf("%s: the program must be untouched and ready for another try", step)
		}
		select {
		case <-srv.RestartRequested():
			t.Fatalf("%s: a refused update must not restart", step)
		default:
		}
	}

	for body, want := range map[string]string{
		``:                           "invalid_request",
		`{}`:                         "invalid_request",
		`{"tag":""}`:                 "invalid_request",
		`{"tag":"v1.1.0","x"`:        "invalid_request",
		`{"tag":"v1.1.0","extra":1}`: "invalid_request",
	} {
		if code, kind := apply(body); code != http.StatusBadRequest || kind != want {
			t.Errorf("body %q: %d %s", body, code, kind)
		}
	}
	untouched("bad bodies")

	if code, kind := apply(`{"tag":"v1.0.5"}`); code != http.StatusConflict || kind != "release_changed" {
		t.Fatalf("a tag that is not the latest: %d %s", code, kind)
	}
	untouched("release changed")

	old := buildinfo.Version
	buildinfo.Version = "v1.1.0"
	if code, kind := apply(`{"tag":"v1.1.0"}`); code != http.StatusConflict || kind != "already_latest" {
		t.Fatalf("already on it: %d %s", code, kind)
	}
	buildinfo.Version = old
	untouched("already latest")

	pkg := update.PackageName("v1.1.0", "linux", "amd64")
	g.files[pkg] = append(g.files[pkg], 0)
	if code, kind := apply(`{"tag":"v1.1.0"}`); code != http.StatusBadGateway || kind != "checksum_mismatch" {
		t.Fatalf("a tampered download: %d %s", code, kind)
	}
	untouched("checksum")
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Fatalf("nothing may be left next to the program: %v", entries)
	}

	delete(g.files, "SHA256SUMS")
	if code, kind := apply(`{"tag":"v1.1.0"}`); code != http.StatusUnprocessableEntity || kind != "no_package" {
		t.Fatalf("a release without checksums: %d %s", code, kind)
	}
	untouched("no package")

	g.notFound = true
	srv.update.lookupAt = time.Time{}
	if code, kind := apply(`{"tag":"v1.1.0"}`); code != http.StatusNotFound || kind != "no_release" {
		t.Fatalf("no release: %d %s", code, kind)
	}
	untouched("no release")

	srv.update.applying.Store(true)
	if code, kind := apply(`{"tag":"v1.1.0"}`); code != http.StatusConflict || kind != "update_in_progress" {
		t.Fatalf("a second update: %d %s", code, kind)
	}
	if !srv.update.applying.Load() {
		t.Fatal("a refused second update must not clear the first one's mark")
	}
}

func TestUpdateApplyInstallsAndAsksForARestart(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, exe := updateServer(t, g, "v1.0.0")

	w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] != "restarting" || resp["from"] != "v1.0.0" || resp["to"] != "v1.1.0" {
		t.Fatalf("response = %v", resp)
	}
	if read(t, exe) != newProgram || read(t, update.Previous(exe)) != "the old program" {
		t.Fatalf("exe=%q prev=%q", read(t, exe), read(t, update.Previous(exe)))
	}
	select {
	case <-srv.RestartRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("with nothing in flight the restart must be asked for at once")
	}
	if info := checkUpdate(t, srv, cookie, ""); !info.Applying {
		t.Fatal("the console must see the update as running until the process restarts")
	}
}

// Requests already inside finish; new API requests are turned away; the
// restart waits for the first and not for the second.
func TestUpdateWaitsForRequestsInFlightAndTurnsNewOnesAway(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")

	ok, release := srv.admit("/v1/chat/completions")
	if !ok {
		t.Fatal("a request is admitted before any update")
	}
	if w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`); w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for !srv.update.draining.Load() {
		if time.Now().After(deadline) {
			t.Fatal("the server never started draining")
		}
		time.Sleep(10 * time.Millisecond)
	}

	for _, path := range []string{"/v1/models", "/v1/chat/completions", "/v1/messages", "/v1/responses", "/admin/playground/chat"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Errorf("%s while draining: %d %s", path, w.Code, w.Body.String())
		}
		if strings.HasPrefix(path, "/v1/messages") {
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Type != "error" || body.Error.Type != "api_error" {
				t.Errorf("%s while draining must use the Anthropic shape: %s", path, w.Body.String())
			}
			continue
		}
		if errorCode(w.Body.String()) != "server_restarting" {
			t.Errorf("%s while draining: %d %s", path, w.Code, w.Body.String())
		}
	}
	// What is not the API keeps answering: the signed-in console polls it to see the new version.
	if w := updAdmin(srv, cookie, http.MethodGet, "/healthz", ""); true {
		if w.Code == http.StatusServiceUnavailable && errorCode(w.Body.String()) == "server_restarting" {
			t.Fatal("/healthz must keep answering while draining")
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["version"] != "v1.0.0" {
			t.Fatalf("/healthz must say which version runs: %v", body)
		}
	}
	if w := updAdmin(srv, cookie, http.MethodGet, "/admin/update/check", ""); w.Code != http.StatusOK {
		t.Fatalf("the console must keep working: %d", w.Code)
	}

	select {
	case <-srv.RestartRequested():
		t.Fatal("the restart must wait for the request in flight")
	case <-time.After(400 * time.Millisecond):
	}
	release()
	select {
	case <-srv.RestartRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("the restart must follow once the last request is done")
	}
	if n := srv.update.inflight.Load(); n != 0 {
		t.Fatalf("every refused or finished request must be counted out, %d left", n)
	}
}

// A request that never ends cannot hold an update back for ever.
func TestUpdateRestartsAfterTheDrainTimeEvenWithRequestsLeft(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")
	srv.update.drain = 300 * time.Millisecond
	if ok, _ := srv.admit("/v1/chat/completions"); !ok {
		t.Fatal("admit")
	}
	start := time.Now()
	if w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`); w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-srv.RestartRequested():
	case <-time.After(5 * time.Second):
		t.Fatal("the drain time must end the wait")
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("restarted after only %s, before the drain time", waited)
	}
}

// Only the API is guarded; counting is exact however a request ends.
func TestAdmitOnlyGuardsTheAPI(t *testing.T) {
	srv := newTestServer(t)
	for path, guarded := range map[string]bool{
		"/v1/models": true, "/v1/chat/completions": true, "/v1/messages/count_tokens": true,
		"/admin/playground/chat": true, "/admin/status": false, "/healthz": false, "/admin/update/apply": false, "/": false,
	} {
		ok, done := srv.admit(path)
		if !ok {
			t.Fatalf("%s: admitted before draining", path)
		}
		if got := srv.update.inflight.Load() == 1; got != guarded {
			t.Errorf("%s: counted=%v, want %v", path, got, guarded)
		}
		done()
		if n := srv.update.inflight.Load(); n != 0 {
			t.Errorf("%s: %d left after done", path, n)
		}
	}
	srv.update.draining.Store(true)
	if ok, _ := srv.admit("/v1/models"); ok {
		t.Fatal("draining must refuse the API")
	}
	if ok, _ := srv.admit("/admin/status"); !ok {
		t.Fatal("draining must not refuse the console")
	}
	if n := srv.update.inflight.Load(); n != 0 {
		t.Fatalf("a refused request is not in flight: %d", n)
	}
}

func TestHealthAndStatusReportTheVersion(t *testing.T) {
	old := buildinfo.Version
	buildinfo.Version = "v3.2.1"
	defer func() { buildinfo.Version = old }()
	srv := newTestServer(t)

	w := httptest.NewRecorder()
	probe := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	probe.RemoteAddr = "127.0.0.1:40000" // the container's own health check
	srv.ServeHTTP(w, probe)
	var health map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &health)
	if health["version"] != "v3.2.1" {
		t.Fatalf("/healthz = %v", health)
	}
	status := updAdmin(srv, nil, http.MethodGet, "/admin/status", "")
	var body map[string]any
	_ = json.Unmarshal(status.Body.Bytes(), &body)
	if body["version"] != "v3.2.1" {
		t.Fatalf("/admin/status = %v", body)
	}
}
