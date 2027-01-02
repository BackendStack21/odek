package telegram

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/session"
)

func TestCheckChatMediaScope_OtherChatSubdirWithMatchingTagDenied(t *testing.T) {
	mediaDir := filepath.Join(t.TempDir(), "media")
	otherChatFile := filepath.Join(mediaDir, "chat222", "doc_chat111_secret.pdf")
	if err := checkChatMediaScope(otherChatFile, mediaDir, 111); err == nil {
		t.Fatalf("expected error for file in another chat's subdirectory with matching tag, got nil")
	}

	topLevelOwn := filepath.Join(mediaDir, "doc_chat111_ok.pdf")
	if err := checkChatMediaScope(topLevelOwn, mediaDir, 111); err != nil {
		t.Fatalf("expected top-level tagged media file to be allowed, got: %v", err)
	}
}

func TestChatMediaSkipper_SymlinkToOtherChatMediaSkipped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	mediaDir := filepath.Join(home, ".odek", "media")
	otherDir := filepath.Join(mediaDir, "chat222")
	ownDir := filepath.Join(mediaDir, "chat111")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ownDir, 0o700); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(otherDir, "secret.txt")
	ownFile := filepath.Join(ownDir, "mine.txt")
	if err := os.WriteFile(otherFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ownFile, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	linkOther := filepath.Join(outsideDir, "alias_other.txt")
	linkOwn := filepath.Join(outsideDir, "alias_own.txt")
	if err := os.Symlink(otherFile, linkOther); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ownFile, linkOwn); err != nil {
		t.Fatal(err)
	}

	skip := ChatMediaSkipper(111)
	if !skip(linkOther) {
		t.Fatalf("expected symlink to another chat's media to be skipped")
	}
	if skip(linkOwn) {
		t.Fatalf("expected symlink to own chat's media to be allowed")
	}
}

func TestClampPruneDays_BoundsAndOverflowSafety(t *testing.T) {
	if got := clampPruneDays(0); got != 30 {
		t.Fatalf("clampPruneDays(0) = %d, want 30", got)
	}
	if got := clampPruneDays(-5); got != 30 {
		t.Fatalf("clampPruneDays(-5) = %d, want 30", got)
	}
	if got := clampPruneDays(10_000_000); got != maxTelegramPruneDays {
		t.Fatalf("clampPruneDays(10_000_000) = %d, want %d", got, maxTelegramPruneDays)
	}
	if got := clampPruneDays(14); got != 14 {
		t.Fatalf("clampPruneDays(14) = %d, want 14", got)
	}
}

func TestPruneSessions_PreservesPinnedAndLeasedAndBumpsGeneration(t *testing.T) {
	dir := t.TempDir()
	store, err := session.NewStoreWithDir(dir)
	if err != nil {
		t.Fatalf("NewStoreWithDir: %v", err)
	}
	sm := NewSessionManager(store, time.Hour)
	const chatID int64 = 4242

	oldTime := time.Now().Add(-60 * 24 * time.Hour).UTC()
	writeOldSession := func(id string, pinned bool) {
		t.Helper()
		s := &session.Session{
			ID:        id,
			CreatedAt: oldTime,
			UpdatedAt: oldTime,
			Pinned:    pinned,
			Messages:  []session.Message{{Role: "user", Content: "hi"}},
		}
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("marshal %s: %v", id, err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
			t.Fatalf("write %s: %v", id, err)
		}
	}

	activeID := "tg-4242-active01"
	pinnedID := "tg-4242-pinned01"
	leasedID := "tg-4242-leased01"
	writeOldSession(activeID, false)
	writeOldSession(pinnedID, true)
	writeOldSession(leasedID, false)

	// Mark activeID as the cached active session for chatID.
	sm.Mu.Lock()
	sm.Cache[chatID] = &ChatSession{SessionID: activeID}
	sm.gens = map[int64]uint64{chatID: 7}
	sm.Mu.Unlock()

	release, err := store.AcquireExecution(context.Background(), leasedID)
	if err != nil {
		t.Fatalf("AcquireExecution: %v", err)
	}
	defer release()

	removed, err := sm.PruneSessions(chatID, 30)
	if err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}
	if removed != 1 {
		t.Fatalf("PruneSessions removed = %d, want 1 (only unpinned, unleased active session)", removed)
	}
	if _, err := store.Load(pinnedID); err != nil {
		t.Fatalf("pinned session was pruned: %v", err)
	}
	if _, err := store.Load(leasedID); err != nil {
		t.Fatalf("execution-leased session was pruned: %v", err)
	}
	if _, err := store.Load(activeID); err == nil {
		t.Fatalf("expected old unpinned active session to be pruned")
	}

	sm.Mu.Lock()
	_, stillCached := sm.Cache[chatID]
	gen := sm.gens[chatID]
	sm.Mu.Unlock()
	if stillCached {
		t.Fatal("pruned active session remained in sm.Cache")
	}
	if gen != 8 {
		t.Fatalf("sm.gens[%d] = %d, want 8", chatID, gen)
	}
}

func TestReadPlanFileAndPreview_RejectSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.md")
	if err := os.WriteFile(target, []byte("# Plan\nstep 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.md")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readPlanFile(link); err == nil {
		t.Fatal("expected readPlanFile to reject symlink")
	}
	if _, err := readPlanPreview(link, 80); err == nil {
		t.Fatal("expected readPlanPreview to reject symlink")
	}
	data, err := readPlanFile(target)
	if err != nil || string(data) != "# Plan\nstep 1\n" {
		t.Fatalf("readPlanFile(regular) = (%q, %v), want content", string(data), err)
	}
}
