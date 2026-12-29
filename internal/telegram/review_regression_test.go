package telegram

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/danger"
)

func TestTelegramApproverForgedTrustOnDestructiveEditsAsDenied(t *testing.T) {
	var mu sync.Mutex
	var editedTexts []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"message_id": 99},
			})
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			if txt, _ := body["text"].(string); txt != "" {
				mu.Lock()
				editedTexts = append(editedTexts, txt)
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 99}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	bot := NewBot("test-token")
	bot.BaseURL = srv.URL
	a := NewTelegramApprover(bot, 100, 42)

	errCh := make(chan error, 1)
	go func() {
		errCh <- a.PromptCommand(danger.Destructive, "rm -rf /tmp/foo", "danger")
	}()

	// Poll with a bounded deadline so an early return cannot hang the test.
	deadline := time.Now().Add(2 * time.Second)
	var id string
	for id == "" && time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("PromptCommand returned before callback was delivered: %v", err)
		default:
		}
		a.mu.Lock()
		for k := range a.pending {
			id = k
		}
		a.mu.Unlock()
		if id == "" {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if id == "" {
		t.Fatal("timed out waiting for pending approval prompt")
	}

	outcome := a.resolveCallback(cbPrefixTrust+id, 42)
	if outcome != callbackTrustDisallowed {
		t.Fatalf("resolveCallback(trs:<destructive>) = %v, want callbackTrustDisallowed", outcome)
	}

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("forged trust on Destructive was approved; want denial")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PromptCommand to finish")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(editedTexts) == 0 {
		t.Fatal("expected EditMessageText to be called on forged trust callback")
	}
	sawDenied := false
	for _, txt := range editedTexts {
		if strings.Contains(txt, "Trusted") {
			t.Fatalf("edited chat message falsely reported Trusted: %q", txt)
		}
		if strings.Contains(txt, "Denied") {
			sawDenied = true
		}
	}
	if !sawDenied {
		t.Fatalf("expected edited chat message to report Denied, got %v", editedTexts)
	}
}

func TestTelegramApproverSetTrustAllDoesNotBypassDestructive(t *testing.T) {
	var prompted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			prompted.Store(true)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()

	bot := NewBot("test-token")
	bot.BaseURL = srv.URL
	a := NewTelegramApprover(bot, 100, 42)
	a.SetTrustAll(true)

	err := a.PromptCommand(danger.Destructive, "rm -rf /tmp/x", "danger")
	if err == nil {
		t.Fatal("SetTrustAll(true) bypassed Destructive approval")
	}
	if !prompted.Load() {
		t.Fatal("expected Destructive command to send an approval prompt instead of bypassing")
	}
}
