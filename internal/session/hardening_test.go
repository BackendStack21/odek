package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/redact"
)

func TestRedactBoundary_ReRedactsOnNewSecretGenerationAndToolCallMutation(t *testing.T) {
	store, err := NewStoreWithDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const secret = "ODEK_CUSTOM_DYNAMIC_SECRET_9988776655"
	var tc ToolCall
	tc.ID = "tc1"
	tc.Function.Name = "shell"
	tc.Function.Arguments = `{"command":"echo ` + secret + `"}`
	sess, err := store.Create([]Message{
		{Role: "user", Content: "first turn"},
		{
			Role:      "assistant",
			Content:   "calling tool",
			ToolCalls: []ToolCall{tc},
		},
	}, "test-model", "test")
	if err != nil {
		t.Fatal(err)
	}

	// Register a new secret AFTER the first save (advancing redact.Generation()).
	redact.RegisterSecret(secret)

	// Re-save with an appended message; boundary must invalidate and redact
	// the newly registered secret in the earlier message's ToolCalls.
	sess.Messages = append(sess.Messages, Message{Role: "user", Content: "second turn"})
	if err := store.Save(sess); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(store.dir, sess.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("newly registered secret persisted unredacted below RedactBoundary")
	}
}

func TestRemoveRunLock_DoesNotCreateFileWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStoreWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	store.removeRunLock("20260101-abcdef01")
	if _, err := os.Lstat(filepath.Join(dir, ".20260101-abcdef01.run.lock")); !os.IsNotExist(err) {
		t.Fatalf("removeRunLock created a lock file when none existed: err=%v", err)
	}
}
