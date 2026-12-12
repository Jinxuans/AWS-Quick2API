package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"quick2api/internal/tempfiles"
)

// ExecutablePath is the file the running program was started from. Call it
// once at start: after an update renames the file, the operating system
// reports the new name for the old file.
func ExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Abs(exe)
}

// sibling names a file next to exe: "quick2api" -> "quick2api.new",
// "quick2api.exe" -> "quick2api.new.exe". The extension stays last so Windows
// still runs it.
func sibling(exe, mark string) string {
	ext := filepath.Ext(exe)
	return exe[:len(exe)-len(ext)] + mark + ext
}

// Previous is where Install keeps the program it replaced.
func Previous(exe string) string { return sibling(exe, ".prev") }

// CheckWritable says whether a file can be placed next to exe, which an update
// needs. It fails early with the cause, e.g. a directory the program's user
// cannot write to.
func CheckWritable(exe string) error {
	_, _ = tempfiles.Sweep(filepath.Dir(exe), ".quick2api-write-*", tempfiles.StaleAge)
	f, err := os.CreateTemp(filepath.Dir(exe), ".quick2api-write-*")
	if err != nil {
		return fmt.Errorf("cannot write next to the program (%s): %w", filepath.Dir(exe), err)
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}

// Install puts the staged program in place of exe and keeps the old one as
// <name>.prev. Both steps are renames, so neither a running program nor a
// crash halfway leaves a half-written file: on a failure the old program is
// back.
func Install(exe, staged string) error {
	prev := Previous(exe)
	_ = os.Remove(prev)
	if err := os.Rename(exe, prev); err != nil {
		return fmt.Errorf("keep the current program as %s: %w", filepath.Base(prev), err)
	}
	if err := os.Rename(staged, exe); err != nil {
		if backErr := os.Rename(prev, exe); backErr != nil {
			return fmt.Errorf("install the new program: %w (and putting the old one back failed: %v)", err, backErr)
		}
		return fmt.Errorf("install the new program: %w", err)
	}
	return nil
}

// Rollback puts the program Install kept back in place, for a new program
// that cannot start.
func Rollback(exe string) error {
	prev := Previous(exe)
	if _, err := os.Stat(prev); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("there is no previous program (%s)", filepath.Base(prev))
		}
		return err
	}
	failed := sibling(exe, ".failed")
	_ = os.Remove(failed)
	if err := os.Rename(exe, failed); err != nil {
		return err
	}
	if err := os.Rename(prev, exe); err != nil {
		_ = os.Rename(failed, exe)
		return err
	}
	return nil
}
