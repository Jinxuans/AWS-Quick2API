//go:build !windows

package update

import (
	"errors"
	"os"
	"syscall"
)

// Restart replaces the running process with exe, started with the same
// arguments and environment. The process id, the supervisor's view of it and
// the output files all stay as they are, so a panel or service manager that
// watches the process sees nothing happen. On success it does not return.
func Restart(exe string, args []string) error {
	if len(args) == 0 {
		return errors.New("no arguments to restart with")
	}
	argv := append([]string{exe}, args[1:]...)
	return syscall.Exec(exe, argv, os.Environ())
}
