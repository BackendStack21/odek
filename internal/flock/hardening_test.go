//go:build unix

package flock

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLockAndTryLock_RejectSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "lock.link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if release, err := Lock(link); err == nil {
		release()
		t.Fatal("Lock followed symlink")
	}
	if release, err := TryLock(link); err == nil {
		release()
		t.Fatal("TryLock followed symlink")
	}
}
