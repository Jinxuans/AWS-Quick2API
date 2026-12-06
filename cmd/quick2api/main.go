package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/cli"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
	"quick2api/internal/server"
	"quick2api/internal/telemetry"
	"quick2api/internal/update"
)

// defaultConfigPath is read from the working directory when -config is omitted;
// a missing default file means "defaults + environment", an explicit missing path is an error.
const defaultConfigPath = "config.yaml"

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
		}
	}

	configPath := flag.String("config", defaultConfigPath, "Path to YAML config file")
	showVersion := flag.Bool("version", false, "Print the version and exit")
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = out.Write([]byte("Usage:\n  quick2api [-config path]\n  quick2api -version\n  quick2api login [flags]\n  quick2api import-desktop [flags]\n  quick2api doctor [-config path] [-online]\n\nServer flags:\n"))
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.Get())
		return
	}
	logBuf := telemetry.NewLogBuffer(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))
	log.Printf("[quick2api] %s", buildinfo.Get())

	path := *configPath
	if !flagSet("config") {
		if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
			path = ""
		}
	}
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
	if len(cfg.AdminAPIKeys) > 0 {
		log.Printf("[quick2api] /admin auth: console session or %d admin API key(s)", len(cfg.AdminAPIKeys))
	} else {
		log.Printf("[quick2api] /admin auth: console session only (admin_api_keys not set)")
	}
	store, err := auth.NewStore(cfg.AccountsDir, cfg.RefreshLead(), cfg.ProxyURL)
	if err != nil {
		log.Fatalf("[quick2api] init account store: %v", err)
	}
	store.SetQuotaStopPercent(cfg.QuotaStopPercent)
	store.SetPreloadHalfLife(cfg.PreloadDemoteHalfLife())
	log.Printf("[quick2api] loaded %d enabled account(s) from %s", store.AccountCount(), cfg.AccountsDir)

	manager, err := quick.NewManager(store, cfg.DefaultSurface, cfg.ShouldDeleteSession(), cfg.ProxyURL, cfg.Debug)
	if err != nil {
		log.Fatalf("[quick2api] init quick manager: %v", err)
	}
	manager.SetStreamIdleTimeout(cfg.StreamIdleTimeout())
	manager.SetSessionTTL(cfg.SessionTTL())
	manager.SetMaxSessionsPerAccount(cfg.MaxSessionsPerAccount)
	manager.SetMaxConnectionsPerAccount(cfg.MaxConnectionsPerAccount)
	manager.SetWarmSpare(cfg.WarmSpare())
	manager.SetWarmSpareMax(cfg.WarmSpareMax)
	manager.SetDormantTTL(cfg.DormantTTL())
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
	manager.StartQuotaRefresher(bgCtx, cfg.QuotaRefreshInterval())
	manager.SetOutpostCleanupWorkers(cfg.OutpostCleanupWorkers())
	manager.StartOutpostJanitor(bgCtx, cfg.OutpostCleanupInterval(), cfg.OutpostCleanupDryRun)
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
	handler.SetLogBuffer(logBuf)
	handler.SetConfigFile(path)
	// Read before any update renames the file: afterwards the operating system
	// reports the new name for the old file.
	if exe, err := update.ExecutablePath(); err != nil {
		log.Printf("[quick2api] update: cannot find the program's own file, so one-click update is unavailable: %v", err)
	} else {
		handler.SetExecutable(exe)
	}
	handler.StartCloudSkillsSweeper(bgCtx)
	usagePath := cfg.UsageStatePath()
	if restored, err := handler.EnableUsageState(usagePath); err != nil {
		log.Printf("[quick2api] WARNING: usage statistics start empty: %v", err)
	} else {
		log.Printf("[quick2api] usage state: %s (restored: %t)", usagePath, restored)
	}
	handler.StartUsageSaver(bgCtx, time.Minute)
	keyPolicies, err := apikeys.Open(cfg.APIKeyPolicyFile)
	if err != nil {
		log.Fatalf("[quick2api] %v", err)
	}
	handler.SetKeyPolicies(bgCtx, keyPolicies, 10*time.Second)
	var requestLog *convlog.Logger
	if cfg.RequestLogEnabled() {
		// Content retention applies even with content logging off, so text
		// left by an earlier "errors"/"all" run still expires.
		opened, err := convlog.Open(cfg.RequestLogDir, cfg.LogRetention(), convlog.WithContentRetention(cfg.ContentRetention()))
		if err != nil {
			log.Fatalf("[quick2api] open request log %s: %v", cfg.RequestLogDir, err)
		}
		requestLog = opened
		defer requestLog.Close()
		handler.SetConversationLog(requestLog)
		log.Printf("[quick2api] request log: %s (retention %d days)", cfg.RequestLogDir, cfg.LogRetentionDays)
		if warning := cfg.ContentWarning(); warning != "" {
			log.Printf("[quick2api] WARNING: %s", warning)
		}
	}
	httpServers := make([]*http.Server, 0, len(cfg.ListenAddrs))
	watchReloadSignal(bgCtx, handler.ReloadAccounts)
	var wg sync.WaitGroup

	for _, addr := range cfg.ListenAddrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatalf("[quick2api] listen %s failed: %v", addr, err)
		}
		srv := &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		httpServers = append(httpServers, srv)
		log.Printf("[quick2api] listening on http://%s (admin console: http://%s/admin/)", addr, addr)
		wg.Add(1)
		go func(a string, l net.Listener, s *http.Server) {
			defer wg.Done()
			if err := s.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("[quick2api] server on %s stopped with error: %v", a, err)
			}
		}(addr, ln, srv)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	restart := false
	select {
	case sig := <-sigCh:
		log.Printf("[quick2api] received signal %s, shutting down...", sig)
	case <-handler.RestartRequested():
		restart = true
		log.Printf("[quick2api] update installed; shutting down to start the new version...")
	}
	// Save first: draining requests can outlast the time Windows gives a
	// closing console window.
	manager.SaveSessionState()
	flushRuntimeState(store, handler)
	bgCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	for _, srv := range httpServers {
		_ = srv.Shutdown(shutdownCtx)
	}
	// After the servers drained, so the last requests' usage is kept.
	if err := handler.FlushKeyPolicies(); err != nil {
		log.Printf("[quick2api] WARNING: %v", err)
	}
	// Again after the servers drained: the last requests changed state too.
	flushRuntimeState(store, handler)
	manager.Close()
	wg.Wait()
	log.Printf("[quick2api] shutdown complete")
	if restart {
		// Starting the new program replaces this process, which skips deferred
		// calls: close what they would.
		requestLog.Close()
		restartProgram(handler.Executable())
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
