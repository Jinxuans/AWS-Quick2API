//go:build windows

package update

import (
	"errors"
	"os"
	"os/exec"
)

// Restart starts exe with the same arguments and environment and returns nil;
// the caller then ends this process. Windows cannot replace a process image,
// so the new program is a separate process: the caller must have closed its
// listeners first.
func Restart(exe string, args []string) error {
	if len(args) == 0 {
		return errors.New("no arguments to restart with")
	}
	cmd := exec.Command(exe, args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
