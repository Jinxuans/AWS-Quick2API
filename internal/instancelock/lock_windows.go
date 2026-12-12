//go:build windows

package instancelock

import (
	"errors"
	"syscall"
)

// errorSharingViolation is ERROR_SHARING_VIOLATION: the file is open in a
// mode that shares nothing.
const errorSharingViolation syscall.Errno = 32

// tryLock opens path sharing nothing, so a second process cannot open it
// while this one runs; Windows closes the handle when the process ends.
func tryLock(path string) (release func() error, holder string, err error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, "", err
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
		syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, errorSharingViolation) {
			return nil, "", ErrHeld
		}
		return nil, "", err
	}
	return func() error { return syscall.CloseHandle(handle) }, "", nil
}
