package loop

import (
	"testing"

	"github.com/BackendStack21/odek/internal/session"
)

func TestRED_RuntimeStripOldReasoningClearsThinkingBlocks(t *testing.T) {
	msgs := []session.Message{
		{Role: "assistant", ThinkingProvider: "anthropic", ThinkingBlocks: []session.ThinkingBlock{{Redacted: "x"}}},
		{Role: "assistant", ThinkingProvider: "anthropic", ThinkingBlocks: []session.ThinkingBlock{{Redacted: "y"}}},
	}
	stripOldReasoning(msgs, 1)
	if len(msgs[0].ThinkingBlocks) != 0 || msgs[0].ThinkingProvider != "" {
		t.Fatalf("old blocks kept: %+v", msgs[0])
	}
	if len(msgs[1].ThinkingBlocks) != 1 {
		t.Fatalf("newest blocks dropped: %+v", msgs[1])
	}
}

func TestStripOldReasoning_ClearsReasoningDetails(t *testing.T) {
	msgs := []session.Message{
		{Role: "assistant", ReasoningDetails: []byte(`[{"type":"reasoning.text","text":"old"}]`)},
		{Role: "assistant", ReasoningDetails: []byte(`[{"type":"reasoning.text","text":"new"}]`)},
	}
	stripOldReasoning(msgs, 1)
	if len(msgs[0].ReasoningDetails) != 0 {
		t.Fatalf("old reasoning_details kept: %s", msgs[0].ReasoningDetails)
	}
	if len(msgs[1].ReasoningDetails) == 0 {
		t.Fatalf("newest reasoning_details dropped")
	}
}

func TestEstimateMessages_CountsReasoningDetails(t *testing.T) {
	base := estimateMessages([]session.Message{{Role: "assistant", Content: "ok"}})
	withDetails := estimateMessages([]session.Message{{
		Role:             "assistant",
		Content:          "ok",
		ReasoningDetails: []byte(`[{"type":"reasoning.encrypted","data":"` + string(make([]byte, 400)) + `"}]`),
	}})
	if withDetails-base < 100 {
		t.Fatalf("estimateMessages delta = %d, want >= 100 for encrypted reasoning_details", withDetails-base)
	}
}
