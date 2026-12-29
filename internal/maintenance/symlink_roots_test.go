package maintenance

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweepRefusesSymlinkedRootDirs(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	oldTime := time.Now().Add(-30 * 24 * time.Hour)

	// Populate outside target with files matching artifacts, audit, and plans patterns.
	artDir := filepath.Join(outside, "sess-old")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(artDir, oldTime, oldTime)
	auditFile := filepath.Join(outside, "20250101-abcd1234.json")
	if err := os.WriteFile(auditFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(auditFile, oldTime, oldTime)
	planFile := filepath.Join(outside, "plan.md")
	if err := os.WriteFile(planFile, []byte("# plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(planFile, oldTime, oldTime)

	if err := os.MkdirAll(filepath.Join(home, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "artifacts")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "sessions", "audit")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, "plans")); err != nil {
		t.Fatal(err)
	}

	if plan, err := artifactsSweepPlan(home, 24*time.Hour); err == nil || len(plan) != 0 {
		t.Fatalf("artifactsSweepPlan followed symlink root: plan=%v err=%v", plan, err)
	}
	if n, err := sweepAudit(home, 1); err == nil || n != 0 {
		t.Fatalf("sweepAudit followed symlink root: n=%d err=%v", n, err)
	}
	if n, err := sweepPlans(home, 1); err == nil || n != 0 {
		t.Fatalf("sweepPlans followed symlink root: n=%d err=%v", n, err)
	}
	for _, p := range []string{artDir, auditFile, planFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("outside path %s was removed through symlink root: %v", p, err)
		}
	}
}

func TestSweepAuditAndSessionsRefuseIntermediateSessionsSymlink(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	oldTime := time.Now().Add(-30 * 24 * time.Hour)

	sessFile := filepath.Join(outside, "20250101-deadbeef.json")
	if err := os.WriteFile(sessFile, []byte(`{"id":"20250101-deadbeef","created_at":"2025-01-01T00:00:00Z","updated_at":"2025-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(sessFile, oldTime, oldTime)

	auditDir := filepath.Join(outside, "audit")
	if err := os.MkdirAll(auditDir, 0o700); err != nil {
		t.Fatal(err)
	}
	auditFile := filepath.Join(auditDir, "20250101-abcd1234.json")
	if err := os.WriteFile(auditFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(auditFile, oldTime, oldTime)

	if err := os.Symlink(outside, filepath.Join(home, "sessions")); err != nil {
		t.Fatal(err)
	}
	if n, err := sweepSessions(home, 1); err == nil || n != 0 {
		t.Fatalf("sweepSessions followed symlinked sessions dir: n=%d err=%v", n, err)
	}
	if n, err := sweepAudit(home, 1); err == nil || n != 0 {
		t.Fatalf("sweepAudit followed intermediate sessions symlink: n=%d err=%v", n, err)
	}
	for _, p := range []string{sessFile, auditFile} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("outside file %s was removed through symlinked sessions dir: %v", p, err)
		}
	}
}
