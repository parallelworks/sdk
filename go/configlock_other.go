//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows)

package parallelworks

import "errors"

const lockOpenFlags = 0

func (l *credentialsLock) tryLock() (bool, error) { return false, errors.ErrUnsupported }

func (l *credentialsLock) release() {}
