package quick

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/auth"
	"quick2api/internal/clientversion"
)

// The desktop client identity the gateway presents to Quick, matching what
// the official Windows desktop app sends. REST and WebSocket requests share
// one User-Agent and the frames carry the same desktop capabilities.
const (
	desktopChromeBuild      = "150.0.7871.250"
	desktopElectronVersion  = "43.8.7"
	desktopAgentServiceType = "UNIFIED_QUICK"
	desktopSurfaceName      = "desktop"
)

// desktopUserAgent is the official desktop app's Electron User-Agent.
func desktopUserAgent() string {
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) AWSQuick/" +
		clientversion.Version + " Chrome/" + desktopChromeBuild + " Electron/" + desktopElectronVersion + " Safari/537.36"
}

// setQuickHeaders sets the headers every Quick REST call carries: the desktop
// User-Agent, the caller's bearer token and a trace id. Go's default
// "Go-http-client" User-Agent is never sent.
func setQuickHeaders(request *http.Request, acct auth.Account, contentType string) {
	request.Header.Set("User-Agent", desktopUserAgent())
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	request.Header.Set("x-amzn-qs-internal-trace-id", NewUUID())
}

// setQuickWSHeaders sets the WebSocket handshake headers the official desktop
// app sends alongside the token query parameter.
func setQuickWSHeaders(headers http.Header, acct auth.Account, outpost, workingSession string) {
	headers.Set("User-Agent", desktopUserAgent())
	headers.Set("Authorization", "Bearer "+acct.AccessToken)
	headers.Set("x-amzn-qs-internal-trace-id", NewUUID())
	headers.Set("X-Surface-Type", surfaceType)
	headers.Set("X-Outpost-Id", outpost)
	headers.Set("X-Agent-Service-Type", desktopAgentServiceType)
	headers.Set("X-Working-Session-Id", workingSession)
}

// addDesktopCapabilities adds the capability flags the desktop app sends in
// session_connect and user_message frames.
func addDesktopCapabilities(payload map[string]any) {
	payload["acp_first_text"] = 1
	payload["user_notification"] = 1
	payload["subtask_progress"] = 1
	payload["external_agent_sign_in"] = 1
	payload["recents_promotion"] = 1
	payload["self_registering_connectors"] = 1
}

// stableOutpostID derives a stable UUID-shaped device id from the account's
// OAuth client id, so identity probes and account-level API calls present one
// consistent outpost id. Conversations keep their own per-thread outpost id
// because Quick routes structured tool calls to the socket that registered
// it.
func stableOutpostID(acct auth.Account) string {
	seed := acct.ClientID
	if seed == "" {
		seed = acct.ID + "\x00" + acct.TenantURL
	}
	digest := sha256.Sum256([]byte("aws-quick-outpost:" + seed))
	b := digest[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// newReplayContext builds the per-dial replayContext query parameter the
// desktop app sends.
func newReplayContext() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		clean := strings.ReplaceAll(NewUUID()+NewUUID(), "-", "")
		if len(clean) > 43 {
			clean = clean[:43]
		}
		return "v1;setup;" + clean
	}
	return "v1;setup;" + base64.RawURLEncoding.EncodeToString(buf)
}

// newTraceparent builds a W3C traceparent value linked to traceID.
func newTraceparent(traceID string) string {
	trace := strings.ReplaceAll(strings.ToLower(traceID), "-", "")
	if len(trace) != 32 {
		trace = strings.ReplaceAll(NewUUID(), "-", "")
	}
	span := strings.ReplaceAll(NewUUID(), "-", "")
	if len(span) > 16 {
		span = span[:16]
	}
	return "00-" + trace + "-" + span + "-01"
}
