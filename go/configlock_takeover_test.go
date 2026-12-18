//go:build darwin || linux

package parallelworks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func setForTest[T any](t *testing.T, v *T, value T) {
	t.Helper()
	previous := *v
	*v = value
	t.Cleanup(func() { *v = previous })
}

func TestAWriterTakesOverACredentialsLockLeftHeld(t *testing.T) {
	setForTest(t, &credentialsLockBreakAfter, 200*time.Millisecond)
	lockPath := filepath.Join(t.TempDir(), "credentials.lock")
	// Held and never touched, as a lock a network file system kept after its process died.
	unlock, err := lockConfigPath(t.Context(), lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	var tookOver bool
	err = WithCredentialConfigLock(t.Context(), lockPath, func(lock *CredentialConfigLock) error {
		tookOver = lock.TookOver()
		return lock.Confirm()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !tookOver {
		t.Error("TookOver() = false for a lock taken over")
	}
}

func TestAHolderThatStillTouchesItsLockKeepsIt(t *testing.T) {
	setForTest(t, &credentialsLockBreakAfter, 300*time.Millisecond)
	setForTest(t, &credentialsLockHeartbeat, 50*time.Millisecond)
	lockPath := filepath.Join(t.TempDir(), "credentials.lock")
	holding, release := make(chan struct{}), make(chan struct{})
	var signal sync.Once
	held := make(chan error, 1)
	go func() {
		held <- WithCredentialConfigLock(t.Context(), lockPath, func(lock *CredentialConfigLock) error {
			signal.Do(func() { close(holding) })
			<-release
			return lock.Confirm()
		})
	}()
	<-holding

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := WithCredentialConfigLock(ctx, lockPath, func(*CredentialConfigLock) error {
		t.Error("took over a lock its holder still touches")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
	close(release)
	if err := <-held; err != nil {
		t.Errorf("the holder lost its lock: %v", err)
	}
}

func TestAWaiterBehindHoldersThatComeAndGoDoesNotTakeOver(t *testing.T) {
	setForTest(t, &credentialsLockBreakAfter, 300*time.Millisecond)
	setForTest(t, &credentialsLockHeartbeat, time.Hour)
	lockPath := filepath.Join(t.TempDir(), "credentials.lock")
	first := make(chan struct{})
	var signal sync.Once
	holders := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 6 && err == nil; i++ {
			err = WithCredentialConfigLock(t.Context(), lockPath, func(lock *CredentialConfigLock) error {
				if i == 0 {
					signal.Do(func() { close(first) })
				}
				time.Sleep(150 * time.Millisecond) //nolint:forbidigo // each hold lasts half of credentialsLockBreakAfter, so the six outlast it
				return lock.Confirm()
			})
		}
		holders <- err
	}()
	<-first

	var tookOver bool
	err := WithCredentialConfigLock(t.Context(), lockPath, func(lock *CredentialConfigLock) error {
		tookOver = lock.TookOver()
		return lock.Confirm()
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-holders; err != nil {
		t.Errorf("a holder lost its lock: %v", err)
	}
	if tookOver {
		t.Error("took over a lock that live holders passed between them")
	}
}

func TestAnUpdateWhoseLockWasTakenOverRunsAgainOverTheOtherSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials")
	lockPath, err := CredentialConfigLockPath(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = UpdateCredentialConfigAt(t.Context(), path, func(cfg *CredentialConfig) error {
		calls++
		if calls == 1 {
			// A waiter takes this lock over as left held, then saves first.
			if err := os.Remove(lockPath); err != nil {
				t.Fatal(err)
			}
			if err := UpdateCredentialConfigAt(t.Context(), path, func(cfg *CredentialConfig) error {
				return cfg.UpsertContext("theirs", "user:bob@example.com", "example.com", "org1", "pwt_theirs.key")
			}); err != nil {
				t.Fatal(err)
			}
		}
		return cfg.UpsertContext("mine", "user:alice@example.com", "example.com", "org1", "pwt_mine.key")
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("mutate ran %d times, want 2", calls)
	}
	cfg, err := LoadCredentialConfigFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mine", "theirs"} {
		if _, ok := cfg.Identities[name]; !ok {
			t.Errorf("context %s was lost", name)
		}
	}
}
