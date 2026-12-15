//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package parallelworks

import (
	"errors"
	"os"
	"syscall"
)

const lockOpenFlags = syscall.O_NONBLOCK | syscall.O_NOFOLLOW

func (l *credentialsLock) tryLock() (bool, error) {
	err := syscall.Flock(int(l.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EBADF) {
		// NFSv4 emulates flock with fcntl, which needs the file open for writing; gofrs/flock reopens it the same way.
		_ = l.file.Close()
		if err := l.open(os.O_RDWR); err != nil {
			return false, err
		}
		err = syscall.Flock(int(l.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		return false, nil
	}
	return false, err
}

func (l *credentialsLock) release() {
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
}
