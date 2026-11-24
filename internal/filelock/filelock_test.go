package filelock

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireBlocksUntilReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	first, err := Acquire(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}

	got := make(chan error, 1)
	go func() {
		second, err := Acquire(path, 5*time.Second)
		if err == nil {
			err = second.Release()
		}
		got <- err
	}()

	select {
	case err := <-got:
		t.Fatalf("second Acquire returned while the lock was held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("second Acquire after release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second Acquire did not proceed after release")
	}
}

func TestAcquireTimesOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	held, err := Acquire(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	start := time.Now()
	if _, err := Acquire(path, 60*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
	if waited := time.Since(start); waited < 50*time.Millisecond {
		t.Fatalf("timed out after %s, before the requested wait", waited)
	}
}
