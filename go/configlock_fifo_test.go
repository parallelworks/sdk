//go:build darwin || linux

package parallelworks

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCredentialUpdateDoesNotBypassASymlinkedLock(t *testing.T) {
	path := writePWCredentials(t)
	lock, err := CredentialConfigLockPath(path)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "shared.lock")
	unlock, err := lockConfigPath(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := os.MkdirAll(filepath.Dir(lock), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lock); err != nil {
		t.Fatal(err)
	}
	if err := UpdateCredentialConfigAt(t.Context(), path, func(*CredentialConfig) error {
		t.Fatal("mutated without the shared lock")
		return nil
	}); err == nil {
		t.Fatal("accepted an unsafe lock path")
	}
}

func TestRotationRequiresARegularLockFile(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "other"), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, pipe, link} {
		if unlock, err := lockConfigPath(t.Context(), path); err == nil {
			unlock()
			t.Errorf("locked %s", path)
		}
	}
}
