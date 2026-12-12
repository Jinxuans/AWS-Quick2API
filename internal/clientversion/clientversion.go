// Package clientversion holds the desktop client version the gateway reports
// to Quick: in the sign-in link, the WebSocket's User-Agent and the session
// and message frames. Quick's cloud gateway gates parts of the agent protocol
// on it, and one client never reports two versions, so every place reads it
// here. client_version sets it.
package clientversion

import (
	"fmt"
	"regexp"
	"sync/atomic"
)

// Default is the version of the Amazon Quick desktop app for Windows the
// gateway was last verified against (1.2.4759, December 2026).
const Default = "1.2.4759"

var current atomic.Value

func init() { current.Store(Default) }

var format = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// Valid reports an error unless v looks like a desktop version (1.2.4759).
func Valid(v string) error {
	if !format.MatchString(v) {
		return fmt.Errorf("client_version must look like 1.2.4759, got %q", v)
	}
	return nil
}

// Get is the version to report.
func Get() string { return current.Load().(string) }

// Set changes the version to report; an empty or malformed one is ignored.
func Set(v string) {
	if Valid(v) == nil {
		current.Store(v)
	}
}
