package telegram

import (
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/session"
)

func TestAudit202612_GetOrCreateClearsArchivedMarker(t *testing.T) {
	store, err := session.NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(store, time.Hour)
	const chatID int64 = 4242

	if _, err := sm.GetOrCreate(chatID); err != nil {
		t.Fatalf("GetOrCreate: %v", err)
	}
	// Simulate cache eviction (e.g. TTL expiry) before SaveNoIndex.
	sm.Mu.Lock()
	delete(sm.Cache, chatID)
	sm.Mu.Unlock()

	msgs := []session.Message{{Role: "user", Content: "checkpoint me"}}
	if err := sm.SaveNoIndex(chatID, msgs); err != nil {
		t.Fatalf("SaveNoIndex: %v", err)
	}
	loaded, err := sm.Load(chatID)
	if err != nil || loaded == nil {
		t.Fatalf("expected checkpointed session to be persisted after GetOrCreate, got loaded=%v err=%v", loaded, err)
	}
	if len(loaded.Messages) != 1 || loaded.Messages[0].Content != "checkpoint me" {
		t.Fatalf("unexpected persisted messages: %+v", loaded.Messages)
	}
}
