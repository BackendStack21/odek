//go:build unix

package skills

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestScanDirSkipsFIFOWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "fifo-skill")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(skillDir, "SKILL.md")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = scanDir(root)
		_ = scanDirCached(root, map[string]time.Time{}, map[string]cachedSkill{})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("skill scan blocked on FIFO SKILL.md")
	}
}
