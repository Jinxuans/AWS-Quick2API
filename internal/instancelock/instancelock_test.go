package instancelock

import (
	"errors"
	"testing"
	"time"
)

// A directory held by one lock refuses a second until the first is
// released; a second Acquire that waits gets it once the holder lets go.
func TestAcquireHoldsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	first, err := Acquire(dir, 0)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := Acquire(dir, 0); !errors.Is(err, ErrHeld) {
		t.Fatalf("second lock while the first is held: err = %v, want ErrHeld", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	second, err := Acquire(dir, 0)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}

	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = second.Release()
	}()
	started := time.Now()
	third, err := Acquire(dir, 5*time.Second)
	if err != nil {
		t.Fatalf("waiting lock: %v", err)
	}
	defer third.Release()
	if waited := time.Since(started); waited < 250*time.Millisecond || waited > 3*time.Second {
		t.Fatalf("waiting lock took %s, want it to end soon after the release", waited)
	}
}

// Acquire creates a data directory that does not exist yet.
func TestAcquireCreatesTheDirectory(t *testing.T) {
	dir := t.TempDir() + "/data/nested"
	lock, err := Acquire(dir, 0)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	_ = lock.Release()
}
