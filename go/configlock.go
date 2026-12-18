package parallelworks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// credentialsLockWait is how long a writer waits for another, as the pw CLI does.
const credentialsLockWait = 30 * time.Second

const (
	credentialsLockPoll      = 50 * time.Millisecond
	credentialsWriteAttempts = 3
)

// A holder touches its lock file when it takes it and while it holds it, but a network file system can keep a dead
// process's lock until the file is gone.
var (
	credentialsLockBreakAfter = 10 * time.Second
	credentialsLockHeartbeat  = 2 * time.Second
)

// ErrCredentialConfigLockLost is returned when another process removed this one's lock on the credentials file, as
// left held by a process that is gone, before this one saved.
var ErrCredentialConfigLockLost = errors.New("another process removed this one's lock on the credentials file before it saved")

var inProcessLock = make(chan struct{}, 1)

// UpdateCredentialConfig applies mutate to the credentials file at
// DefaultCredentialConfigPath as it is now and saves the result, holding the
// lock the pw CLI takes to write the file, so neither puts back what the other
// changed meanwhile, such as a sign-in pw renewed. Nothing is saved when
// mutate returns an error. mutate must not save the config itself, and runs
// again on a fresh read when another process took over the lock before the save.
func UpdateCredentialConfig(ctx context.Context, mutate func(*CredentialConfig) error) error {
	path, err := DefaultCredentialConfigPath()
	if err != nil {
		return err
	}
	return UpdateCredentialConfigAt(ctx, path, mutate)
}

// UpdateCredentialConfigAt is UpdateCredentialConfig for the credentials file at path.
func UpdateCredentialConfigAt(ctx context.Context, path string, mutate func(*CredentialConfig) error) error {
	return updateCredentialFile(ctx, path, func(cfg *CredentialConfig, _ bool) error {
		return mutate(cfg)
	})
}

// updateCredentialFile also tells mutate whether the file held a config.
func updateCredentialFile(ctx context.Context, path string, mutate func(cfg *CredentialConfig, read bool) error) error {
	take := func() (*CredentialConfigLock, error) { return lockCredentialFile(ctx, path) }
	return writeUnderCredentialLock(take, func(lock *CredentialConfigLock) error {
		cfg, read, err := readCredentialConfig(path)
		if err != nil {
			return err
		}
		if err := mutate(cfg, read); err != nil {
			return err
		}
		return writeCredentialFile(path, cfg, lock.Confirm)
	})
}

// WithCredentialConfigLock runs write holding the lock at lockPath, the one CredentialConfigLockPath names, which pw
// and UpdateCredentialConfig take to write a credentials file. write must call the lock's Confirm right before it
// replaces the file and stop on its error; write then runs again under a new lock.
func WithCredentialConfigLock(ctx context.Context, lockPath string, write func(*CredentialConfigLock) error) error {
	return writeUnderCredentialLock(func() (*CredentialConfigLock, error) { return lockCredentialsPath(ctx, lockPath) }, write)
}

func writeUnderCredentialLock(take func() (*CredentialConfigLock, error), write func(*CredentialConfigLock) error) error {
	for attempt := 1; ; attempt++ {
		err := holdCredentialLock(take, write)
		if !errors.Is(err, ErrCredentialConfigLockLost) || attempt == credentialsWriteAttempts {
			return err
		}
	}
}

func holdCredentialLock(take func() (*CredentialConfigLock, error), write func(*CredentialConfigLock) error) error {
	lock, err := take()
	if err != nil {
		return err
	}
	defer lock.unlock()
	return write(lock)
}

// CredentialConfigLock is held while a credentials file is written; see WithCredentialConfigLock.
type CredentialConfigLock struct {
	file     *credentialsLock // nil where only this process's writers wait on each other
	release  func()
	tookOver bool
	mu       sync.Mutex
	stop     chan struct{}
	stopped  chan struct{}
}

// Confirm returns ErrCredentialConfigLockLost once another process has removed this lock as left held.
func (l *CredentialConfigLock) Confirm() error {
	if l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.file.stillHeld() {
		return ErrCredentialConfigLockLost
	}
	return nil
}

// TookOver reports whether this process removed a lock left held by a process that is likely gone to take this one.
func (l *CredentialConfigLock) TookOver() bool { return l.tookOver }

func (l *CredentialConfigLock) unlock() {
	if l.file == nil {
		l.release()
		return
	}
	close(l.stop)
	<-l.stopped
	l.file.unlock()
}

func (l *CredentialConfigLock) heartbeat(every time.Duration) {
	defer close(l.stopped)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			l.mu.Lock()
			held := l.file.stillHeld()
			if held {
				l.file.touch()
			}
			l.mu.Unlock()
			if !held {
				return
			}
		}
	}
}

// CredentialConfigLockPath returns the file the pw CLI and UpdateCredentialConfig
// lock to write the credentials file at path:
// ~/.cache/pw/credentials-<the first 8 bytes of path's SHA-256, in hex>.lock,
// with an absolute XDG_CACHE_HOME in place of ~/.cache.
func CredentialConfigLockPath(path string) (string, error) {
	base, err := xdgHome("XDG_CACHE_HOME", ".cache")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(base, pwDirectoryName, "credentials-"+hex.EncodeToString(sum[:8])+".lock"), nil
}

func lockCredentialFile(ctx context.Context, path string) (*CredentialConfigLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, credentialsLockWait)
	defer cancel()
	busy := func() error {
		return fmt.Errorf("another process is writing the credentials file %s: %w", path, ctx.Err())
	}
	// A lock file root created under sudo would turn the user's own pw away, so pw takes none there either.
	if !sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), filepath.Dir(path)) {
		if lockPath, err := CredentialConfigLockPath(path); err == nil {
			lock, lockErr := lockCredentialsPath(ctx, lockPath)
			if lockErr == nil {
				return lock, nil
			}
			if ctx.Err() != nil {
				return nil, busy()
			}
			// pw can still lock a symlink's target or another non-regular file we refused.
			if info, err := os.Lstat(lockPath); err == nil && !info.Mode().IsRegular() {
				return nil, lockErr
			}
		}
	}
	// Where the lock file can't be taken, pw can't take it either and writes nothing, so only this process's writers wait on each other.
	select {
	case inProcessLock <- struct{}{}:
		return &CredentialConfigLock{release: func() { <-inProcessLock }}, nil
	case <-ctx.Done():
		return nil, busy()
	}
}

// lockCredentialsPath never falls back to an in-process lock, since a refresh token can only be used once.
func lockCredentialsPath(ctx context.Context, path string) (*CredentialConfigLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), filepath.Dir(path)) {
		return nil, ErrSudoWouldLockOut
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, credentialsLockWait)
	defer cancel()
	var held os.FileInfo
	var heldSince time.Time
	tookOver := false
	for {
		file, err := tryCredentialsLock(path)
		if err != nil {
			return nil, err
		}
		if file != nil {
			lock := &CredentialConfigLock{file: file, tookOver: tookOver, stop: make(chan struct{}), stopped: make(chan struct{})}
			go lock.heartbeat(credentialsLockHeartbeat)
			return lock, nil
		}
		current, err := lockFileAt(path)
		switch {
		case err != nil:
			held = nil
		case held == nil || !sameLockFile(held, current):
			held, heldSince = current, time.Now()
		case time.Since(heldSince) >= credentialsLockBreakAfter:
			tookOver = removeLockLeftHeld(path, held) || tookOver
			held = nil
			continue
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("another process is writing the credentials file (lock %s): %w", path, ctx.Err())
		case <-time.After(credentialsLockPoll):
		}
	}
}

// tryCredentialsLock opens path on every try, so a waiter moves to the file that replaced one left held. It returns
// nil without an error when the lock is busy, or was removed after it opened the file.
func tryCredentialsLock(path string) (*credentialsLock, error) {
	lock := &credentialsLock{path: path}
	if err := lock.open(os.O_RDONLY); err != nil {
		return nil, err
	}
	locked, err := lock.tryLock()
	if err != nil || !locked {
		_ = lock.file.Close()
		return nil, err
	}
	lock.touch()
	if !lock.stillHeld() {
		lock.unlock()
		return nil, nil
	}
	return lock, nil
}

// removeLockLeftHeld looks again right before it removes, since another waiter may have replaced the file already.
func removeLockLeftHeld(path string, held os.FileInfo) bool {
	current, err := lockFileAt(path)
	if err != nil || !sameLockFile(held, current) {
		return false
	}
	return os.Remove(path) == nil
}

func (l *credentialsLock) stillHeld() bool {
	held, err := l.file.Stat()
	if err != nil {
		return false
	}
	current, err := lockFileAt(l.path)
	return err == nil && sameLockFile(held, current)
}

// lockFileAt opens path rather than stats it, since a network file system answers a stat from a cache that can still
// name a file another host removed.
func lockFileAt(path string) (os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|lockOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// sameLockFile compares modification times too, since a holder touches its lock file and a file system can give a
// new file the inode of a removed one.
func sameLockFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime())
}

// credentialsLock is the lock the pw CLI takes with github.com/gofrs/flock.
type credentialsLock struct {
	path string
	file *os.File
}

// A refresh token can only be used once, so rotation must never fall back to an in-process lock.
func lockConfigPath(ctx context.Context, path string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), filepath.Dir(path)) {
		return nil, ErrSudoWouldLockOut
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := &credentialsLock{path: path}
	if err := lock.open(os.O_RDONLY); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, credentialsLockWait)
	defer cancel()
	for {
		locked, err := lock.tryLock()
		if locked {
			return lock.unlock, nil
		}
		if err != nil {
			_ = lock.file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = lock.file.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (l *credentialsLock) open(flag int) error {
	file, err := os.OpenFile(l.path, flag|os.O_CREATE|lockOpenFlags, 0o600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		if err != nil {
			return err
		}
		return fmt.Errorf("lock %s is not a regular file", l.path)
	}
	l.file = file
	return nil
}

func (l *credentialsLock) unlock() {
	l.release()
	_ = l.file.Close()
}

// sudoWouldLockOut reports a process run as root through sudo writing into dir
// when another user owns it, or its nearest existing parent, as the pw CLI does.
func sudoWouldLockOut(euid int, sudoUser, dir string) bool {
	if euid != 0 || sudoUser == "" {
		return false
	}
	for {
		if info, err := os.Stat(dir); err == nil {
			uid, _, _, ok := fileOwner(info)
			return ok && uid != 0
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// replacementOwner is the owner a root process gives the file replacing name in dir:
// its owner today, when that user also owns the directory, as the pw CLI does.
func replacementOwner(euid int, root *os.Root, name string) (uid, gid int, ok bool) {
	if euid != 0 {
		return 0, 0, false
	}
	file, err := root.Lstat(name)
	if err != nil || !file.Mode().IsRegular() {
		return 0, 0, false
	}
	dir, err := root.Stat(".")
	if err != nil {
		return 0, 0, false
	}
	fileUID, fileGID, links, fileOK := fileOwner(file)
	dirUID, _, _, dirOK := fileOwner(dir)
	if !fileOK || !dirOK || links != 1 || fileUID != dirUID || fileUID == 0 {
		return 0, 0, false
	}
	return int(fileUID), int(fileGID), true
}
