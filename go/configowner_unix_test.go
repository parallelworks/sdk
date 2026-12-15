//go:build unix

package parallelworks

import (
	"os"
	"path/filepath"
	"testing"
)

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("needs files a user other than root owns")
	}
}

func TestReplacementOwnerKeepsTheOwnerOfAFileItsDirectorysOwnerOwns(t *testing.T) {
	skipIfRoot(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	if uid, gid, ok := replacementOwner(0, root, "credentials"); !ok || uid != os.Getuid() || gid != os.Getgid() {
		t.Errorf("replacementOwner(root) = %d, %d, %v; want the file's owner", uid, gid, ok)
	}
	if _, _, ok := replacementOwner(os.Geteuid(), root, "credentials"); ok {
		t.Error("a process not run as root changed the owner")
	}
	if _, _, ok := replacementOwner(0, root, "missing"); ok {
		t.Error("a new file took an owner")
	}

	if err := os.Link(path, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := replacementOwner(0, root, "linked"); ok {
		t.Error("a hard-linked file kept its owner")
	}
	if err := os.Symlink(path, filepath.Join(dir, "symlink")); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := replacementOwner(0, root, "symlink"); ok {
		t.Error("a symlink kept its owner")
	}
}

func TestSudoWouldLockOutOfADirectoryAnotherUserOwns(t *testing.T) {
	skipIfRoot(t)
	dir := filepath.Join(t.TempDir(), "pw", "not-yet")
	if !sudoWouldLockOut(0, "alice", dir) {
		t.Error("root under sudo would write into a user's directory")
	}
	if sudoWouldLockOut(0, "", dir) {
		t.Error("a root session without sudo is not locking anyone out")
	}
	if sudoWouldLockOut(os.Geteuid(), "alice", dir) {
		t.Error("a process not run as root is not locking anyone out")
	}
	if sudoWouldLockOut(0, "alice", "/") {
		t.Error("root's own directory is root's to write")
	}
}
