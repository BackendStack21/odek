package agent

import (
	"testing"

	"github.com/BackendStack21/odek/internal/events"
)

type eventContextCaptureTool struct {
	got events.Context
}

func (t *eventContextCaptureTool) Name() string        { return "capture_evctx" }
func (t *eventContextCaptureTool) Description() string { return "capture event context" }
func (t *eventContextCaptureTool) Schema() any         { return map[string]any{"type": "object"} }
func (t *eventContextCaptureTool) Call(string) (string, error) {
	return "ok", nil
}
func (t *eventContextCaptureTool) SetEventContext(c events.Context) {
	t.got = c
}

func TestAudit202612_ToolAdapterForwardsSetEventContext(t *testing.T) {
	inner := &eventContextCaptureTool{}
	wrapped := &toolAdapter{t: inner}
	want := events.Context{
		SessionID:    "sess-1",
		RootRunID:    "run-root",
		ParentRunID:  "run-parent",
		TurnID:       "turn-1",
		ParentTurnID: "turn-0",
	}
	wrapped.SetEventContext(want)
	if inner.got != want {
		t.Fatalf("toolAdapter did not forward SetEventContext: got %+v, want %+v", inner.got, want)
	}
}
