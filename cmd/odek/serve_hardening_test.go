package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/schedule"
	"github.com/BackendStack21/odek/internal/skills"
)

func TestWSApprover_TurnContextPreventsLatePromptBlockOrApproval(t *testing.T) {
	sent := 0
	a := newWSApprover(func(v any) error {
		sent++
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	a.SetTurnContext(ctx)
	cancel()
	a.Cancel() // re-arms cancel channel; turnCtx must still reject late prompts

	err := a.PromptCommand(danger.Destructive, "rm -rf /", "test")
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("PromptCommand on cancelled turn = %v, want cancelled", err)
	}
	if sent != 0 {
		t.Fatalf("PromptCommand emitted %d phantom requests after turn cancel", sent)
	}
	if _, err := a.PromptClarify("confirm?"); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("PromptClarify on cancelled turn = %v, want cancelled", err)
	}
	if sent != 0 {
		t.Fatalf("PromptClarify emitted %d phantom requests after turn cancel", sent)
	}
}

func TestReadSkillFileSafe_RejectsSymlinkAndOversizedFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(target, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "SKILL.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readSkillFileSafe(link); err == nil {
		t.Fatal("readSkillFileSafe accepted symlink, want error")
	}

	big := filepath.Join(dir, "BIG.md")
	if err := os.WriteFile(big, make([]byte, skills.MaxSkillFileBytes+16), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSkillFileSafe(big); err == nil {
		t.Fatal("readSkillFileSafe accepted oversized skill file, want error")
	}
}

func TestExactLocalOrigin_HTTPSDefaultPortAndStrictValidation(t *testing.T) {
	if err := exactLocalOrigin("https://localhost", "localhost"); err != nil {
		t.Errorf("https://localhost against Host localhost failed: %v", err)
	}
	if err := exactLocalOrigin("https://localhost", "localhost:443"); err != nil {
		t.Errorf("https://localhost against Host localhost:443 failed: %v", err)
	}
	if err := exactLocalOrigin("http://localhost:8080", "localhost:8080"); err != nil {
		t.Errorf("http://localhost:8080 failed: %v", err)
	}
	for _, bad := range []string{
		"javascript://localhost",
		"file://localhost",
		"http://user@localhost:8080",
		"http://localhost:8080/path?x=1",
		"https://localhost:8443",
	} {
		if err := exactLocalOrigin(bad, "localhost:8080"); err == nil {
			t.Errorf("exactLocalOrigin(%q, localhost:8080) = nil, want error", bad)
		}
	}
}

func TestClientIPAndIsTrustedProxy_IPv6CanonicalAndMultiHop(t *testing.T) {
	trusted := []string{"127.0.0.1", "10.0.0.1"}
	if !isTrustedProxy("::ffff:127.0.0.1", trusted) {
		t.Error("isTrustedProxy failed to match IPv4-mapped IPv6 ::ffff:127.0.0.1 against 127.0.0.1")
	}
	if !isTrustedProxy("0:0:0:0:0:0:0:1", []string{"::1"}) {
		t.Error("isTrustedProxy failed to match non-canonical IPv6 loopback against ::1")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "[::ffff:127.0.0.1]:12345"
	req.Header.Set("X-Forwarded-For", "198.51.100.9, 203.0.113.7, 10.0.0.1")
	if got := clientIP(req, trusted); got != "203.0.113.7" {
		t.Errorf("clientIP multi-hop = %q, want 203.0.113.7", got)
	}
}

func TestProviderFailureSummaryAndSendTurnFailure_RedactSecrets(t *testing.T) {
	secret := "sk-ant-api03-1234567890abcdef1234567890abcdef"
	err := errors.New("upstream failed with key " + secret + "\x1b[31m")
	summary := providerFailureSummary(err)
	if strings.Contains(summary, secret) || strings.Contains(summary, "\x1b") {
		t.Errorf("providerFailureSummary leaked secret or control char: %q", summary)
	}
	var gotFrame map[string]any
	sendTurnFailure(func(m map[string]any) { gotFrame = m }, err)
	msg, _ := gotFrame["message"].(string)
	if strings.Contains(msg, secret) {
		t.Errorf("sendTurnFailure leaked secret: %q", msg)
	}
}

func TestDeleteBrowserSession_ClearsMemoryEvenOnDiskError(t *testing.T) {
	workspace := t.TempDir()
	// Replace .odek-artifacts with a symlink so openUploadRoot fails.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(workspace, ".odek-artifacts")); err != nil {
		t.Fatal(err)
	}
	sid := "sess_hardening_cleanup_1"
	browserUploads.Lock()
	browserUploads.entries["u1"] = browserUpload{sessionID: sid, workspace: workspace, path: filepath.Join(workspace, "x"), size: 10, created: time.Now()}
	browserUploads.Unlock()
	browserArtifacts.Lock()
	browserArtifacts.entries["a1"] = browserArtifact{SessionID: sid, data: []byte("preview")}
	browserArtifacts.bytes += len("preview")
	browserArtifacts.Unlock()

	if err := deleteBrowserSession(workspace, sid); err == nil {
		t.Fatal("expected disk error when .odek-artifacts is a symlink")
	}
	browserUploads.Lock()
	_, uploadRemains := browserUploads.entries["u1"]
	browserUploads.Unlock()
	browserArtifacts.Lock()
	_, artRemains := browserArtifacts.entries["a1"]
	browserArtifacts.Unlock()
	if uploadRemains || artRemains {
		t.Fatalf("in-memory session state leaked after disk error: uploadRemains=%v artRemains=%v", uploadRemains, artRemains)
	}
}

func TestSaveSchedule_DoesNotResurrectDeletedJob(t *testing.T) {
	store, err := schedule.NewStoreAt(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	added, err := store.Add(schedule.Job{Name: "hourly", Cron: "0 * * * *", Task: "echo hi", Deliver: schedule.Delivery{Kind: schedule.DeliverLog}, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Remove(added.ID); err != nil {
		t.Fatal(err)
	}
	_, err = saveSchedule(store, added.ID, schedule.Job{Name: "updated", Cron: "0 * * * *", Task: "echo hi", Deliver: schedule.Delivery{Kind: schedule.DeliverLog}, Enabled: true})
	if !errors.Is(err, errScheduleNotFound) {
		t.Fatalf("saveSchedule on deleted job = %v, want errScheduleNotFound", err)
	}
	if _, found, err := store.Get(added.ID); err != nil || found {
		t.Fatalf("deleted schedule was resurrected: found=%v err=%v", found, err)
	}
}
