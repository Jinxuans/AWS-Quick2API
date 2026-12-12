// Package instancelock keeps a data directory to one gateway process. Two
// processes on one directory run the same accounts: both open connections
// toward Quick's per-account cap and Quick drops them ("stream ended before
// completion"), both refresh the same tokens and write the same account
// files. The lock is a file in the directory, held while the process runs
// and released by the system when it exits.
package instancelock

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// FileName is the lock file inside the data directory.
const FileName = ".quick2api.lock"

// ErrHeld is returned when another process holds the directory.
var ErrHeld = errors.New("another quick2api process is using this data directory")

// Lock is a held data directory.
type Lock struct {
	path    string
	release func() error
}

// retryEvery is how often Acquire tries again while the lock is held.
const retryEvery = 250 * time.Millisecond

// Acquire locks dir, waiting up to wait for a process that is exiting (a
// restart after an update starts the new process as the old one ends). A
// file system without locks leaves the directory unlocked, with a warning.
func Acquire(dir string, wait time.Duration) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	path := filepath.Join(dir, FileName)
	deadline := time.Now().Add(wait)
	for {
		release, holder, err := tryLock(path)
		switch {
		case err == nil:
			return &Lock{path: path, release: release}, nil
		case errors.Is(err, ErrHeld):
			if time.Now().Before(deadline) {
				time.Sleep(retryEvery)
				continue
			}
			if holder != "" {
				return nil, fmt.Errorf("%w (%s, pid %s); stop it or give this one another data_dir", ErrHeld, dir, holder)
			}
			return nil, fmt.Errorf("%w (%s); stop it or give this one another data_dir", ErrHeld, dir)
		case errors.Is(err, errUnsupported):
			log.Printf("[quick2api] WARNING: %s cannot be locked (%v); nothing stops a second process from using it", dir, err)
			return &Lock{path: path, release: func() error { return nil }}, nil
		default:
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
	}
}

// Release lets another process take the directory. A restart releases it
// before it starts the new program; exiting releases it as well.
func (l *Lock) Release() error {
	if l == nil || l.release == nil {
		return nil
	}
	release := l.release
	l.release = nil
	return release()
}

// errUnsupported marks a file system that has no locks.
var errUnsupported = errors.New("locking not supported")
