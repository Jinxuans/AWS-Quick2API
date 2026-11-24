// Package netguard restricts where the gateway sends credentials and where it fetches
// user-supplied URLs: account endpoints must be official Amazon Quick / AWS Identity Center
// hosts, and remote image downloads may only reach public unicast addresses.
package netguard

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// tenantHostSuffixes are the DNS zones that serve Amazon Quick DataPlane cells.
var tenantHostSuffixes = []string{
	".plato.ai.aws.dev",
	".quicksuite.aws.dev",
	".quick.aws.dev",
	".quick.aws.com",
}

// regionRe bounds region to AWS region names; it is interpolated into
// https://oidc.<region>.amazonaws.com, so anything looser could redirect the token exchange.
var regionRe = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-\d+$`)

// TenantURL validates raw as an Amazon Quick tenant origin and returns it canonicalized
// as https://<lowercase host> (no port, no trailing slash).
func TenantURL(raw string) (string, error) {
	u, host, err := parseHTTPS("tenant_url", raw)
	if err != nil {
		return "", err
	}
	if u.Path != "" && u.Path != "/" {
		return "", fmt.Errorf("tenant_url must be a bare origin without a path, got %q", u.Path)
	}
	if !isTenantHost(host) {
		return "", fmt.Errorf("tenant_url host %q is not an Amazon Quick endpoint", host)
	}
	return "https://" + host, nil
}

// IssuerURL validates raw as an AWS Identity Center issuer and returns it canonicalized
// (lowercase host, no port, no trailing slash; the instance path is kept).
func IssuerURL(raw string) (string, error) {
	u, host, err := parseHTTPS("issuer_url", raw)
	if err != nil {
		return "", err
	}
	if !isIssuerHost(host) {
		return "", fmt.Errorf("issuer_url host %q is not an AWS Identity Center endpoint", host)
	}
	return "https://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// Region reports whether r is a well-formed AWS region name.
func Region(r string) error {
	if !regionRe.MatchString(r) {
		return fmt.Errorf("region %q is not an AWS region name", r)
	}
	return nil
}

func isTenantHost(host string) bool {
	if host == "quick.aws.com" {
		return true
	}
	for _, s := range tenantHostSuffixes {
		if strings.HasSuffix(host, s) {
			return true
		}
	}
	return false
}

func isIssuerHost(host string) bool {
	if host == "identitycenter.amazonaws.com" || strings.HasSuffix(host, ".awsapps.com") {
		return true
	}
	region, ok := strings.CutPrefix(host, "oidc.")
	if !ok {
		return false
	}
	region, ok = strings.CutSuffix(region, ".amazonaws.com")
	return ok && regionRe.MatchString(region)
}

// parseHTTPS parses raw as an absolute https URL carrying nothing but a host and path,
// and returns the lowercased host. Host matching relies on the host being plain DNS
// labels, so IP literals, empty labels and stray characters are rejected here.
func parseHTTPS(field, raw string) (*url.URL, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, "", fmt.Errorf("%s is empty", field)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, "", fmt.Errorf("%s must not contain whitespace or control characters", field)
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, "", fmt.Errorf("%s is not a valid URL: %w", field, err)
	}
	if u.Scheme != "https" {
		return nil, "", fmt.Errorf("%s must use https://", field)
	}
	if u.Opaque != "" || u.Host == "" {
		return nil, "", fmt.Errorf("%s must be an absolute https:// URL", field)
	}
	if u.User != nil {
		return nil, "", fmt.Errorf("%s must not contain credentials", field)
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(s, "#") {
		return nil, "", fmt.Errorf("%s must not contain a query or fragment", field)
	}
	if p := u.Port(); p != "" && p != "443" {
		return nil, "", fmt.Errorf("%s must not specify a port", field)
	}
	host := strings.ToLower(u.Hostname())
	if !isDNSName(host) {
		return nil, "", fmt.Errorf("%s host %q is not a valid DNS name", field, host)
	}
	return u, host, nil
}

func isDNSName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}
