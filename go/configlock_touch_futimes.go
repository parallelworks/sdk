//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package parallelworks

import (
	"syscall"
	"time"
)

// touch sets the times through the descriptor, so a holder whose path was taken over never touches its replacement.
func (l *credentialsLock) touch() {
	now := syscall.NsecToTimeval(time.Now().UnixNano())
	_ = syscall.Futimes(int(l.file.Fd()), []syscall.Timeval{now, now})
}
