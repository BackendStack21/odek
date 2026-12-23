package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAudit202612_ProjectCannotRaiseMaxIterOrBackgroundMaxJobs(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Chdir(dir)

	globalDir := filepath.Join(dir, ".odek")
	if err := os.MkdirAll(globalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(globalDir, "config.json"), []byte(`{"max_iterations": 25}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "odek.json"), []byte(`{
		"max_iterations": 100000,
		"background": {"max_jobs": 50000}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig(CLIFlags{})
	if cfg.MaxIter != 25 {
		t.Errorf("MaxIter = %d, want 25 (clamped to global)", cfg.MaxIter)
	}
	if cfg.Background.MaxJobs != DefaultBackgroundConfig().MaxJobs {
		t.Errorf("Background.MaxJobs = %d, want %d (clamped to default when global unset)", cfg.Background.MaxJobs, DefaultBackgroundConfig().MaxJobs)
	}
}
