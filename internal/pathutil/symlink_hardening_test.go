package pathutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveDirSymlinks_DanglingAncestorAndLoopFailClosed(t *testing.T) {
	root := t.TempDir()

	// 1. Dangling ancestor symlink pointing outside root must NOT resolve inside root.
	dangling := filepath.Join(root, "escape")
	if err := os.Symlink("/etc/nonexistent-odek-target", dangling); err != nil {
		t.Fatal(err)
	}
	if WithinRoot(root, filepath.Join(dangling, "sub")) {
		t.Fatal("WithinRoot accepted path through dangling symlink pointing outside root")
	}

	// 2. Symlink loop inside root must fail closed.
	a := filepath.Join(root, "loopA")
	b := filepath.Join(root, "loopB")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	if WithinRoot(root, filepath.Join(a, "file")) {
		t.Fatal("WithinRoot accepted symlink loop path")
	}
}
