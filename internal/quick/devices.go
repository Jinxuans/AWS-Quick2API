package quick

import "sync"

// With device_pool on, an account's conversations dial with a few stable
// virtual devices instead of a new one each. Quick names the client tools
// after the device that offers them and puts the device in the prompt, so
// with a device per conversation no two conversations share a prompt and a
// tool conversation never reads the prompt cache an earlier one wrote
// (production 12-10..12, report Q1: 58-91% of tool first turns read
// nothing). The pool holds up to max_connections_per_account devices per
// account, each leased to one conversation at a time; past that a
// conversation gets a device of its own, as without the pool. A dormant
// session keeps its device until it is reattached or given up. A pool device
// stays registered when its conversation ends and the janitor leaves it
// alone; every lease registers the lessee's tools again, since a device
// registered once and reused never got its skill preloaded (E10,
// docs/preload-miss-investigation.md §14). Turning the pool off stops new
// leases; the devices made stay until the gateway restarts, and the janitor
// removes them an hour after.

// deviceToolsUnknown stands for a pool device's capability before its lessee
// registers one: it is still the previous lessee's, so even a tool-less
// conversation registers, and no conversation's tools match it.
const deviceToolsUnknown = "unknown"

// poolDevice is one virtual device of an account's pool. Its other fields
// are guarded by devicePool.mu: holders counts the conversation and the
// dormant session using it, tools fingerprints the capability last
// registered on it, and released orders the devices by when they last fell
// free.
type poolDevice struct {
	id, name string
	holders  int
	tools    string
	released uint64
}

type devicePool struct {
	mu       sync.Mutex
	on       bool
	accounts map[string][]*poolDevice
	// releases numbers the releases: a counter orders them where a clock
	// may tie.
	releases uint64
}

// SetDevicePool turns the per-account device pool on or off for the
// conversations dialed from now on.
func (m *Manager) SetDevicePool(on bool) {
	m.devices.mu.Lock()
	m.devices.on = on
	m.devices.mu.Unlock()
}

// DevicePool reports whether conversations dialed now lease pooled devices.
func (m *Manager) DevicePool() bool {
	m.devices.mu.Lock()
	defer m.devices.mu.Unlock()
	return m.devices.on
}

// leaseDevice hands out a free pool device of the account to a conversation
// whose tools fingerprint is tools: the most recently released one that last
// carried those tools, else a new device while the account has fewer than its
// connection maximum, else the most recently released one. nil when the pool
// is off, the account is in the control cohort (cohort.go) or every device is
// in use.
func (m *Manager) leaseDevice(accountID, tools string) *poolDevice {
	if !m.experimental(accountID) {
		return nil
	}
	m.slotMu.Lock()
	limit := m.connectionMaxLocked()
	m.slotMu.Unlock()
	p := &m.devices
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.on {
		return nil
	}
	var same, recent *poolDevice
	for _, d := range p.accounts[accountID] {
		if d.holders > 0 {
			continue
		}
		if d.tools == tools && (same == nil || d.released > same.released) {
			same = d
		}
		if recent == nil || d.released > recent.released {
			recent = d
		}
	}
	chosen := same
	if chosen == nil && len(p.accounts[accountID]) < limit {
		id := NewUUID()
		chosen = &poolDevice{id: id, name: outpostName(id)}
		p.accounts[accountID] = append(p.accounts[accountID], chosen)
	}
	if chosen == nil {
		chosen = recent
	}
	if chosen != nil {
		chosen.holders = 1
		chosen.tools = deviceToolsUnknown
	}
	return chosen
}

// holdDevice adds a holder to a leased device: a dormant session keeping it,
// or the conversation reattaching that session.
func (m *Manager) holdDevice(d *poolDevice) {
	if d == nil {
		return
	}
	m.devices.mu.Lock()
	d.holders++
	m.devices.mu.Unlock()
}

// releaseDevice drops a holder; the device is free once none is left.
func (m *Manager) releaseDevice(d *poolDevice) {
	if d == nil {
		return
	}
	p := &m.devices
	p.mu.Lock()
	defer p.mu.Unlock()
	if d.holders--; d.holders == 0 {
		p.releases++
		d.released = p.releases
	}
}

// dropDevice takes a device out of the pool for good: the conversation it
// served may still be running in Quick, and a device leased to another
// conversation would deliver that conversation's frames to it. The janitor
// removes the device record an hour later.
func (m *Manager) dropDevice(accountID string, d *poolDevice) {
	if d == nil {
		return
	}
	p := &m.devices
	p.mu.Lock()
	defer p.mu.Unlock()
	devices := p.accounts[accountID]
	for i, candidate := range devices {
		if candidate == d {
			p.accounts[accountID] = append(devices[:i], devices[i+1:]...)
			break
		}
	}
	if d.holders > 0 {
		d.holders--
	}
	if d.holders == 0 {
		p.releases++
		d.released = p.releases
	}
}

// noteDeviceTools records the capability its lessee registered on d.
func (m *Manager) noteDeviceTools(d *poolDevice, tools string) {
	if d == nil {
		return
	}
	m.devices.mu.Lock()
	d.tools = tools
	m.devices.mu.Unlock()
}

// poolDeviceIDs lists every pool device, in use or free.
func (m *Manager) poolDeviceIDs() []string {
	m.devices.mu.Lock()
	defer m.devices.mu.Unlock()
	var ids []string
	for _, list := range m.devices.accounts {
		for _, d := range list {
			ids = append(ids, d.id)
		}
	}
	return ids
}
