package config

import (
	"fmt"
	"net/netip"
	"net/textproto"
	"strings"
)

// DefaultClientIPHeader is the forwarding header believed behind a trusted
// proxy when client_ip_header names none.
const DefaultClientIPHeader = "X-Forwarded-For"

// NormalizeClientIPHeader validates client_ip_header and returns its canonical
// form, the spelling net/http stores in a header map. Empty means the default.
func NormalizeClientIPHeader(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return DefaultClientIPHeader, nil
	}
	for i := range len(name) {
		if !headerTokenByte(name[i]) {
			return "", fmt.Errorf("client_ip_header must be one header name (an RFC 7230 token), got %q", raw)
		}
	}
	return textproto.CanonicalMIMEHeaderKey(name), nil
}

// headerTokenByte reports whether c is an RFC 7230 tchar.
func headerTokenByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// parseProxyPrefix accepts an IP or a CIDR and returns the prefix it names.
func ParseProxyPrefix(value string) (netip.Prefix, error) {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return prefix.Masked(), nil
	}
	addr, err := netip.ParseAddr(value)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an IP address or CIDR", value)
	}
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// ProxyPrefixes parses TrustedProxies; entries were validated by Parse.
func (c Config) ProxyPrefixes() []netip.Prefix {
	out := make([]netip.Prefix, 0, len(c.TrustedProxies))
	for _, entry := range c.TrustedProxies {
		if prefix, err := ParseProxyPrefix(entry); err == nil {
			out = append(out, prefix)
		}
	}
	return out
}
