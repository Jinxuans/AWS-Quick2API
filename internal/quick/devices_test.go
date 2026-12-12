package quick

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"quick2api/internal/chat"
)

// holders reads how many hold a pool device.
func holders(m *Manager, d *poolDevice) int {
	m.devices.mu.Lock()
	defer m.devices.mu.Unlock()
	return d.holders
}

// poolDevice returns the account's pool device with the outpost id.
func poolDeviceByID(t *testing.T, m *Manager, accountID, id string) *poolDevice {
	t.Helper()
	m.devices.mu.Lock()
	defer m.devices.mu.Unlock()
	for _, d := range m.devices.accounts[accountID] {
		if d.id == id {
			return d
		}
	}
	t.Fatalf("outpost %s is not a pool device of %s", id, accountID)
	return nil
}

// A device goes to one holder at a time: the one that last carried the
// conversation's tools first, then a new one up to the connection maximum,
// then the one released last. A dormant session's hold keeps it taken after
// its conversation ends. Each account has devices of its own.
func TestDevicePoolLeasesByToolsAndRecency(t *testing.T) {
	manager := newTestManager(t, "http://127.0.0.1:9")
	manager.SetMaxConnectionsPerAccount(2)
	if manager.leaseDevice("a1", "A") != nil {
		t.Fatal("the pool is off by default")
	}
	manager.SetDevicePool(true)
	a, b := manager.leaseDevice("a1", "A"), manager.leaseDevice("a1", "B")
	if a == nil || b == nil || a == b || manager.leaseDevice("a1", "C") != nil {
		t.Fatal("two distinct devices up to the connection maximum, then none")
	}
	if other := manager.leaseDevice("a2", "A"); other == nil || other == a || other == b {
		t.Fatal("each account has devices of its own")
	}
	manager.noteDeviceTools(a, "A")
	manager.noteDeviceTools(b, "B")
	manager.releaseDevice(a)
	manager.releaseDevice(b)
	if got := manager.leaseDevice("a1", "A"); got != a {
		t.Fatal("the device that last carried the tools must come first")
	}
	manager.releaseDevice(a)
	if got := manager.leaseDevice("a1", "C"); got != a {
		t.Fatal("without a device that carried the tools, the one released last must come first")
	}

	kept := manager.leaseDevice("a1", "B")
	manager.holdDevice(kept)    // its session goes dormant
	manager.releaseDevice(kept) // its conversation ends
	if manager.leaseDevice("a1", "B") != nil {
		t.Fatal("a dormant session's device must stay taken")
	}
	manager.releaseDevice(kept) // the dormant session ends
	if manager.leaseDevice("a1", "B") != kept {
		t.Fatal("the device must be free once its dormant session ends")
	}
	manager.SetDevicePool(false)
	manager.releaseDevice(a)
	if manager.leaseDevice("a1", "A") != nil {
		t.Fatal("a pool turned off leases nothing")
	}
}

// However many conversations lease and release at once, a device is never
// held by two, and the pool never outgrows the connection maximum.
func TestDevicePoolNeverLeasesADeviceTwice(t *testing.T) {
	manager := newTestManager(t, "http://127.0.0.1:9")
	manager.SetMaxConnectionsPerAccount(3)
	manager.SetDevicePool(true)
	var mu sync.Mutex
	inUse := map[*poolDevice]bool{}
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tools := fmt.Sprint(w % 2)
			for range 300 {
				d := manager.leaseDevice("a1", tools)
				if d == nil {
					continue
				}
				mu.Lock()
				twice := inUse[d]
				inUse[d] = true
				mu.Unlock()
				if twice {
					t.Error("a device was leased while in use")
					return
				}
				manager.noteDeviceTools(d, tools)
				mu.Lock()
				delete(inUse, d)
				mu.Unlock()
				manager.releaseDevice(d)
			}
		}()
	}
	wg.Wait()
	if n := len(manager.poolDeviceIDs()); n > 3 {
		t.Fatalf("%d devices, want at most the connection maximum of 3", n)
	}
}

// poolTurn runs a new conversation of one user message, which must succeed.
func poolTurn(t *testing.T, manager *Manager, gateway *mockGateway, text string, tools []chat.Tool) {
	t.Helper()
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText(text)}, tools))
	if err != nil {
		t.Fatalf("turn %q failed: %v", text, err)
	}
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			t.Fatalf("turn %q failed: %+v", text, event)
		}
	}
}

// A conversation that ended leaves its device to the next one of the account:
// the next dial uses the same outpost and name, registers its own tools again
// (a tool-less one an empty set), and the device is never removed. The janitor
// leaves it alone, and the routing text names it. With one connection per
// account a conversation is retired as soon as its turn ends, as the account
// keeps a connection free.
func TestPooledDeviceServesTheNextConversation(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetDevicePool(true)
	manager.SetMaxConnectionsPerAccount(1)
	gateway.onUserMessage = replyOK
	tools := []chat.Tool{{Name: "read_file"}}

	poolTurn(t, manager, gateway, "one", tools)
	gateway.mu.Lock()
	first := gateway.outposts[0]
	gateway.mu.Unlock()
	device := poolDeviceByID(t, manager, "a1", first)
	free := func() bool { return holders(manager, device) == 0 }
	waitFor(t, "the device to be free", free)
	if !manager.heldOutposts()[first] {
		t.Fatal("the janitor must leave a free pool device alone")
	}
	poolTurn(t, manager, gateway, "two", tools)
	waitFor(t, "the device to be free", free)
	poolTurn(t, manager, gateway, "three", nil)

	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if got := gateway.outposts; len(got) != 3 || got[1] != first || got[2] != first {
		t.Fatalf("the conversations dialed %v, want the device %s every time", got, first)
	}
	var onDevice []map[string]any
	for _, put := range gateway.puts {
		if put["outpostId"] == first {
			onDevice = append(onDevice, put)
		}
	}
	if len(onDevice) != 3 || onDevice[2]["name"] != device.name {
		t.Fatalf("every lease must register the device under its name: %v", onDevice)
	}
	if capabilities, _ := onDevice[2]["capabilities"].([]any); len(capabilities) != 0 {
		t.Fatalf("a tool-less lessee must clear the previous tools: %v", onDevice[2])
	}
	if gateway.unregisters != 0 {
		t.Fatalf("pool devices must stay registered, got %d removals", gateway.unregisters)
	}
	prompt, _ := gateway.userMessages[1]["custom_prompt"].(string)
	if !strings.Contains(prompt, modelToolName(device.name, "read_file")) {
		t.Fatalf("the routing text must name the pool device %q:\n%s", device.name, prompt)
	}
}

// Conversations alive at the same time get devices of their own.
func TestConcurrentConversationsGetDistinctPoolDevices(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetDevicePool(true)
	gateway.onUserMessage = replyOK
	tools := []chat.Tool{{Name: "read_file"}}
	poolTurn(t, manager, gateway, "one", tools)
	poolTurn(t, manager, gateway, "alongside", tools)
	gateway.mu.Lock()
	got := append([]string(nil), gateway.outposts...)
	gateway.mu.Unlock()
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("two live conversations dialed %v, want two devices", got)
	}
	for _, id := range got {
		if holders(manager, poolDeviceByID(t, manager, "a1", id)) != 1 {
			t.Fatalf("device %s must be held by its conversation alone", id)
		}
	}
}

// A dormant session keeps its pool device: while it waits, a new
// conversation gets a device of its own, removed when it ends, and the
// session reattaches on its own device. With one connection per account the
// pool has one device, and a conversation is retired, here put to sleep, as
// soon as its turn ends.
func TestDormantSessionKeepsItsPoolDevice(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetDevicePool(true)
	manager.SetMaxConnectionsPerAccount(1)
	gateway.onUserMessage = replyOK
	ok := assistantText("ok")
	routedTurn(t, manager, gateway.srv.URL, userText("one"))
	gateway.mu.Lock()
	pooled := gateway.outposts[0]
	gateway.mu.Unlock()
	device := poolDeviceByID(t, manager, "a1", pooled)
	waitFor(t, "the device to be free", func() bool { return holders(manager, device) == 0 })
	thread := routedTurn(t, manager, gateway.srv.URL, userText("one"), ok, userText("two")).Thread
	history := []chat.Message{userText("one"), ok, userText("two"), ok}
	waitFor(t, "the session to go dormant", func() bool {
		return manager.DormantSessions() == 1 && manager.ActiveConnections() == 0 && holders(manager, device) == 1
	})

	poolTurn(t, manager, gateway, "other", []chat.Tool{{Name: "read_file"}})
	gateway.mu.Lock()
	other := gateway.outposts[len(gateway.outposts)-1]
	gateway.mu.Unlock()
	if other == pooled {
		t.Fatal("a dormant session's device must not serve another conversation")
	}
	waitFor(t, "the other device's removal", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return gateway.unregisters == 1
	})

	route := routedTurn(t, manager, gateway.srv.URL, append(history, userText("three"))...)
	gateway.mu.Lock()
	last := gateway.outposts[len(gateway.outposts)-1]
	gateway.mu.Unlock()
	if route.Path != "reattach" || route.Thread != thread || last != pooled {
		t.Fatalf("route %+v on outpost %s, want a reattach to %s on the pool device %s", route, last, thread, pooled)
	}
	// Its turn done, the session sleeps again: its new record is the device's
	// only holder, so the old record's hold went with the reattach.
	waitFor(t, "the session to sleep again with the device", func() bool {
		return manager.DormantSessions() == 1 && manager.ActiveConnections() == 0 && holders(manager, device) == 1
	})
}
