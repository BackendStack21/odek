package permtest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestEnforce(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("enforced", func(t *testing.T) {
		Enforce(t)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "new"), nil, 0o600); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("writing to a read-only directory: %v", err)
		}
		if _, err := os.ReadFile(file); err != nil {
			t.Errorf("reading from it: %v", err)
		}
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := os.ReadFile(file); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("reading an unreadable file: %v", err)
		}
	})
	if os.Geteuid() == 0 {
		if _, err := os.ReadFile(file); err != nil {
			t.Errorf("root did not get its rights back: %v", err)
		}
	}
	_ = os.Chmod(dir, 0o700)
}
