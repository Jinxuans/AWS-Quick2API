// Package tempfiles cleans up the temporary files atomic writers create next
// to their target. A writer removes its own temp file on every failure, but a
// process killed between creation and rename — or a Windows rename that cannot
// run while another handle is open — can leave one behind.
package tempfiles

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// StaleAge is how long a temp file may sit before a sweep removes it: long
// enough that a write still in progress is never touched.
const StaleAge = time.Hour

// Sweep deletes files in dir whose name matches pattern (filepath.Match) and
// whose modification time is older than age. It returns how many it removed.
// A directory that does not exist is not an error.
func Sweep(dir, pattern string, age time.Duration) (int, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-age)
	removed := 0
	var firstErr error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		match, err := filepath.Match(pattern, entry.Name())
		if err != nil {
			return removed, err
		}
		if !match {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}
