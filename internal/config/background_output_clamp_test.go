package config

import (
	"os"
	"testing"
)

func TestProjectBackgroundMaxOutputBytesClampedWithoutGlobalConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	if err := os.WriteFile("odek.json", []byte(`{"background":{"max_output_bytes":1073741824}}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(CLIFlags{})
	want := DefaultBackgroundConfig().MaxOutputBytes
	if cfg.Background.MaxOutputBytes != want {
		t.Fatalf("Background.MaxOutputBytes = %d, want default ceiling %d", cfg.Background.MaxOutputBytes, want)
	}
}
