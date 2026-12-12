package server

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"quick2api/internal/config"
)

// trustedNets parses trusted_proxies, cached by the list's contents so a
// config reload is picked up without parsing it for every request.
func (s *Server) trustedNets() []netip.Prefix {
	list := s.conf().TrustedProxies
	key := strings.Join(list, ",")
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	if key == s.proxyKey {
		return s.proxyNets
	}
	nets := make([]netip.Prefix, 0, len(list))
	for _, entry := range list {
		if prefix, err := config.ParseProxyPrefix(entry); err == nil {
			nets = append(nets, prefix)
		}
	}
	s.proxyKey = key
	s.proxyNets = nets
	return nets
}

// remoteAddrIP is the immediate peer's address, IPv4 unmapped.
func remoteAddrIP(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

// isTrustedPeer reports whether the immediate connection is one of
// trusted_proxies, the only case in which forwarding headers are believed.
func (s *Server) isTrustedPeer(ip netip.Addr) bool {
	for _, prefix := range s.trustedNets() {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) trustedPeer(r *http.Request) bool {
	ip, ok := remoteAddrIP(r.RemoteAddr)
	return ok && s.isTrustedPeer(ip)
}

// forwardedHost is X-Forwarded-Host when the peer is trusted, else "".
func (s *Server) forwardedHost(r *http.Request) string {
	if !s.trustedPeer(r) {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
}

// maxClientIPHops bounds the forwarding-header walk. A proxy forwards the hop
// count the caller chose, so the walk reads at most this many hops and answers
// with the peer beyond that: the deepest resolvable chain is 31 trusted
// proxies followed by the client (32 hops). A 32nd hop that is a trusted proxy,
// and any hop after it, fail closed to the peer — including a chain of exactly
// 32 trusted proxies with nothing to their left.
const maxClientIPHops = 32

// clientIP is the address the allowlist, the login throttle, the CSRF log and
// the request log use: the peer, or behind a trusted proxy the client hop of
// client_ip_header. Only that one header is believed, and only when the peer
// is trusted, so a proxy that does not set it cannot be talked around.
func (s *Server) clientIP(r *http.Request) string {
	peer, ok := remoteAddrIP(r.RemoteAddr)
	if !ok {
		return r.RemoteAddr
	}
	if !s.isTrustedPeer(peer) {
		return peer.String()
	}
	header := s.conf().ClientIPHeader
	if header == "" {
		header = config.DefaultClientIPHeader
	}
	lines := r.Header.Values(header)
	if len(lines) == 0 {
		return peer.String()
	}
	// Every proxy on the way appends the address it saw, so the rightmost hop
	// is the one closest to this process and the first hop that is not itself
	// a trusted proxy is the client. The walk reads the header from its right
	// end in place — no joined copy, no split slice — so a header of any length
	// costs what its first hops cost. A hop that is neither an address nor
	// address:port stops the walk at the peer: never step past garbage into
	// the hops a client supplied.
	line := len(lines) - 1
	segment := lines[line]
	for hops := 1; ; hops++ {
		hop := segment
		comma := strings.LastIndexByte(segment, ',')
		last := comma < 0 && line == 0
		if comma >= 0 {
			hop = segment[comma+1:]
			segment = segment[:comma]
		}
		ip, ok := forwardedHop(strings.TrimSpace(hop))
		if !ok {
			return peer.String()
		}
		if !s.isTrustedPeer(ip) {
			return ip.String()
		}
		if hops >= maxClientIPHops {
			return peer.String()
		}
		if last {
			// Every hop is one of trusted_proxies: the leftmost is as far as
			// the chain goes.
			return ip.String()
		}
		if comma < 0 {
			// The hop before this one is the last of the previous line.
			line--
			segment = lines[line]
		}
	}
}

// forwardedHop parses one hop of a forwarding header: ip, ip:port or
// [v6]:port, with an IPv4-mapped address unmapped.
func forwardedHop(hop string) (netip.Addr, bool) {
	if ip, err := netip.ParseAddr(hop); err == nil {
		return ip.Unmap(), true
	}
	host, _, err := net.SplitHostPort(hop)
	if err != nil {
		return netip.Addr{}, false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

// isHTTPSRequest reports a TLS connection, or a trusted proxy saying the
// client's connection is HTTPS.
func (s *Server) isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return s.trustedPeer(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// adminCSRFOK reports that a cookie-authenticated state-changing admin
// request names this console's origin. The Origin (or Referer when absent)
// host must be r.Host, or the trusted X-Forwarded-Host when a proxy rewrote
// Host. detail names the values on a rejection.
func (s *Server) adminCSRFOK(r *http.Request) (bool, string) {
	if r.Header.Get(adminCSRFHeader) != adminCSRFValue {
		return false, "the request is missing the X-Requested-With header"
	}
	source := strings.TrimSpace(r.Header.Get("Origin"))
	if source == "" {
		source = strings.TrimSpace(r.Header.Get("Referer"))
	}
	if source == "" || source == "null" {
		return false, "the request has no Origin or Referer"
	}
	u, err := url.Parse(source)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false, fmt.Sprintf("the request origin %q is not an http(s) URL", source)
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true, ""
	}
	forwarded := s.forwardedHost(r)
	if forwarded != "" && strings.EqualFold(u.Host, forwarded) {
		return true, ""
	}
	detail := fmt.Sprintf("origin %q does not match Host %q", u.Host, r.Host)
	if forwarded != "" {
		detail += fmt.Sprintf(" or the trusted X-Forwarded-Host %q", forwarded)
	}
	return false, detail
}

// requireAdminCSRF writes the 403 and logs a rate-limited line when a cookie
// request cannot prove it came from the console. It reports whether the
// request may continue.
func (s *Server) requireAdminCSRF(w http.ResponseWriter, r *http.Request) bool {
	ok, detail := s.adminCSRFOK(r)
	if ok {
		return true
	}
	s.logCSRFReject(r, detail)
	writeOpenAIError(w, http.StatusForbidden, "csrf_check_failed", "authentication_error",
		"Rejected: "+detail+". Forward the Host header (nginx: proxy_set_header Host $host) or add your proxy to trusted_proxies.")
	return false
}

// logCSRFReject records a rejection at most once per 30 seconds per client.
func (s *Server) logCSRFReject(r *http.Request, detail string) {
	ip := s.clientIP(r)
	now := time.Now()
	s.csrfLogMu.Lock()
	if s.csrfLog == nil {
		s.csrfLog = make(map[string]time.Time)
	}
	if len(s.csrfLog) > 1024 {
		for key, at := range s.csrfLog {
			if now.Sub(at) > time.Minute {
				delete(s.csrfLog, key)
			}
		}
	}
	last, seen := s.csrfLog[ip]
	if seen && now.Sub(last) < 30*time.Second {
		s.csrfLogMu.Unlock()
		return
	}
	s.csrfLog[ip] = now
	s.csrfLogMu.Unlock()
	log.Printf("[admin] rejected a cross-origin admin request ip=%s: %s (forward the Host header or add the proxy to trusted_proxies)", ip, detail)
}
