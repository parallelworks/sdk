package parallelworks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// credentialsLockWait is how long a writer waits for another, as the pw CLI does.
const credentialsLockWait = 30 * time.Second

var inProcessLock = make(chan struct{}, 1)

// UpdateCredentialConfig applies mutate to the credentials file at
// DefaultCredentialConfigPath as it is now and saves the result, holding the
// lock the pw CLI takes to write the file, so neither puts back what the other
// changed meanwhile, such as a sign-in pw renewed. Nothing is saved when
// mutate returns an error. mutate must not save the config itself.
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
	unlock, err := lockCredentialFile(ctx, path)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, read, err := readCredentialConfig(path)
	if err != nil {
		return err
	}
	if err := mutate(cfg, read); err != nil {
		return err
	}
	return writeCredentialFile(path, cfg)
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

func lockCredentialFile(ctx context.Context, path string) (unlock func(), err error) {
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
			unlock, lockErr := lockConfigPath(ctx, lockPath)
			if lockErr == nil {
				return unlock, nil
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
		return func() { <-inProcessLock }, nil
	case <-ctx.Done():
		return nil, busy()
	}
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
