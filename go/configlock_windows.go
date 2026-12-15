//go:build windows

package parallelworks

import (
	"errors"
	"syscall"
	"unsafe"
)

const (
	lockOpenFlags           = 0
	lockfileFailImmediately = 0x1
	lockfileExclusiveLock   = 0x2

	errorLockViolation syscall.Errno = 33
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32.NewProc("LockFileEx")
	procUnlockFileEx = kernel32.NewProc("UnlockFileEx")
)

// tryLock locks the file's first byte, the range gofrs/flock locks.
func (l *credentialsLock) tryLock() (bool, error) {
	var overlapped syscall.Overlapped
	ok, _, err := procLockFileEx.Call(l.file.Fd(), lockfileExclusiveLock|lockfileFailImmediately, 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
	switch {
	case ok != 0:
		return true, nil
	case errors.Is(err, errorLockViolation), errors.Is(err, syscall.ERROR_IO_PENDING):
		return false, nil
	}
	return false, err
}

func (l *credentialsLock) release() {
	var overlapped syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(l.file.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&overlapped)))
}
