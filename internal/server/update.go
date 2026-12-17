package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/buildinfo"
	"quick2api/internal/netproxy"
	"quick2api/internal/update"
)

// The console can check GitHub for a newer release and, when the program file
// can be replaced, install it: download, verify, replace the program file,
// drain the requests in flight and restart in place (internal/update). Both
// endpoints take only a signed-in administrator; an API key never reaches them.

const (
	// updateCacheTTL keeps one GitHub lookup for a short while, so opening the
	// console and pressing "check" do not each spend GitHub's anonymous limit.
	updateCacheTTL = 2 * time.Minute
	// updateForceGap is the least time between two lookups a button press
	// can force.
	updateForceGap = 10 * time.Second
	// updateDrain is how long in-flight requests get to finish before the
	// restart ends them.
	updateDrain = 60 * time.Second
	// updateNotesMax bounds the release notes sent to the console.
	updateNotesMax = 4000
)

// updateState is what the updater keeps between requests.
type updateState struct {
	mu        sync.Mutex
	release   *update.Release
	lookupErr error
	lookupAt  time.Time

	// applying is set from the moment an update starts installing until the
	// process restarts; only one runs at a time.
	applying atomic.Bool
	// inflight counts /v1 requests inside the server; draining turns new ones
	// away while an update waits for them.
	inflight atomic.Int64
	draining atomic.Bool

	restart     chan struct{}
	restartOnce sync.Once

	// failure is why the last update did not take place (guarded by mu): the
	// successor could not start, so this process kept serving.
	failure string

	exe string
	// requestUpgrade, set by SetSeamless under a master, replaces the drain
	// and restart: it asks the master to start a successor that serves at once
	// while this process finishes its streams.
	requestUpgrade func() error
	// Overridable in tests.
	newUpdater func() (*update.Updater, error)
	drain      time.Duration
	// preflight runs the downloaded program against the current configuration
	// before it replaces the running one; nil means checkStagedConfig.
	preflight func(ctx context.Context, staged string) error
}

// SetExecutable tells the server which file is the running program. It must
// be read at start: after an update the file is renamed, and the operating
// system then reports the new name for the old file.
func (s *Server) SetExecutable(path string) { s.update.exe = path }

// Executable is the file an update replaces and a restart starts.
func (s *Server) Executable() string { return s.update.exe }

// SetSeamless makes the console's update hand over to a successor process
// instead of draining and restarting: once the new file is installed,
// requestUpgrade asks the master to start it. Call before serving.
func (s *Server) SetSeamless(requestUpgrade func() error) { s.update.requestUpgrade = requestUpgrade }

// UpdateAborted tells the server that the update it handed over to never took
// place: the new version could not start and this process keeps serving. It
// ends the "updating" state and keeps the reason for the console. Safe to call
// from any goroutine.
func (s *Server) UpdateAborted(reason string) {
	s.update.mu.Lock()
	s.update.failure = reason
	s.update.mu.Unlock()
	s.update.applying.Store(false)
	log.Printf("[quick2api] update: the new version could not take over (%s); still running %s", reason, buildinfo.Get().Version)
}

// checkStagedConfig runs the downloaded program's -check-config against the
// configuration this process runs on (same working directory, environment and
// config file), so a version that would refuse to start is caught while this
// one still serves and nothing has been replaced.
func (s *Server) checkStagedConfig(ctx context.Context, staged string) error {
	args := []string{"-check-config"}
	if s.configPath != "" {
		if _, err := os.Stat(s.configPath); err == nil {
			args = append(args, "-config", s.configPath)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, staged, args...)
	// Killing the program at the deadline is not enough when it left a child
	// holding the output pipe: Wait would block until that child exits.
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	text := strings.TrimSpace(string(out))
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return errors.New("the new program did not answer the configuration check in time; try again")
	case strings.Contains(text, "flag provided but not defined"):
		// A program from before -check-config cannot be asked.
		log.Printf("[quick2api] update: the new program has no -check-config; installing without a preflight")
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("the new program did not run: %w", err)
	}
	line := text
	if i := strings.LastIndex(text, "\n"); i >= 0 {
		line = strings.TrimSpace(text[i+1:])
	}
	if line == "" {
		line = exit.Error()
	}
	return errors.New(line)
}

// RestartRequested is closed when an update has been installed and the
// requests in flight are done (or out of time): the program should shut down
// and start the new file.
func (s *Server) RestartRequested() <-chan struct{} { return s.update.restart }

// guardedPath is an endpoint the restart waits for and then turns away.
func guardedPath(p string) bool {
	return strings.HasPrefix(p, "/v1/") || p == "/admin/playground/chat"
}

// admit counts a guarded request in and reports whether it may run. The count
// goes up before the draining check, so a request that passes the check is
// always one the restart waits for. The returned func counts it out.
func (s *Server) admit(path string) (ok bool, done func()) {
	if !guardedPath(path) {
		return true, func() {}
	}
	s.update.inflight.Add(1)
	done = func() { s.update.inflight.Add(-1) }
	if s.update.draining.Load() {
		done()
		return false, func() {}
	}
	return true, done
}

func writeRestarting(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "5")
	if anthropicRoute(r) {
		writeAnthropicError(w, http.StatusServiceUnavailable, "api_error",
			"quick2api is restarting; retry in a few seconds.")
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "server_restarting", "server_error",
		"quick2api is restarting; retry in a few seconds.")
}

func (s *Server) updater() (*update.Updater, error) {
	if s.update.newUpdater != nil {
		return s.update.newUpdater()
	}
	transport, err := netproxy.NewTransport(nil, s.conf().ProxyURL)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
				return errors.New("refusing a redirect away from https")
			}
			return nil
		},
	}
	return update.New(client, "quick2api/"+buildinfo.Get().Version, runtime.GOOS, runtime.GOARCH)
}

// updateInfo is the console's view of the update state.
type updateInfo struct {
	Current      string `json:"current"`
	CurrentKnown bool   `json:"current_known"`
	Latest       string `json:"latest,omitempty"`
	Available    bool   `json:"available"`
	URL          string `json:"url,omitempty"`
	Notes        string `json:"notes,omitempty"`
	PublishedAt  string `json:"published_at,omitempty"`
	Platform     string `json:"platform"`
	Repo         string `json:"repo,omitempty"`
	HasPackage   bool   `json:"has_package"`
	CanInstall   bool   `json:"can_install"`
	InstallError string `json:"install_error,omitempty"`
	CheckedAt    int64  `json:"checked_at,omitempty"`
	Applying     bool   `json:"applying"`
	// ApplyFailure is why the last update did not take place: the new version
	// could not start and this one kept serving.
	ApplyFailure string `json:"apply_failure,omitempty"`
	// Seamless reports that an update hands over to the new version
	// (seamless_update under a master) instead of draining and restarting.
	Seamless  bool   `json:"seamless"`
	Error     string `json:"error,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

// lookup is the latest release, from the cache unless it is stale or the
// button forced a fresh one.
func (s *Server) lookup(ctx context.Context, u *update.Updater, force bool) (*update.Release, time.Time, error) {
	s.update.mu.Lock()
	defer s.update.mu.Unlock()
	age := time.Since(s.update.lookupAt)
	fresh := !s.update.lookupAt.IsZero() && (age < updateCacheTTL && !force || age < updateForceGap)
	if !fresh {
		s.update.release, s.update.lookupErr = nil, nil
		rel, err := u.Latest(ctx)
		s.update.release, s.update.lookupErr, s.update.lookupAt = rel, err, time.Now()
	}
	return s.update.release, s.update.lookupAt, s.update.lookupErr
}

func (s *Server) updateInfo(ctx context.Context, force bool) updateInfo {
	build := buildinfo.Get()
	info := updateInfo{
		Current:  build.Version,
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Applying: s.update.applying.Load(),
		Seamless: s.update.requestUpgrade != nil,
	}
	s.update.mu.Lock()
	info.ApplyFailure = s.update.failure
	s.update.mu.Unlock()
	_, info.CurrentKnown = update.CompareVersions(build.Version, build.Version)
	u, err := s.updater()
	if err != nil {
		info.Error, info.ErrorCode = err.Error(), "update_unavailable"
		return info
	}
	info.Repo = u.Repo
	if s.update.exe == "" {
		info.InstallError = "the program's own file is unknown"
	} else if err := update.CheckWritable(s.update.exe); err != nil {
		info.InstallError = err.Error()
	} else {
		info.CanInstall = true
	}

	rel, at, err := s.lookup(ctx, u, force)
	info.CheckedAt = at.Unix()
	switch {
	case errors.Is(err, update.ErrNoRelease):
		info.Error, info.ErrorCode = err.Error(), "no_release"
	case errors.Is(err, update.ErrRepoUnreachable):
		info.Error, info.ErrorCode = err.Error(), "repo_unreachable"
	case errors.Is(err, update.ErrRateLimited):
		info.Error, info.ErrorCode = err.Error(), "rate_limited"
	case err != nil:
		info.Error, info.ErrorCode = err.Error(), "check_failed"
	default:
		info.Latest, info.URL = rel.Tag, rel.URL
		info.Notes = rel.Notes
		if len(info.Notes) > updateNotesMax {
			info.Notes = info.Notes[:updateNotesMax] + "…"
		}
		if !rel.PublishedAt.IsZero() {
			info.PublishedAt = rel.PublishedAt.UTC().Format(time.RFC3339)
		}
		info.HasPackage = u.Has(rel)
		// A build that is not a release (dev, a custom name) cannot be placed
		// before or after one, so a release is offered and the console says so.
		if cmp, known := update.CompareVersions(build.Version, rel.Tag); known {
			info.Available = cmp < 0
		} else {
			info.Available = true
		}
	}
	return info
}

// handleAdminUpdateCheck reports the running version and the newest release.
func (s *Server) handleAdminUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	writeJSON(w, http.StatusOK, s.updateInfo(ctx, r.URL.Query().Get("force") == "1"))
}

func writeUpdateError(w http.ResponseWriter, err error) {
	status, code := http.StatusBadGateway, "update_failed"
	switch {
	case errors.Is(err, update.ErrNoRelease):
		status, code = http.StatusNotFound, "no_release"
	case errors.Is(err, update.ErrRepoUnreachable):
		status, code = http.StatusNotFound, "repo_unreachable"
	case errors.Is(err, update.ErrRateLimited):
		status, code = http.StatusTooManyRequests, "rate_limited"
	case errors.Is(err, update.ErrNoPackage):
		status, code = http.StatusUnprocessableEntity, "no_package"
	case errors.Is(err, update.ErrChecksum):
		code = "checksum_mismatch"
	case errors.Is(err, update.ErrVerify):
		code = "verify_failed"
	}
	writeOpenAIError(w, status, code, "api_error", err.Error())
}

// handleAdminUpdateApply installs the release the console showed. The tag in
// the request must still be the latest one: a console left open must not
// install a release it never displayed.
func (s *Server) handleAdminUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		Tag string `json:"tag"`
	}
	if err := decodeStrictJSON(r, 1024, &req); err != nil || strings.TrimSpace(req.Tag) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", `Body must be {"tag": "v1.2.3"}.`)
		return
	}
	if s.update.exe == "" {
		writeOpenAIError(w, http.StatusInternalServerError, "update_unavailable", "api_error", "The program's own file is unknown.")
		return
	}
	if !s.update.applying.CompareAndSwap(false, true) {
		writeOpenAIError(w, http.StatusConflict, "update_in_progress", "invalid_request_error", "An update is already running.")
		return
	}
	s.update.mu.Lock()
	s.update.failure = ""
	s.update.mu.Unlock()
	installed := false
	defer func() {
		if !installed {
			s.update.applying.Store(false)
		}
	}()

	// Closing the browser tab must not leave a download half done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	u, err := s.updater()
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "update_unavailable", "api_error", err.Error())
		return
	}
	rel, err := u.Latest(ctx)
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	if rel.Tag != strings.TrimSpace(req.Tag) {
		writeOpenAIError(w, http.StatusConflict, "release_changed", "invalid_request_error",
			"The latest release is now "+rel.Tag+", not "+req.Tag+". Check again before updating.")
		return
	}
	from := buildinfo.Get().Version
	if cmp, known := update.CompareVersions(from, rel.Tag); known && cmp >= 0 {
		writeOpenAIError(w, http.StatusConflict, "already_latest", "invalid_request_error", "This is already "+from+".")
		return
	}
	staged, err := u.Stage(ctx, rel, s.update.exe)
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	preflight := s.update.preflight
	if preflight == nil {
		preflight = s.checkStagedConfig
	}
	if err := preflight(ctx, staged); err != nil {
		_ = os.Remove(staged)
		log.Printf("[quick2api] update: %s refuses the current configuration, nothing installed: %v", rel.Tag, err)
		writeOpenAIError(w, http.StatusUnprocessableEntity, "config_rejected", "invalid_request_error",
			rel.Tag+" refuses the current configuration, so nothing was installed and "+from+" keeps running: "+err.Error())
		return
	}
	if err := update.Install(s.update.exe, staged); err != nil {
		_ = os.Remove(staged)
		writeOpenAIError(w, http.StatusInternalServerError, "install_failed", "api_error", err.Error())
		return
	}
	if s.update.requestUpgrade != nil {
		// The file stays installed when the handoff fails: the running version
		// keeps serving and the console may retry.
		if err := s.update.requestUpgrade(); err != nil {
			log.Printf("[quick2api] update: installed %s over %s, but the handoff failed: %v", rel.Tag, from, err)
			writeOpenAIError(w, http.StatusInternalServerError, "handoff_failed", "api_error", err.Error())
			return
		}
		installed = true
		log.Printf("[quick2api] update: installed %s over %s; handing over to the new version", rel.Tag, from)
		writeJSON(w, http.StatusOK, map[string]any{"status": "restarting", "from": from, "to": rel.Tag})
		return
	}
	installed = true
	log.Printf("[quick2api] update: installed %s over %s; restarting once requests in flight finish", rel.Tag, from)
	writeJSON(w, http.StatusOK, map[string]any{"status": "restarting", "from": from, "to": rel.Tag})
	go s.restartAfterDrain()
}

// restartAfterDrain turns new API requests away, waits for those in flight and
// then asks the program to restart.
func (s *Server) restartAfterDrain() {
	s.update.draining.Store(true)
	wait := s.update.drain
	if wait <= 0 {
		wait = updateDrain
	}
	deadline := time.Now().Add(wait)
	for s.update.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n := s.update.inflight.Load(); n > 0 {
		log.Printf("[quick2api] update: restarting with %d request(s) still running after %s", n, wait)
	}
	s.update.restartOnce.Do(func() { close(s.update.restart) })
}
