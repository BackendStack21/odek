package session

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BackendStack21/odek/internal/redact"
)

// Signed thinking blocks survive a JSON round trip and are deep-copied by
// CloneMessages.
func TestRED_RuntimeThinkingBlocksPersistAndClone(t *testing.T) {
	m := Message{Role: "assistant", ThinkingProvider: "anthropic", ThinkingBlocks: []ThinkingBlock{{Text: "a", Signature: "S1"}, {Redacted: "OPAQUE"}}}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.ThinkingProvider != "anthropic" || len(back.ThinkingBlocks) != 2 || back.ThinkingBlocks[1].Redacted != "OPAQUE" || back.ThinkingBlocks[0].Signature != "S1" {
		t.Fatalf("round trip lost blocks: %+v", back)
	}
	c := CloneMessages([]Message{m})
	c[0].ThinkingBlocks[0].Text = "changed"
	if m.ThinkingBlocks[0].Text != "a" {
		t.Fatal("CloneMessages shares the ThinkingBlocks slice")
	}
}

// A signed block whose text redaction altered can never be replayed; the
// whole signed reasoning is dropped on save, while untouched blocks persist.
func TestRED_RuntimeSaveDropsSignedThinkingWhenRedactionChangesIt(t *testing.T) {
	store := newTestStore(t)
	secret := "sk-live-1234567890abcdef1234567890abcdef"
	msgs := []Message{
		{Role: "system", Content: "s"},
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "a", ThinkingProvider: "anthropic",
			ThinkingBlocks: []ThinkingBlock{{Text: "key " + secret, Signature: "SIG"}}},
		{Role: "assistant", Content: "b", ThinkingProvider: "anthropic", ThinkingSignature: "SIG2",
			ReasoningContent: "key " + secret},
		{Role: "assistant", Content: "c", ThinkingProvider: "anthropic",
			ThinkingBlocks: []ThinkingBlock{{Text: "clean", Signature: "SIG3"}}},
	}
	sess, err := store.Create(msgs, "m", "t")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{2, 3} {
		m := loaded.Messages[i]
		if len(m.ThinkingBlocks) != 0 || m.ThinkingSignature != "" || m.ThinkingProvider != "" || strings.Contains(m.ReasoningContent, secret) {
			t.Fatalf("message %d kept unreplayable signed reasoning: %+v", i, m)
		}
	}
	if m := loaded.Messages[4]; len(m.ThinkingBlocks) != 1 || m.ThinkingBlocks[0].Signature != "SIG3" || m.ThinkingProvider != "anthropic" {
		t.Fatalf("clean block dropped: %+v", m)
	}
}

func TestReasoningDetails_PersistCloneAndRedactDrop(t *testing.T) {
	rawDetails := json.RawMessage(`[{"type":"reasoning.text","text":"step","signature":"S1"}]`)
	m := Message{Role: "assistant", Content: "ok", ReasoningDetails: rawDetails}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var back Message
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if string(back.ReasoningDetails) != string(rawDetails) {
		t.Fatalf("round trip lost reasoning_details: %s", back.ReasoningDetails)
	}
	cloned := CloneMessages([]Message{m})
	cloned[0].ReasoningDetails[0] = 'X'
	if m.ReasoningDetails[0] == 'X' {
		t.Fatal("CloneMessages shares the ReasoningDetails slice")
	}

	store := newTestStore(t)
	secret := "sk-live-1234567890abcdef1234567890abcdef"
	msgs := []Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "a", ReasoningDetails: json.RawMessage(`[{"type":"reasoning.text","text":"leak ` + secret + `","signature":"S1"}]`)},
		{Role: "assistant", Content: "b", ReasoningDetails: rawDetails},
	}
	sess, err := store.Create(msgs, "m", "t")
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Messages[1].ReasoningDetails) != 0 {
		t.Fatalf("secret-bearing reasoning_details survived save: %s", loaded.Messages[1].ReasoningDetails)
	}
	if string(loaded.Messages[2].ReasoningDetails) != string(rawDetails) {
		t.Fatalf("clean reasoning_details dropped: %s", loaded.Messages[2].ReasoningDetails)
	}

	// JSON-escaped secrets (e.g. \u0026 from json.Marshal) and malformed / null
	// ReasoningDetails must never leak secrets or abort session save.
	escapedSecret := "sk-live-abc&def<ghi>1234567890abcdef12345678"
	escapedDetails := json.RawMessage(`[{"type":"reasoning.text","text":"leak sk-live-abc\u0026def\u003cghi\u003e1234567890abcdef12345678","signature":"S2"}]`)
	// Register the secret value so the redactor knows it even with special chars.
	redact.RegisterSecret(escapedSecret)
	msgs2 := []Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "escaped", ReasoningDetails: escapedDetails},
		{Role: "assistant", Content: "null", ReasoningDetails: json.RawMessage(`null`)},
		{Role: "assistant", Content: "empty", ReasoningDetails: json.RawMessage(`[]`)},
		{Role: "assistant", Content: "bad", ReasoningDetails: json.RawMessage(`{not-json`)},
	}
	sess2, err := store.Create(msgs2, "m", "t")
	if err != nil {
		t.Fatalf("Create with escaped/invalid reasoning_details: %v", err)
	}
	loaded2, err := store.Load(sess2.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 4; i++ {
		if len(loaded2.Messages[i].ReasoningDetails) != 0 {
			t.Fatalf("message %d kept invalid/secret reasoning_details: %s", i, loaded2.Messages[i].ReasoningDetails)
		}
	}
}
