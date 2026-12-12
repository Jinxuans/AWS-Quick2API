package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/buildinfo"
	"quick2api/internal/config"
	"quick2api/internal/netproxy"
	"quick2api/internal/quick"
	"quick2api/internal/telemetry"
)

// The doctor report is meant to be pasted into an issue or chat, so it never
// holds token values, client secrets, API keys, passwords, emails or display
// names; upstream error text is scrubbed and truncated.

var (
	jwtShapeRe = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]*`)
	emailRe    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

const doctorErrorLimit = 300

// RunDoctor prints a redacted JSON support report to stdout.
func RunDoctor(args []string) error {
	return runDoctor(args, os.Stdout)
}

func runDoctor(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "config.yaml path (default: config.yaml in the working directory when present)")
	online := fs.Bool("online", false, "also send one read-only profile/usage request per enabled account; tokens are never refreshed and nothing is written")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := *cfgPath
	if path == "" {
		if _, err := os.Stat("config.yaml"); err == nil {
			path = "config.yaml"
		}
	}
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	report := buildDoctorReport(cfg, path, *online, time.Now())
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(report)
}

func buildDoctorReport(cfg config.Config, cfgPath string, online bool, now time.Time) map[string]any {
	report := map[string]any{
		"generated_at": now.UTC().Format(time.RFC3339),
		"runtime":      runtimeSummary(),
		"config":       configSummary(cfg, cfgPath),
	}
	accountsDir := map[string]any{"path": cfg.AccountsDir}
	report["accounts_dir"] = accountsDir
	// NewStore only reads the files, but it creates a missing directory:
	// doctor writes nothing, so it checks first.
	if _, err := os.Stat(cfg.AccountsDir); err != nil {
		accountsDir["error"] = scrubText(err.Error(), nil)
		return report
	}
	store, err := auth.NewStore(cfg.AccountsDir, cfg.RefreshLead(), cfg.ProxyURL)
	if err != nil {
		accountsDir["error"] = scrubText(err.Error(), nil)
		return report
	}
	snapshot := store.AccountsSnapshot()
	accountsDir["accounts"] = len(snapshot)

	var manager *quick.Manager
	if online {
		manager, err = quick.NewManager(store, cfg.DefaultSurface, false, cfg.ProxyURL, false)
		if err != nil {
			report["online_error"] = scrubText(err.Error(), nil)
		} else {
			defer manager.Close()
		}
	}
	accounts := make([]map[string]any, 0, len(snapshot))
	for _, acct := range snapshot {
		entry := accountSummary(acct, cfg.ProxyURL, now)
		if manager != nil && !acct.Disabled {
			entry["online"] = probeAccount(manager, acct, now)
		}
		accounts = append(accounts, entry)
	}
	report["accounts"] = accounts
	return report
}

func runtimeSummary() map[string]any {
	info := buildinfo.Get()
	out := map[string]any{"go": info.Go, "os": info.OS, "arch": info.Arch, "version": info.Version}
	if info.Commit != "" {
		out["revision"] = info.Commit
		out["modified"] = info.Modified
	}
	return out
}

func configSummary(cfg config.Config, cfgPath string) map[string]any {
	source := cfgPath
	if source == "" {
		source = "(defaults and environment)"
	}
	keyFile := map[string]any{"path": cfg.APIKeyFile}
	if _, err := os.Stat(cfg.APIKeyFile); err == nil {
		keyFile["exists"] = true
	} else {
		keyFile["exists"] = false
	}
	adminPassword := "generated at server start"
	if strings.TrimSpace(cfg.AdminPassword) != "" {
		adminPassword = "configured"
	}
	return map[string]any{
		"source":                         source,
		"listen_addrs":                   cfg.ListenAddrs,
		"api_keys":                       len(cfg.APIKeys),
		"admin_api_keys":                 len(cfg.AdminAPIKeys),
		"api_key_file":                   keyFile,
		"admin_password":                 adminPassword,
		"proxy":                          proxySummary(cfg.ProxyURL),
		"default_surface":                cfg.DefaultSurface,
		"user_locale":                    cfg.UserLocale,
		"user_timezone":                  cfg.UserTimezone,
		"max_concurrent_turns":           cfg.MaxConcurrentTurn,
		"max_connections_per_account":    cfg.MaxConnectionsPerAccount,
		"max_sessions_per_account":       cfg.MaxSessionsPerAccount,
		"session_ttl_sec":                cfg.SessionTTLSec,
		"dormant_ttl_sec":                cfg.DormantTTLSec,
		"warm_spare_sec":                 cfg.WarmSpareSec,
		"warm_spare_max":                 cfg.WarmSpareMax,
		"prompt_affinity_sec":            cfg.PromptAffinitySec,
		"device_pool":                    cfg.DevicePool,
		"pending_tool_retire_sec":        cfg.PendingToolRetireSec,
		"staging_mode":                   cfg.StagingMode,
		"experiment_percent":             cfg.ExperimentPercent,
		"enforce_max_tokens":             cfg.EnforceMaxTokens,
		"reply_cache_sec":                cfg.ReplyCacheSec,
		"queue_wait_sec":                 cfg.QueueWaitSec,
		"quota_stop_percent":             cfg.QuotaStopPercent,
		"quota_refresh_sec":              cfg.QuotaRefreshSec,
		"preload_demote_sec":             cfg.PreloadDemoteSec,
		"outpost_cleanup_sec":            cfg.OutpostCleanupSec,
		"outpost_cleanup_dry_run":        cfg.OutpostCleanupDryRun,
		"outpost_cleanup_parallel":       cfg.OutpostCleanupParallel,
		"isolation_sweep_sec":            cfg.IsolationSweepSec,
		"client_version":                 cfg.ClientVersion,
		"request_timeout_sec":            cfg.RequestTimeoutSec,
		"max_effort_request_timeout_sec": cfg.MaxEffortRequestTimeoutSec,
		"stream_idle_timeout_sec":        cfg.StreamIdleTimeoutSec,
		"request_log":                    cfg.RequestLogEnabled(),
		"request_log_content":            cfg.ContentLogMode(),
		"debug":                          cfg.Debug,
	}
}

func accountSummary(acct auth.Account, globalProxy string, now time.Time) map[string]any {
	entry := map[string]any{
		"id":             maskEmails(acct.ID),
		"disabled":       acct.Disabled,
		"tenant":         endpointSummary(acct.TenantURL),
		"region":         acct.Region,
		"identity_known": acct.Email != "" || acct.DisplayName != "",
		"access_token":   secretState(acct.AccessToken, acct.AccessTokenExpiry, now),
		"refresh_token":  secretState(acct.RefreshToken, acct.RefreshTokenExpiry, now),
		"client":         secretState(acct.ClientSecret, acct.ClientSecretExpiresAt, now),
	}
	if acct.IssuerURL != "" {
		entry["issuer"] = endpointSummary(acct.IssuerURL)
	}
	switch {
	case strings.TrimSpace(acct.ProxyURL) != "":
		entry["proxy"] = proxySummary(acct.ProxyURL)
	case strings.TrimSpace(globalProxy) != "":
		entry["proxy"] = "global"
	default:
		entry["proxy"] = "none"
	}
	return entry
}

// secretState reports whether a credential is present and when it expires,
// never its value.
func secretState(value string, expiry float64, now time.Time) map[string]any {
	out := map[string]any{"present": strings.TrimSpace(value) != ""}
	if expiry > 0 {
		out["expires_in_sec"] = int64(expiry) - now.Unix()
	}
	return out
}

// endpointSummary keeps the scheme and host shape; the tenant- or
// organisation-specific first host label and the path are shortened.
func endpointSummary(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "(invalid)"
	}
	host := u.Hostname()
	if first, rest, ok := strings.Cut(host, "."); ok && strings.Count(rest, ".") >= 2 {
		host = shorten(first) + "." + rest
	}
	out := u.Scheme + "://" + host
	if port := u.Port(); port != "" {
		out += ":" + port
	}
	if path := strings.Trim(u.Path, "/"); path != "" {
		out += "/" + shorten(path)
	}
	return out
}

func shorten(value string) string {
	if len(value) <= 4 {
		return "…"
	}
	return value[:4] + "…"
}

func proxySummary(raw string) string {
	raw = strings.TrimSpace(raw)
	switch {
	case raw == "":
		return "none"
	case strings.EqualFold(raw, "direct"):
		return "direct"
	}
	return netproxy.Redact(raw)
}

// probeAccount sends one read-only profile/usage request with the stored
// access token. An expired token is reported instead of refreshed, so the
// accounts file is never rewritten.
func probeAccount(manager *quick.Manager, acct auth.Account, now time.Time) map[string]any {
	secrets := []string{acct.AccessToken, acct.RefreshToken, acct.ClientSecret, acct.ClientID, acct.Email, acct.DisplayName}
	if acct.AccessToken == "" {
		return map[string]any{"status": "skipped", "reason": "no access token"}
	}
	if acct.AccessTokenExpiry > 0 && int64(acct.AccessTokenExpiry) <= now.Unix() {
		return map[string]any{"status": "skipped", "reason": "access token expired; doctor does not refresh tokens (start the server or sign in again)"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	started := time.Now()
	raw, err := manager.FetchUsage(ctx, acct)
	result := map[string]any{"latency_ms": time.Since(started).Milliseconds()}
	if err != nil {
		var authErr *quick.AuthError
		if errors.As(err, &authErr) {
			result["status"] = "auth_rejected"
			result["http_status"] = authErr.Status
		} else {
			result["status"] = "error"
		}
		result["error"] = scrubText(err.Error(), secrets)
		return result
	}
	result["status"] = "ok"
	if q := quick.ParseQuota(raw); q != nil {
		result["quota"] = map[string]any{
			"monthly_percent":   q.MonthlyPercent,
			"session_percent":   q.SessionPercent,
			"subscription_type": q.SubscriptionType,
			"trial_status":      q.TrialStatus,
		}
	}
	return result
}

// scrubText removes known secret values plus anything shaped like a bearer
// token, AWS token, JWT, proxy credential or email address.
func scrubText(text string, secrets []string) string {
	for _, secret := range secrets {
		if len(secret) >= 4 {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	text = telemetry.SanitizeLogLine(text)
	text = jwtShapeRe.ReplaceAllString(text, "[jwt]")
	text = maskEmails(text)
	if len(text) > doctorErrorLimit {
		cut := doctorErrorLimit
		for cut > 0 && text[cut]&0xC0 == 0x80 {
			cut--
		}
		text = text[:cut] + fmt.Sprintf("… (%d bytes)", len(text))
	}
	return text
}

func maskEmails(text string) string {
	return emailRe.ReplaceAllString(text, "[email]")
}
