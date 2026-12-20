package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/netguard"
	"quick2api/internal/netproxy"
	"quick2api/internal/oauthlogin"
)

// RunLogin signs an Amazon Quick account in through the browser, the way
// Amazon Quick Desktop does, and stores it in the accounts directory.
func RunLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Optional config.yaml path to resolve data_dir and the global proxy_url")
	accountsDir := fs.String("accounts-dir", "", "Accounts directory, one JSON file per account (overrides config.yaml; default data/accounts)")
	accountID := fs.String("id", "", "ID for a new account (default social-<random> or enterprise-<random>; signing a stored account in again keeps its ID)")
	proxyURL := fs.String("proxy", "", "Optional per-account outbound proxy URL (saved as proxy_url on the account)")
	provider := fs.String("provider", "social", "Account type: social (default) or enterprise (Amazon Quick enterprise SSO)")
	region := fs.String("region", "us-east-1", "AWS region for enterprise SSO sign-in")
	noBrowser := fs.Bool("no-browser", false, "Print the sign-in link instead of opening a browser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	providerVal := strings.ToLower(strings.TrimSpace(*provider))
	if providerVal != "social" && providerVal != "enterprise" {
		return fmt.Errorf("invalid -provider %q: use social or enterprise", *provider)
	}
	enterprise := providerVal == "enterprise"
	regionVal := strings.TrimSpace(*region)
	if enterprise {
		if regionVal == "" {
			regionVal = "us-east-1"
		}
		if err := netguard.Region(regionVal); err != nil {
			return err
		}
	}

	// Without -config, the defaults and environment overrides place it.
	cfg, err := config.Load(strings.TrimSpace(*cfgPath))
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(*accountsDir)
	if dir == "" {
		dir = cfg.AccountsDir
	}
	globalProxy := cfg.ProxyURL
	acctProxy := strings.TrimSpace(*proxyURL)
	if err := netproxy.Validate(acctProxy); err != nil {
		return err
	}
	effProxy := netproxy.Resolve(acctProxy, globalProxy)
	tr, err := netproxy.NewTransport(nil, effProxy)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(*accountID)
	if id == "" {
		if enterprise {
			id = "enterprise-" + randomHex(6)
		} else {
			id = "social-" + randomHex(6)
		}
	}

	var saved string
	flow, err := oauthlogin.Start(oauthlogin.Options{
		HTTPClient: &http.Client{Transport: tr, Timeout: 30 * time.Second},
		Proxy:      effProxy,
		Enterprise: enterprise,
		Region:     regionVal,
		Complete: func(_ context.Context, r oauthlogin.Result) (string, error) {
			added, updated, err := auth.UpsertAccounts(dir, []auth.Account{r.Account(id, acctProxy, time.Now())})
			if err != nil {
				return "", fmt.Errorf("save account: %w", err)
			}
			verb, stored := "Added", ""
			if len(added) > 0 {
				stored = added[0]
			} else if len(updated) > 0 {
				verb, stored = "Updated", updated[0]
			}
			saved = fmt.Sprintf("%s account %s in %s (tenant=%s region=%s proxy=%s)",
				verb, stored, dir, r.TenantURL, r.Region, netproxy.Redact(acctProxy))
			if r.Email != "" {
				return r.Email, nil
			}
			return stored, nil
		},
	})
	if err != nil {
		return err
	}
	defer flow.Close()

	if enterprise {
		fmt.Println("Open this link and sign in with the Amazon Quick enterprise SSO account to add:")
	} else {
		fmt.Println("Open this link and sign in to the Amazon Quick account to add:")
	}
	fmt.Println(flow.URL())
	if !*noBrowser {
		openBrowser(flow.URL())
	}
	if enterprise {
		fmt.Println("\nBrowser on another machine? It stops twice on a localhost address it cannot open:")
		fmt.Println("after the enterprise sign-in and after finishing SSO authorization. Paste each full address here and press Enter.")
	} else {
		fmt.Println("\nBrowser on another machine? It stops twice on a 127.0.0.1 address it cannot open:")
		fmt.Println("after the sign-in and after allowing access. Paste each full address here and press Enter.")
	}
	go pasteLines(flow)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	select {
	case <-flow.Done():
	case <-ctx.Done():
		flow.Close()
		<-flow.Done() // a login already saving finishes first
	}
	if err := flow.Err(); err != nil {
		return err
	}
	fmt.Println(saved)
	fmt.Println("Tip: reload a running quick2api instance without downtime via SIGHUP or POST /admin/reload.")
	return nil
}

// pasteLines feeds each pasted address to the login.
func pasteLines(flow *oauthlogin.Flow) {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		next, err := flow.Paste(line)
		switch {
		case oauthlogin.IsRejected(err):
			fmt.Println("Not accepted:", err)
		case err != nil:
			return // the login failed; RunLogin reports it
		case next != "":
			if flow.Enterprise() {
				fmt.Println("\nContinue the enterprise SSO sign-in by opening this link, then paste the address it ends on:")
			} else {
				fmt.Println("\nSigned in. Open this link and allow access, then paste the address it ends on:")
			}
			fmt.Println(next)
		}
	}
}

func openBrowser(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	case "darwin":
		cmd = exec.Command("open", targetURL)
	default:
		cmd = exec.Command("xdg-open", targetURL)
	}
	_ = cmd.Start()
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
