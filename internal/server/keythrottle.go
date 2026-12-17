package server

import (
	"sync"
	"time"
)

const (
	// keyAuthMaxFailures failed /v1 key checks from one client address within
	// keyAuthWindow lock that address out for keyAuthWindow. It is higher than
	// the console's login limit: many clients can share one NAT address, and
	// a client with a stale key retries on its own.
	keyAuthMaxFailures = 20
	keyAuthWindow      = 5 * time.Minute
	// keyAuthMaxTracked bounds the table against a sweep from many addresses.
	keyAuthMaxTracked = 4096
)

// keyAuthThrottle counts failed inference-key checks per client address so a
// public gateway cannot be used to guess keys. A locked address is refused
// before its key is checked: admitting a correct key there would leave a
// guesser an oracle.
type keyAuthThrottle struct {
	mu    sync.Mutex
	addrs map[string]*loginBucket
}

func newKeyAuthThrottle() *keyAuthThrottle {
	return &keyAuthThrottle{addrs: make(map[string]*loginBucket)}
}

// blocked reports whether addr is locked out now and for how many seconds.
func (t *keyAuthThrottle) blocked(addr string, now time.Time) (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b, ok := t.addrs[addr]
	if !ok {
		return false, 0
	}
	if now.Before(b.lockedUntil) {
		sec := int((b.lockedUntil.Sub(now) + time.Second - 1) / time.Second)
		if sec < 1 {
			sec = 1
		}
		return true, sec
	}
	if now.Sub(b.windowStart) > keyAuthWindow {
		delete(t.addrs, addr)
	}
	return false, 0
}

// fail records a failed check from addr and reports whether it locked addr.
func (t *keyAuthThrottle) fail(addr string, now time.Time) (locked bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.addrs) >= keyAuthMaxTracked {
		for k, v := range t.addrs {
			if now.Sub(v.windowStart) > keyAuthWindow && !now.Before(v.lockedUntil) {
				delete(t.addrs, k)
			}
		}
	}
	b, ok := t.addrs[addr]
	if !ok || now.Sub(b.windowStart) > keyAuthWindow {
		if !ok && len(t.addrs) >= keyAuthMaxTracked {
			// Every tracked address is live; one more is not worth an
			// unbounded table.
			return false
		}
		b = &loginBucket{windowStart: now}
		t.addrs[addr] = b
	}
	b.failures++
	if b.failures == keyAuthMaxFailures {
		b.lockedUntil = now.Add(keyAuthWindow)
		return true
	}
	return false
}
