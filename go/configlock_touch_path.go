//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package parallelworks

import (
	"os"
	"time"
)

func (l *credentialsLock) touch() {
	now := time.Now()
	_ = os.Chtimes(l.path, now, now)
}
