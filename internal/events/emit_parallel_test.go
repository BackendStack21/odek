package events

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/redact"
)

// Redaction of large payloads must not run under the emitter mutex, so
// concurrent emitters scale across cores. An emitter is held up at the mutex
// here. A secret that is registered only then comes too late for it, unless
// redaction has yet to run.
func TestRED_Events_RedactionRunsOutsideLock(t *testing.T) {
	const early, late = "sk-0123456789abcdef0123456789abcdef", "registered-while-the-emitter-waits"
	t.Cleanup(redact.ResetSecrets)
	handler, got := collect()
	e := NewEmitter(handler, "run")

	e.mu.RLock()
	emitted := make(chan struct{})
	go func() {
		defer close(emitted)
		e.Emit(Event{Type: TypeToolCallCompleted, Data: map[string]any{"out": early + " " + late}})
	}()
	// There are no new readers as soon as a writer waits.
	for deadline := time.Now().Add(30 * time.Second); e.mu.TryRLock(); runtime.Gosched() {
		e.mu.RUnlock()
		if time.Now().After(deadline) {
			e.mu.RUnlock()
			t.Fatal("Emit does not get to the mutex")
		}
	}
	redact.RegisterSecret(late)
	e.mu.RUnlock()
	<-emitted
	e.Close()

	events := got()
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	out, _ := events[0].Data["out"].(string)
	if strings.Contains(out, early) {
		t.Errorf("not redacted: %q", out)
	}
	if !strings.Contains(out, late) {
		t.Errorf("redacted under the mutex: %q", out)
	}
}
