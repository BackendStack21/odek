package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/session"
)

func TestTelegramApproverConcurrentCancelAndCancelledTrust(t *testing.T) {
	a := NewTelegramApprover(nil, 100, 42)
	a.mu.Lock()
	a.trusted[danger.CodeExecution] = true
	a.mu.Unlock()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.Cancel()
		}()
	}
	wg.Wait()

	// After Cancel(), even a previously trusted class must be denied instead of auto-approved.
	if err := a.PromptCommand(danger.CodeExecution, "echo hi", "desc"); err == nil {
		t.Fatal("cancelled approver auto-approved a cached trusted class")
	}
}

func TestPruneSessionsEvictsActiveSessionFromCache(t *testing.T) {
	store, err := session.NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sm := NewSessionManager(store, time.Hour)
	const chatID int64 = 777
	cs, err := sm.GetOrCreate(chatID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sm.Save(chatID, []session.Message{{Role: "user", Content: "hi"}}); err != nil {
		t.Fatal(err)
	}
	// Backdate the stored session so PruneSessions deletes it.
	sess, err := store.Load(cs.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	sess.UpdatedAt = time.Now().Add(-10 * 24 * time.Hour)
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}

	removed, err := sm.PruneSessions(chatID, 1)
	if err != nil {
		t.Fatalf("PruneSessions: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	sm.Mu.Lock()
	_, stillCached := sm.Cache[chatID]
	sm.Mu.Unlock()
	if stillCached {
		t.Fatal("PruneSessions deleted active session from disk but left stale entry in sm.Cache")
	}
}

func TestFallbackTransportTestEndpointsProbesEachDirectly(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer dead.Close()
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer live.Close()

	ft, err := NewFallbackTransport([]string{live.URL})
	if err != nil {
		t.Fatal(err)
	}
	ft.PrimaryURL = dead.URL
	res := ft.TestEndpoints()
	if !strings.HasPrefix(res[dead.URL], "error:") {
		t.Fatalf("dead endpoint falsely reported %q (masked by fallback)", res[dead.URL])
	}
	if res[live.URL] != "ok" {
		t.Fatalf("live endpoint reported %q, want ok", res[live.URL])
	}
}

func TestHandleCallbackStaleApprovalWithoutApprover(t *testing.T) {
	var answers []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") {
			var body struct {
				Text string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			answers = append(answers, body.Text)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	}))
	defer srv.Close()

	bot := NewBot("tok")
	bot.BaseURL = srv.URL
	h := NewHandler(bot)
	h.Config.AllowedChats = []int64{100}
	leaked := false
	h.OnCallbackQuery = func(chatID int64, data string, userID int64) (string, error) {
		leaked = true
		return "", nil
	}

	h.handleCallback(&CallbackQuery{
		ID:      "cb1",
		From:    &User{ID: 42},
		Message: &Message{Chat: &Chat{ID: 100}},
		Data:    cbPrefixApprove + "expired-id",
	})
	if leaked {
		t.Fatal("stale approval callback leaked into OnCallbackQuery when no approver was registered")
	}
	if len(answers) != 1 || !strings.Contains(answers[0], "no longer pending") {
		t.Fatalf("answers = %q, want expired toast", answers)
	}
}
