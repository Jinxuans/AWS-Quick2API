package quick

import (
	"sync"
	"time"
)

// closingGroup runs goroutines that Close waits for: the turns and the
// cleanups of closed conversations. Either can start while Close runs (a
// failing turn, a lost socket), and a sync.WaitGroup must not gain work from
// zero while it is waited on; so the group stops tracking, under its lock,
// before it waits, and a goroutine started after that runs untracked.
type closingGroup struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

// Go runs fn in a goroutine, tracked unless the group is closed.
func (g *closingGroup) Go(fn func()) {
	g.mu.Lock()
	tracked := !g.closed
	if tracked {
		g.wg.Add(1)
	}
	g.mu.Unlock()
	go func() {
		if tracked {
			defer g.wg.Done()
		}
		fn()
	}()
}

// Close stops tracking and waits, at most wait, for the tracked goroutines to
// end; it reports whether they did.
func (g *closingGroup) Close(wait time.Duration) bool {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(wait):
		return false
	}
}
