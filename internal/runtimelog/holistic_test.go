package runtimelog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestPruneAtStartupZeroMaxAgeMissingDirSucceeds(t *testing.T) {
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	logPath := filepath.Join(missingDir, "runtime.log")
	n, err := PruneAtStartup(context.Background(), Options{
		Path:        logPath,
		MaxAgeHours: 0,
		MaxFiles:    5,
	})
	if err != nil {
		t.Fatalf("PruneAtStartup with MaxAgeHours=0 on missing dir failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("removed = %d, want 0", n)
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected missingDir to remain absent, stat err = %v", statErr)
	}
}
