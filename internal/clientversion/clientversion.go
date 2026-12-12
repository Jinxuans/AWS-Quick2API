// Package clientversion holds the desktop client version the gateway reports
// to Quick: in the sign-in link, the WebSocket's User-Agent and the session
// and message frames. Quick's cloud gateway gates parts of the agent protocol
// on it, and one client never reports two versions, so every place reads it
// here.
package clientversion

// Version is the version of the Amazon Quick desktop app for Windows the
// gateway was last verified against (1.2.4759, December 2026).
const Version = "1.2.4759"
