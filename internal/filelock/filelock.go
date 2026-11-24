// Package filelock provides an exclusive, advisory, cross-process lock on a
// sidecar file, so separate processes can serialize read-modify-write cycles
// of a shared file that is itself replaced by atomic rename.
package filelock

import (
	"errors"
	"fmt"
	"os"
	"time"
)

// ErrTimeout reports that the lock stayed held by someone else for the whole wait.
var ErrTimeout = errors.New("filelock: timed out waiting for lock")

const (
	minPoll = 5 * time.Millisecond
	maxPoll = 100 * time.Millisecond
)

// Lock is a held lock; Release it exactly once.
type Lock struct {
	f *os.File
}

// Acquire takes an exclusive lock on path+".lock", waiting up to timeout.
// The lock lives on the sidecar, not on path, because path is replaced by
// rename and a lock on a replaced inode/handle would guard nothing.
// Locks conflict between processes and between separate Acquire calls in the
// same process alike.
func Acquire(path string, timeout time.Duration) (*Lock, error) {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("filelock: open %s: %w", lockPath, err)
	}
	deadline := time.Now().Add(timeout)
	poll := minPoll
	for {
		ok, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("filelock: lock %s: %w", lockPath, err)
		}
		if ok {
			return &Lock{f: f}, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_ = f.Close()
			return nil, fmt.Errorf("%w %s after %s", ErrTimeout, lockPath, timeout)
		}
		time.Sleep(min(poll, remaining))
		poll = min(poll*2, maxPoll)
	}
}

// Release drops the lock. Closing the handle also drops it, so a failed
// unlock still leaves the lock free once Release returns.
func (l *Lock) Release() error {
	err := unlock(l.f)
	if cerr := l.f.Close(); err == nil {
		err = cerr
	}
	return err
}
