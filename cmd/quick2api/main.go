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

	"quick2api/internal/auth"
	"quick2api/internal/cli"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
	"quick2api/internal/server"
	"quick2api/internal/telemetry"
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
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		_, _ = out.Write([]byte("Usage:\n  quick2api [-config path]\n  quick2api login [flags]\n  quick2api import-desktop [flags]\n  quick2api doctor [-config path] [-online]\n\nServer flags:\n"))
		flag.PrintDefaults()
	}
	flag.Parse()
	logBuf := telemetry.NewLogBuffer(1000)
	log.SetOutput(io.MultiWriter(os.Stderr, logBuf))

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
	store, err := auth.NewStore(cfg.AccountsFile, cfg.RefreshLead(), cfg.ProxyURL)
	if err != nil {
		log.Fatalf("[quick2api] init account store: %v", err)
	}
	store.SetQuotaStopPercent(cfg.QuotaStopPercent)
	log.Printf("[quick2api] loaded %d enabled account(s) from %s", store.AccountCount(), cfg.AccountsFile)

	manager, err := quick.NewManager(store, cfg.DefaultSurface, cfg.ShouldDeleteSession(), cfg.ProxyURL, cfg.Debug)
	if err != nil {
		log.Fatalf("[quick2api] init quick manager: %v", err)
	}
	manager.SetStreamIdleTimeout(cfg.StreamIdleTimeout())
	manager.SetSessionTTL(cfg.SessionTTL())
	manager.SetMaxSessionsPerAccount(cfg.MaxSessionsPerAccount)
	manager.SetMaxConnectionsPerAccount(cfg.MaxConnectionsPerAccount)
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
	manager.StartQuotaRefresher(bgCtx, cfg.QuotaRefreshInterval())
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
	handler.StartCloudSkillsSweeper(bgCtx)
	if cfg.RequestLogEnabled() {
		// Content retention applies even with content logging off, so text
		// left by an earlier "errors"/"all" run still expires.
		requestLog, err := convlog.Open(cfg.RequestLogDir, cfg.LogRetention(), convlog.WithContentRetention(cfg.ContentRetention()))
		if err != nil {
			log.Fatalf("[quick2api] open request log %s: %v", cfg.RequestLogDir, err)
		}
		defer requestLog.Close()
		handler.SetConversationLog(requestLog)
		log.Printf("[quick2api] request log: %s (retention %d days)", cfg.RequestLogDir, cfg.LogRetentionDays)
		if mode := cfg.ContentLogMode(); mode != config.ContentOff {
			log.Printf("[quick2api] WARNING: request_log_content=%s: conversation text (prompts, replies, tool arguments and results) of %s is written verbatim, without truncation or redaction, to %s/sessions/*.content.jsonl and kept %s. Only a signed-in admin can read it in the console.",
				mode, contentScope(mode), cfg.RequestLogDir, contentRetentionText(cfg))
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
	sig := <-sigCh
	log.Printf("[quick2api] received signal %s, shutting down...", sig)
	// Save first: draining requests can outlast the time Windows gives a
	// closing console window.
	manager.SaveSessionState()
	bgCancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	for _, srv := range httpServers {
		_ = srv.Shutdown(shutdownCtx)
	}
	manager.Close()
	wg.Wait()
	log.Printf("[quick2api] shutdown complete")
}

func contentScope(mode string) string {
	if mode == config.ContentErrors {
		return "failed requests"
	}
	return "every request"
}

// contentRetentionText is how long content files actually live: their own
// retention, never longer than the session files they sit next to.
func contentRetentionText(cfg config.Config) string {
	days := cfg.RequestLogContentDays
	if days <= 0 || (cfg.LogRetentionDays > 0 && cfg.LogRetentionDays < days) {
		days = cfg.LogRetentionDays
	}
	if days <= 0 {
		return "forever"
	}
	return fmt.Sprintf("%d days after their last write", days)
}
