package netguard

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// maxRedirects bounds redirect chains for user-supplied URLs.
const maxRedirects = 3

// nonPublicPrefixes are ranges that IsGlobalUnicast/IsPrivate still admit but that never
// lead to a public host.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"; 0.x often reaches the local host
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT shared space
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved
	netip.MustParsePrefix("::/96"),          // deprecated IPv4-compatible IPv6
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
}

// nat64Prefix embeds an IPv4 address that a NAT64 gateway will dial on our behalf, so the
// embedded address is what has to be public.
var nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")

// PublicHTTPClient returns a client for fetching user-supplied http(s) URLs. Its dialer
// refuses every address that is not public unicast; the check runs on the resolved address
// at connect time, so a name that re-resolves to an internal address (DNS rebinding) is
// still refused. It never uses a proxy: through a proxy the dialed address would be the
// proxy's and the check would be meaningless. Redirects get the same dial check.
func PublicHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: dialControl}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        8,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: checkRedirect,
	}
}

// checkRedirect limits chains and schemes; http.Transport itself only speaks http/https,
// so the initial request needs no separate scheme check.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to unsupported scheme %q", req.URL.Scheme)
	}
	return nil
}

func dialControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("refusing to connect to %s: %w", address, err)
	}
	if !isPublicAddr(ap.Addr()) {
		return fmt.Errorf("refusing to connect to %s: not a public address", ap.Addr())
	}
	return nil
}

func isPublicAddr(a netip.Addr) bool {
	a = a.WithZone("").Unmap()
	if nat64Prefix.Contains(a) {
		b := a.As16()
		a = netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(a) {
			return false
		}
	}
	return true
}
