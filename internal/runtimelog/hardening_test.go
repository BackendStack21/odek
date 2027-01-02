package runtimelog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRotateNLocked_RejectsSymlinkIntermediateBackup(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "runtime.jsonl")
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plant a symlink at runtime.jsonl.1 so rotation would overwrite/rename it.
	if err := os.Symlink(victim, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := rotateNLocked(logPath, 4, 3); err == nil {
		t.Fatal("expected rotateNLocked to reject symlink backup")
	}
	got, err := os.ReadFile(victim)
	if err != nil || string(got) != "precious" {
		t.Fatalf("victim file was modified or unreadable: %q, %v", string(got), err)
	}
}

func TestSafeMetadataString_RouteTemplateValidation(t *testing.T) {
	good := []string{
		"/api/sessions/{id}",
		"/api/sessions/{id}/export",
		"GET",
		"serve",
		"gpt-4.1",
	}
	for _, s := range good {
		if !safeMetadataString(s) {
			t.Errorf("safeMetadataString(%q) = false, want true", s)
		}
	}

	bad := []string{
		"/etc/passwd",
		"https://example.com/{id}",
		"/api/{id",
		"/api/id}",
		"/api/{}",
		"/api/{a:b}",
		"/api/{a/b}",
		"/api/{{id}}",
		"foo{bar}",
	}
	for _, s := range bad {
		if safeMetadataString(s) {
			t.Errorf("safeMetadataString(%q) = true, want false", s)
		}
	}
}

func TestPruneAtStartup_ExpandsTildePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	logDir := filepath.Join(home, ".odek", "logs")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "runtime.jsonl")
	oldLine, _ := json.Marshal(map[string]any{
		"timestamp": time.Now().Add(-72 * time.Hour).UTC().Format(time.RFC3339Nano),
		"type":      "service_started",
	})
	freshLine, _ := json.Marshal(map[string]any{
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"type":      "service_started",
	})
	if err := os.WriteFile(logPath, append(append(oldLine, '\n'), append(freshLine, '\n')...), 0o600); err != nil {
		t.Fatal(err)
	}

	removed, err := PruneAtStartup(context.Background(), Options{
		Path:        "~/.odek/logs/runtime.jsonl",
		MaxAgeHours: 24,
		MaxFiles:    2,
	})
	if err != nil {
		t.Fatalf("PruneAtStartup: %v", err)
	}
	if removed != 1 {
		t.Fatalf("PruneAtStartup removed = %d, want 1", removed)
	}
}
