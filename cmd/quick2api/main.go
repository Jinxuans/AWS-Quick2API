package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"quick2api/internal/instancelock"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/cli"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
	"quick2api/internal/reqhistory"
	"quick2api/internal/seamless"
	"quick2api/internal/server"
	"quick2api/internal/telemetry"
	"quick2api/internal/tokens"
	"quick2api/internal/update"
)

// defaultConfigPath is read from the working directory when -config is omitted;
// a missing default file means "defaults + environment", an explicit missing path is an error.
const defaultConfigPath = "config.yaml"

// exitProcess ends the process; a test replaces it to observe the second
// signal without ending the test binary.
var exitProcess = os.Exit

// watchSecondSignal exits at once when another signal arrives during the
// drain: the operator is asking not to wait for the grace.
func watchSecondSignal(sigCh <-chan os.Signal) {
	go func() {
		<-sigCh
		log.Printf("[quick2api] second signal, exiting immediately")
		exitProcess(1)
	}()
}

// configFile is the config file a start reads: the -config value, or none when
// the default file is simply absent (defaults and environment then apply).
// An explicitly named file that is missing stays an error for Load to report.
func configFile(path string, explicit bool) string {
	if !explicit {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return ""
		}
	}
	return path
}

// checkStartConfig does what a start does before it touches any data: load the
// configuration and build the TLS settings. An update runs the downloaded
// program with -check-config against the live configuration, so a version that
// would refuse to start is found while the running one still serves.
func checkStartConfig(path string, explicit bool) error {
	cfg, err := config.Load(configFile(path, explicit))
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if _, err := cfg.TLSConfig(); err != nil {
		return fmt.Errorf("TLS: %w", err)
	}
	return nil
}

func flagSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "login":
			if err := cli.RunLogin(os.Args[2:]); err != nil {
				log.Fatalf("[quick2api] login: %v", err)
			}
			return
		case "import-desktop":
			if err := cli.RunImportDesktop(os.Args[2:]); err != nil {
				log.Fatalf("[quick2api] import-desktop: %v", err)
			}
			return
		case "doctor":
			if err := cli.RunDoctor(os.Args[2:]); err != nil {
				log.Fatalf("[quick2api] doctor: %v", err)
			}
			return
		case "smoke":
			if err := cli.RunSmoke(os.Args[2:]); err != nil {
				log.Fatalf("[quick2api] smoke: %v", err)
			}
			return
		case "calibrate":
			if err := cli.RunCalibrate(os.Args[2:]); err != nil {
				log.Fatalf("[quick2api] calibrate: %v", err)
			}
			return
		}
	}

	configPath := flag.String("config", defaultConfigPath, "Path to YAML config file")
	showVersion := flag.Bool("version", false, "Print the version and exit")
	checkOnly := flag.Bool("check-config", false, "Load the configuration as a start would, print the first problem and exit (status 1 when this version would refuse it)")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = out.Write([]byte("Usage:\n  quick2api [-config path]\n  quick2api -version\n  quick2api -check-config [-config path]\n  quick2api login [flags]\n  quick2api import-desktop [flags]\n  quick2api doctor [-config path] [-online]\n  quick2api smoke -base url -key key [-model quick-fast]\n  quick2api calibrate -key key [-base url] [-config path] [-samples paths]\n\nServer flags:\n"))
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.Get())
		return
	}
	if *checkOnly {
		if err := checkStartConfig(*configPath, flagSet("config")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("config ok")
		return
	}
	logBuf := telemetry.NewLogBuffer(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))
	log.Printf("[quick2api] %s", buildinfo.Get())

	path := configFile(*configPath, flagSet("config"))
	cfg, err := config.Load(path)
	if err != nil {
		log.Fatalf("[quick2api] load config: %v", err)
	}
	if path == "" {
		log.Printf("[quick2api] no %s in working directory; using defaults and environment", defaultConfigPath)
	} else {
		log.Printf("[quick2api] config: %s", path)
	}
	log.Printf("[quick2api] data dir: %s", cfg.DataDir)
	// Under seamless_update the process that was started is the master: it
	// holds the listeners and starts the workers, which are this program run
	// again (seamless.Inherited). It never takes the data directory.
	worker, isWorker := seamless.Inherited()
	if cfg.SeamlessUpdate && !isWorker {
		if !seamless.Supported() {
			log.Printf("[quick2api] seamless_update is not supported on %s; an update restarts the process", runtime.GOOS)
		} else {
			exe, err := update.ExecutablePath()
			if err != nil {
				log.Fatalf("[quick2api] seamless_update: cannot find the program's own file: %v", err)
			}
			os.Exit(seamless.RunMaster(seamless.MasterConfig{Exe: exe, Args: os.Args, ListenAddrs: cfg.ListenAddrs, Logf: log.Printf}))
		}
	}
	tlsConfig, err := cfg.TLSConfig()
	if err != nil {
		log.Fatalf("[quick2api] TLS: %v", err)
	}
	// A worker proves it can serve before it asks the old one to let go of the
	// data directory: a start that would fail here must fail while the old
	// worker still serves.
	var inherited map[string]net.Listener
	var carried []seamless.Tail
	if isWorker {
		inherited = make(map[string]net.Listener, len(cfg.ListenAddrs))
		for _, addr := range cfg.ListenAddrs {
			ln, ok := worker.Listener(addr)
			if !ok {
				log.Fatalf("[quick2api] listen %s: the master does not hold this address; changes to listen_addrs need a full restart (stop the master process and start it again)", addr)
			}
			inherited[addr] = ln
		}
		if err := worker.Ready(); err != nil {
			log.Fatalf("[quick2api] seamless: %v", err)
		}
		if carried, err = worker.WaitTake(context.Background()); err != nil {
			log.Fatalf("[quick2api] seamless: %v", err)
		}
	}
	// One process per data directory: a second would run the same accounts.
	dirLock, err := instancelock.Acquire(cfg.DataDir, dirLockWait)
	if err != nil {
		log.Fatalf("[quick2api] %v", err)
	}
	defer dirLock.Release()
	if len(cfg.Retired) > 0 {
		log.Printf("[quick2api] WARNING: %d retired setting(s) have no effect any more and can be removed (docs/configuration.md「固定行为」): %s",
			len(cfg.Retired), strings.Join(cfg.Retired, ", "))
	}
	adminPass, generatedPass := cfg.EnsureAdminPassword()
	if generatedPass {
		// Print generated password only to stderr (never into the in-memory /admin/logs buffer).
		_, _ = fmt.Fprintf(os.Stderr, "[quick2api] WARNING: admin password not set (QUICK2API_ADMIN_PASSWORD or admin_password); generated random admin password -> username=%s password=%s\n",
			config.AdminUsername, adminPass)
		log.Printf("[quick2api] admin console auth enabled (username=%s, password=auto-generated; check stderr)", config.AdminUsername)
	} else {
		log.Printf("[quick2api] admin console auth enabled (username=%s, password=configured)", config.AdminUsername)
	}
	apiKey, generatedKey, err := cfg.EnsureAPIKey()
	if err != nil {
		log.Fatalf("[quick2api] api key: %v", err)
	}
	switch {
	case generatedKey:
		// Like the admin password: the key goes to stderr only, never into the /admin/logs buffer.
		_, _ = fmt.Fprintf(os.Stderr, "[quick2api] WARNING: api_keys not set (QUICK2API_API_KEYS or api_keys); generated API key -> %s\n", apiKey)
		log.Printf("[quick2api] /v1 auth: generated API key saved to %s (check stderr)", cfg.APIKeyFile)
	case apiKey != "":
		log.Printf("[quick2api] /v1 auth: API key from %s", cfg.APIKeyFile)
	default:
		log.Printf("[quick2api] /v1 auth: %d configured API key(s)", len(cfg.APIKeys))
	}
	for _, list := range []struct {
		name string
		keys []string
	}{{"api_keys", cfg.APIKeys}, {"admin_api_keys", cfg.AdminAPIKeys}} {
		for i, k := range list.keys {
			if len(k) < config.MinKeyLength {
				log.Printf("[quick2api] WARNING: %s[%d] is only %d characters; anyone who can reach the port can guess it. Use a long random key (e.g. openssl rand -hex 24)", list.name, i, len(k))
			}
		}
	}
	if len(cfg.AdminAPIKeys) > 0 {
		log.Printf("[quick2api] /admin auth: console session or %d admin API key(s)", len(cfg.AdminAPIKeys))
	} else {
		log.Printf("[quick2api] /admin auth: console session only (admin_api_keys not set)")
	}
	store, err := auth.NewStore(cfg.AccountsDir, auth.RefreshLead, cfg.ProxyURL)
	if err != nil {
		log.Fatalf("[quick2api] init account store: %v", err)
	}
	store.SetPreloadHalfLife(preloadHalfLife)
	log.Printf("[quick2api] loaded %d enabled account(s) from %s", store.AccountCount(), cfg.AccountsDir)

	manager, err := quick.NewManager(store, cfg.ProxyURL, cfg.Debug)
	if err != nil {
		log.Fatalf("[quick2api] init quick manager: %v", err)
	}
	manager.SetWarmSpare(warmSpareIdle)
	statePath := cfg.SessionStatePath()
	restored, pendingDeletes, err := manager.EnableSessionState(statePath)
	if err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	log.Printf("[quick2api] session state: %s (restored %d dormant sessions, %d pending deletes)", statePath, restored, pendingDeletes)
	defer manager.Close()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	store.StartBackgroundRefresher(bgCtx)
	// Cooldowns, quota readings and failure counts go into the account files.
	store.StartStateFlusher(bgCtx, 30*time.Second)
	manager.StartQuotaRefresher(bgCtx, quotaRefreshEvery)
	manager.SetOutpostCleanupWorkers(outpostCleanupWorkers)
	manager.StartOutpostJanitor(bgCtx, outpostCleanupEvery)
	manager.StartIsolationSweeper(bgCtx, isolationSweepEvery)
	// Best-effort startup backfill: discover email/display_name for any enabled account missing it.
	go func() {
		select {
		case <-bgCtx.Done():
			return
		case <-time.After(1 * time.Second):
		}
		for _, acct := range store.AccountsSnapshot() {
			if acct.Disabled || acct.Email != "" {
				continue
			}
			if bgCtx.Err() != nil {
				return
			}
			pctx, pcancel := context.WithTimeout(bgCtx, 12*time.Second)
			fresh, err := store.EnsureFresh(pctx, acct.ID, false)
			if err == nil {
				_ = manager.FetchIdentity(pctx, fresh)
			}
			pcancel()
		}
	}()

	handler := server.New(cfg, store, manager)
	counter, err := tokens.Load(filepath.Join(cfg.DataDir, tokens.CalibrationFile))
	if err != nil {
		log.Printf("[quick2api] WARNING: token counter: %v; counting with the built-in calibration", err)
		counter = tokens.Builtin()
	}
	handler.SetTokenCounter(counter)
	log.Printf("[quick2api] token counter: %s", counter)
	handler.SetLogBuffer(logBuf)
	handler.SetResponseStoreDebug(cfg.Debug)
	handler.SetConfigFile(path)
	promptOverridesPath := filepath.Join(cfg.DataDir, "prompts.json")
	if err := handler.EnablePromptStore(promptOverridesPath); err != nil {
		log.Fatalf("[quick2api] %v", err)
	}
	log.Printf("[quick2api] prompt overrides: %s", promptOverridesPath)
	// Read before any update renames the file: afterwards the operating system
	// reports the new name for the old file.
	if exe, err := update.ExecutablePath(); err != nil {
		log.Printf("[quick2api] update: cannot find the program's own file, so one-click update is unavailable: %v", err)
	} else {
		handler.SetExecutable(exe)
	}
	handler.StartCloudSkillsSweeper(bgCtx)
	handler.StartAlerts(bgCtx)
	if err := handler.EnableAdminSessionState(filepath.Join(cfg.DataDir, "admin_sessions.json")); err != nil {
		log.Printf("[quick2api] WARNING: console sessions start empty: %v", err)
	} else {
		log.Printf("[quick2api] admin sessions: %s", filepath.Join(cfg.DataDir, "admin_sessions.json"))
	}
	usagePath := cfg.UsageStatePath()
	if restored, err := handler.EnableUsageState(usagePath); err != nil {
		log.Printf("[quick2api] WARNING: usage statistics start empty: %v", err)
	} else {
		log.Printf("[quick2api] usage state: %s (restored: %t)", usagePath, restored)
	}
	promptCachePath := filepath.Join(cfg.DataDir, "prompt_cache.bin")
	if restored, err := handler.EnablePromptCacheState(promptCachePath); err != nil {
		log.Printf("[quick2api] WARNING: the prompt cache starts empty: %v", err)
	} else {
		log.Printf("[quick2api] prompt cache: %s (restored: %t)", promptCachePath, restored)
	}
	handler.StartStateSaver(bgCtx, time.Minute)
	keyPolicies, err := apikeys.Open(cfg.APIKeyPolicyFile)
	if err != nil {
		log.Fatalf("[quick2api] %v", err)
	}
	handler.SetKeyPolicies(bgCtx, keyPolicies, 10*time.Second)
	// Content retention applies even with content logging off, so text left
	// by an earlier "errors"/"all" run still expires.
	requestLog, err := convlog.Open(cfg.RequestLogDir, cfg.LogRetention(),
		convlog.WithContentRetention(cfg.ContentRetention()), convlog.WithLocation(cfg.Location()))
	if err != nil {
		log.Fatalf("[quick2api] open request log %s: %v", cfg.RequestLogDir, err)
	}
	defer requestLog.Close()
	handler.SetConversationLog(requestLog)
	log.Printf("[quick2api] request log: %s (retention %d days)", cfg.RequestLogDir, cfg.LogRetentionDays)
	requestHistory, err := reqhistory.Open(cfg.RequestHistoryDir, cfg.RequestHistoryDays, reqhistory.WithLocation(cfg.Location))
	if err != nil {
		log.Fatalf("[quick2api] open request history %s: %v", cfg.RequestHistoryDir, err)
	}
	defer requestHistory.Close()
	handler.SetRequestHistory(requestHistory)
	log.Printf("[quick2api] request history: %s (retention %d days)", cfg.RequestHistoryDir, requestHistory.RetentionDays())
	// Requests the last process never finished get a closing line in the log
	// and a row in the history. A successor of a seamless update skips this:
	// its predecessor is still running those requests.
	if !isWorker {
		recordInterrupted(requestLog, requestHistory, interruptedWindow)
	}
	if warning := cfg.ContentWarning(); warning != "" {
		log.Printf("[quick2api] WARNING: %s", warning)
	}
	tails := &tailDispatcher{owners: []tailOwner{manager, handler}}
	for _, t := range carried {
		tails.apply(t)
	}
	httpServers := make([]*http.Server, 0, len(cfg.ListenAddrs))
	conns := &connTracker{}
	var listeners []net.Listener
	watchReloadSignal(bgCtx, handler.ReloadAccounts)
	var wg sync.WaitGroup
	scheme := "http"
	if tlsConfig != nil {
		scheme = "https"
		log.Printf("[quick2api] TLS: %s (minimum TLS 1.2)", cfg.TLSCertFile)
	}

	for _, addr := range cfg.ListenAddrs {
		ln := inherited[addr]
		if !isWorker {
			var err error
			if ln, err = net.Listen("tcp", addr); err != nil {
				log.Fatalf("[quick2api] listen %s failed: %v", addr, err)
			}
		}
		srv := &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       120 * time.Second,
			TLSConfig:         tlsConfig,
			ConnState:         conns.track,
		}
		httpServers = append(httpServers, srv)
		listeners = append(listeners, ln)
		log.Printf("[quick2api] listening on %s://%s (admin console: %s://%s/admin/)", scheme, addr, scheme, addr)
		wg.Add(1)
		go func(a string, l net.Listener, s *http.Server, serveTLS bool) {
			defer wg.Done()
			var serveErr error
			if serveTLS {
				serveErr = s.ServeTLS(l, "", "")
			} else {
				serveErr = s.Serve(l)
			}
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
				log.Printf("[quick2api] server on %s stopped with error: %v", a, serveErr)
			}
		}(addr, ln, srv, tlsConfig != nil)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// A nil channel never fires: only a worker is asked to hand off.
	var handoff <-chan struct{}
	if isWorker {
		handler.SetSeamless(worker.RequestUpgrade)
		worker.OnUpgradeFailed(handler.UpdateAborted)
		if err := worker.Serving(); err != nil {
			log.Printf("[quick2api] WARNING: seamless: %v", err)
		}
		handoff = worker.Handoff()
		go adoptSuccessorTails(bgCtx, worker.Tails(), tails, manager)
	}
	restart := false
	select {
	case sig := <-sigCh:
		log.Printf("[quick2api] received signal %s, shutting down...", sig)
		watchSecondSignal(sigCh)
		// Save before the drain: the stop may not live to see its end. A
		// second signal, a Windows console close or a `docker stop` that waits
		// less than the grace ends the process at once, and the session state
		// (dormant sessions and pending deletes), the accounts' runtime state
		// and the usage statistics must already be on disk. What the requests
		// finishing during the drain change is written again after it.
		manager.SaveSessionState()
		flushRuntimeState(store, handler)
		if err := handler.FlushState(); err != nil {
			log.Printf("[quick2api] WARNING: %v", err)
		}
		drainOnSignal(handler, listeners, shutdownGrace)
	case <-handler.RestartRequested():
		restart = true
		log.Printf("[quick2api] update installed; shutting down to start the new version...")
	case <-handoff:
		log.Printf("[quick2api] the new version is ready; handing over...")
		workerHandoff{
			worker: worker, store: store, manager: manager, handler: handler, requestLog: requestLog,
			requestHistory: requestHistory,
			dirLock:        dirLock, servers: httpServers, listeners: listeners, conns: conns, serving: &wg,
			stopBackground: bgCancel, signals: sigCh,
		}.run()
		return
	}
	// The drain is over (the signal path saved once before it): save what the
	// requests that finished changed.
	manager.SaveSessionState()
	flushRuntimeState(store, handler)
	bgCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	for _, srv := range httpServers {
		_ = srv.Shutdown(shutdownCtx)
	}
	// After the servers drained, so the last requests' usage is kept: usage
	// statistics, key policies and console sessions.
	if err := handler.FlushState(); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	// Again after the servers drained: the last requests changed state too.
	manager.SaveSessionState()
	flushRuntimeState(store, handler)
	manager.Close()
	wg.Wait()
	log.Printf("[quick2api] shutdown complete")
	if restart {
		// Starting the new program replaces this process, which skips deferred
		// calls: close what they would. The new program locks the data
		// directory as it starts, while this process may still be ending.
		requestLog.Close()
		requestHistory.Close()
		_ = dirLock.Release()
		restartProgram(handler.Executable())
	}
}

// tailOwner is a subsystem that takes the tails of its own kinds.
type tailOwner interface {
	AdoptTail(kind string, raw json.RawMessage) (handled bool, err error)
}

// tailDispatcher gives each tail from the previous worker to the first owner
// that knows its kind, in the order the tails arrive. It is for one goroutine
// at a time: the tails relayed before the take, then the ones that follow.
type tailDispatcher struct {
	owners  []tailOwner
	unknown map[string]bool
}

func (d *tailDispatcher) apply(t seamless.Tail) {
	for _, owner := range d.owners {
		handled, err := owner.AdoptTail(t.Kind, t.Raw)
		if err != nil {
			log.Printf("[quick2api] WARNING: seamless: tail %s: %v", t.Kind, err)
		}
		if handled {
			return
		}
	}
	// A newer version may send kinds this one does not know: say so once per
	// kind, not once per tail.
	if !d.unknown[t.Kind] {
		if d.unknown == nil {
			d.unknown = map[string]bool{}
		}
		d.unknown[t.Kind] = true
		log.Printf("[quick2api] WARNING: seamless: ignoring tails of unknown kind %q", t.Kind)
	}
}

// adoptSuccessorTails applies what the previous worker still reports while it
// finishes its requests. When it exits, the sockets it held on the accounts
// are gone, so the slots reserved for them are freed.
func adoptSuccessorTails(ctx context.Context, tails <-chan seamless.Tail, d *tailDispatcher, manager *quick.Manager) {
	for {
		select {
		case <-ctx.Done():
			return
		case t, ok := <-tails:
			if !ok {
				manager.ReleaseForeignAll()
				return
			}
			d.apply(t)
		}
	}
}

// The limits of a worker's overlap with its successor.
const (
	// handoffGrace is how long the old worker lets its requests finish before
	// it cancels them.
	handoffGrace = 30 * time.Minute
	// handoffUnwind is how long cancelled requests get to write their error
	// frames before the process exits.
	handoffUnwind = 10 * time.Second
	// handoffConnDrain bounds the wait for the connections the old worker
	// accepted once its requests are done: each closes after its next answer,
	// so only a client that connected and sends nothing holds it this long.
	handoffConnDrain = 10 * time.Second
)

// connTracker counts the HTTP connections not closed yet (http.Server.ConnState).
type connTracker struct{ open atomic.Int64 }

func (c *connTracker) track(_ net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		c.open.Add(1)
	case http.StateClosed, http.StateHijacked:
		c.open.Add(-1)
	}
}

// waitClosed waits until every connection is closed and reports whether that
// happened within limit.
func (c *connTracker) waitClosed(limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for c.open.Load() > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// workerHandoff is the old worker's side of a seamless update: it gives the
// data directory and the state files to the new worker, keeps serving the
// requests it already has, and exits when they are done.
type workerHandoff struct {
	worker         *seamless.Worker
	store          *auth.Store
	manager        *quick.Manager
	handler        *server.Server
	requestLog     *convlog.Logger
	requestHistory *reqhistory.Store
	dirLock        *instancelock.Lock
	servers        []*http.Server
	listeners      []net.Listener
	conns          *connTracker
	serving        *sync.WaitGroup
	stopBackground context.CancelFunc
	signals        <-chan os.Signal
}

func (h workerHandoff) run() {
	// Stop accepting: the new worker takes the connections still queued on
	// the shared sockets. Not http.Server.Shutdown: it drops without an answer
	// every request it reads after it began, which hits each connection this
	// worker accepted just before its listener closed. With keep-alives off,
	// idle connections close now, and every answer from here on ends its
	// connection: a request still reaching this worker is served, and the
	// client's next one goes to the new worker.
	started := time.Now()
	for _, ln := range h.listeners {
		_ = ln.Close()
	}
	for _, srv := range h.servers {
		srv.SetKeepAlivesEnabled(false)
	}
	// Each BeginHandoff and SetReadOnly writes its state files for the last
	// time as it switches, so the new worker, which reads them as it starts,
	// finds everything up to the switch and gets the rest as tails. Nothing
	// the old worker does from here on rewrites them.
	var sendFailed sync.Once
	send := func(kind string, v any) {
		if err := h.worker.Send(kind, v); err != nil {
			sendFailed.Do(func() {
				log.Printf("[quick2api] WARNING: seamless: cannot pass %s to the new version (later failures are not logged): %v", kind, err)
			})
		}
	}
	if err := h.handler.BeginHandoff(send); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	h.stopBackground()
	if _, err := h.store.SetReadOnly(); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	h.manager.BeginHandoff(send)
	if err := h.dirLock.Release(); err != nil {
		log.Printf("[quick2api] WARNING: release data directory: %v", err)
	}
	if err := h.worker.Released(); err != nil {
		log.Printf("[quick2api] WARNING: seamless: %v", err)
	}
	// Between the listener closing and Released nobody accepts: new
	// connections wait in the socket's queue for this long.
	log.Printf("[quick2api] handed over in %s; finishing the requests already running for up to %s",
		time.Since(started).Round(time.Millisecond), handoffGrace)

	deadline := started.Add(handoffGrace)
	cancel := false
	// waitRequests waits for the admitted requests until the grace ends, or a
	// signal asks for this version to be gone now, not after its streams.
	waitRequests := func() {
		done := make(chan bool, 1)
		go func() { done <- h.handler.WaitInflight(time.Until(deadline)) }()
		select {
		case finished := <-done:
			if !finished {
				log.Printf("[quick2api] grace ended; cancelling the remaining requests")
				cancel = true
			}
		case sig := <-h.signals:
			log.Printf("[quick2api] received signal %s during the handover; cancelling the remaining requests", sig)
			watchSecondSignal(h.signals)
			cancel = true
		}
	}
	waitRequests()
	// Then the connections: one accepted just before the listener closed may
	// still be sending its request, which is served like the others. Once a
	// while passes with connections open and no request running, they send
	// nothing.
	for !cancel && !h.conns.waitClosed(handoffConnDrain) {
		if h.handler.WaitInflight(0) {
			log.Printf("[quick2api] %d connections still open after %s with no request; closing them", h.conns.open.Load(), handoffConnDrain)
			break
		}
		waitRequests()
	}
	if cancel {
		h.handler.BeginShutdown()
		h.handler.CancelInflight()
		h.handler.WaitInflight(handoffUnwind)
		if !h.conns.waitClosed(handoffConnDrain) {
			log.Printf("[quick2api] %d connections still open after %s; closing them", h.conns.open.Load(), handoffConnDrain)
		}
	}
	for _, srv := range h.servers {
		_ = srv.Close()
	}
	h.manager.Close()
	h.requestLog.Close()
	h.requestHistory.Close()
	h.serving.Wait()
	if err := h.worker.Close(); err != nil {
		log.Printf("[quick2api] WARNING: seamless: %v", err)
	}
	log.Printf("[quick2api] handover complete")
}

// dirLockWait is how long a start waits for the data directory's previous
// process to exit before it gives up.
const dirLockWait = 15 * time.Second

// The gateway's fixed background timings (docs/configuration.md「固定行为」).
const (
	// warmSpareIdle is how long an unused pre-dialed socket is kept.
	warmSpareIdle = 5 * time.Minute
	// preloadHalfLife is how fast a first turn that missed its client tools
	// stops counting against its account.
	preloadHalfLife = time.Hour
	// quotaRefreshEvery, outpostCleanupEvery and isolationSweepEvery are how
	// often every account's quota is read, its dead device records removed,
	// and its Agent Files and conversation memories cleared.
	quotaRefreshEvery   = 10 * time.Minute
	outpostCleanupEvery = 30 * time.Minute
	isolationSweepEvery = 30 * time.Minute
	// outpostCleanupWorkers is how many accounts the device cleanup works on
	// at once; the device API limits each account on its own.
	outpostCleanupWorkers = 4
	// shutdownGrace is how long a signal lets in-flight requests finish.
	shutdownGrace = time.Minute
)

// signalDrain is what a signal drain does to the API server: turn new requests
// away, wait for the admitted ones, and cancel whatever outlives the grace.
type signalDrain interface {
	BeginShutdown()
	WaitInflight(grace time.Duration) bool
	CancelInflight()
}

// drainOnSignal stops the API from taking new work, closes the listeners and
// waits up to grace for the requests already admitted. Beginning the shutdown
// comes first: requests that still reach this process over a kept-alive
// connection then get the documented 503 server_restarting instead of being
// served and killed when the grace ends.
func drainOnSignal(handler signalDrain, listeners []net.Listener, grace time.Duration) {
	handler.BeginShutdown()
	for _, ln := range listeners {
		_ = ln.Close()
	}
	log.Printf("[quick2api] draining in-flight requests for up to %s", grace)
	if !handler.WaitInflight(grace) {
		log.Printf("[quick2api] grace ended; cancelling the remaining requests")
		handler.CancelInflight()
	}
}

// restartProgram starts the installed program in this process's place. When
// that fails it puts the previous program back and starts that, so a bad
// update leaves the old version running instead of nothing.
func restartProgram(exe string) {
	err := update.Restart(exe, os.Args)
	if err == nil {
		return // Windows: the new process is running; this one ends
	}
	log.Printf("[quick2api] update: starting the new version failed: %v; putting the previous version back", err)
	if rollbackErr := update.Rollback(exe); rollbackErr != nil {
		log.Fatalf("[quick2api] update: %v; nothing is running, start the program by hand", rollbackErr)
	}
	if err := update.Restart(exe, os.Args); err != nil {
		log.Fatalf("[quick2api] update: starting the previous version failed too: %v", err)
	}
}

// flushRuntimeState writes what the gateway keeps only in memory between
// saves: the accounts' cooldowns, quota readings and failure counts, and the
// console's usage statistics.
func flushRuntimeState(store *auth.Store, handler *server.Server) {
	if _, err := store.FlushState(); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	if err := handler.SaveUsageState(); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
}
