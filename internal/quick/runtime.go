package quick

import (
	"strings"

	"quick2api/internal/netproxy"
)

// Settings the admin console changes while the gateway runs. Each takes
// effect from the next read; nothing already in flight is interrupted.

// SetDebug switches debug logging.
func (m *Manager) SetDebug(on bool) { m.debug.Store(on) }

// SetProxyURL sets the global egress proxy for accounts without their own.
// Sockets already open keep their route; the caller invalidates the accounts
// it moves.
func (m *Manager) SetProxyURL(proxyURL string) error {
	proxyURL = strings.TrimSpace(proxyURL)
	if err := netproxy.Validate(proxyURL); err != nil {
		return err
	}
	m.proxyURL.Store(proxyURL)
	return nil
}

func (m *Manager) globalProxy() string {
	proxyURL, _ := m.proxyURL.Load().(string)
	return proxyURL
}
