package session

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Message is the persistable conversation record. The JSON shape is the v1
// OpenAI-compatible form (nested tool_calls[].function) so existing
// ~/.odek/sessions files load without a rewrite. ThinkingSignature is
// additive and omitted when empty.
//
// The SDK's Message is used only at the HTTP call boundary
// (internal/llmclient). Do not persist SDK types — they have no json tags.
type Message struct {
	// ID and TurnID identify durable records independently of model-context
	// offsets. They are persistence metadata and are not sent to providers.
	ID     string `json:"id,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
	// PrincipalPrompt preserves browser-authored input before resource expansion.
	// It is persistence metadata and never sent to providers; nil denotes older records.
	PrincipalPrompt *string `json:"principal_prompt,omitempty"`
	// ToolOutcome is execution metadata; it is never sent to the model.
	ToolOutcome string `json:"tool_outcome,omitempty"`
	// Superseded marks an assistant reply produced as a final answer and then
	// replaced when the loop asked the model again (completion nudge or
	// verification retry), whether or not it was streamed live.
	// SupersededReason names which. Replay clients fold these drafts; the
	// fields are never sent to providers.
	Superseded        bool       `json:"superseded,omitempty"`
	SupersededReason  string     `json:"superseded_reason,omitempty"`
	Role              string     `json:"role"`
	Content           string     `json:"content"`
	Name              string     `json:"name,omitempty"`
	ToolCallID        string     `json:"tool_call_id,omitempty"`
	ToolCalls         []ToolCall `json:"tool_calls,omitempty"`
	ReasoningContent  string     `json:"reasoning_content,omitempty"`
	ThinkingSignature string     `json:"thinking_signature,omitempty"`
	// ThinkingBlocks are the provider-signed reasoning segments (Anthropic
	// thinking and redacted_thinking blocks, Responses reasoning items) of an
	// assistant turn, in order. ThinkingProvider names the API format that
	// produced and signed them; they are replayed only to that format.
	ThinkingBlocks   []ThinkingBlock `json:"thinking_blocks,omitempty"`
	ThinkingProvider string          `json:"thinking_provider,omitempty"`
	// ReasoningDetails preserves OpenRouter's opaque reasoning_details array
	// verbatim for tool-loop replay on providers using Quirks.ReasoningObject.
	ReasoningDetails json.RawMessage `json:"reasoning_details,omitempty"`
	CacheControl     *CacheControl   `json:"cache_control,omitempty"`
}

// ThinkingBlock is one provider-signed reasoning segment, persisted verbatim.
type ThinkingBlock struct {
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
	Redacted  string `json:"redacted,omitempty"`
}

// CacheControl is a leftover Anthropic marker from v1 transcripts. It is
// stored if present but never sent on OpenAI-format providers.
type CacheControl struct {
	Type string `json:"type"`
}

// ToolCall is a persistable tool invocation (OpenAI nested function shape).
type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// UnmarshalJSON accepts v1 nested tool_calls and a flat v2 shape
// ({id,name,arguments}) so a future writer cannot break Load.
func (t *ToolCall) UnmarshalJSON(data []byte) error {
	var v1 struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Function  *struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal(data, &v1); err != nil {
		return err
	}
	t.ID = v1.ID
	t.Type = v1.Type
	if t.Type == "" {
		t.Type = "function"
	}
	if v1.Function != nil {
		t.Function.Name = v1.Function.Name
		t.Function.Arguments = v1.Function.Arguments
		return nil
	}
	t.Function.Name = v1.Name
	t.Function.Arguments = v1.Arguments
	return nil
}

// NormalizeReasoningDetails validates raw as a non-empty JSON array and
// returns a cloned copy. Malformed JSON, JSON null, empty arrays ("[]"), and
// non-array values normalize to nil so neither persistence nor SDK replay sees
// invalid or null reasoning_details.
func NormalizeReasoningDetails(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' || !json.Valid(trimmed) {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || len(items) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), trimmed...)
}

// ToolName returns the function name for a tool-result row. v1 stored it
// in Name; Gemini (and the SDK) need ToolName at the call boundary.
func (m Message) ToolName() string {
	if m.Name != "" {
		return m.Name
	}
	return ""
}

// CloneMessages returns a deep copy of msgs. The slice and each
// ToolCalls / CacheControl pointer are unique so a persist callback can
// hold the snapshot while the loop mutates the live history.
func CloneMessages(msgs []Message) []Message {
	if msgs == nil {
		return nil
	}
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		out[i] = m
		if m.PrincipalPrompt != nil {
			prompt := *m.PrincipalPrompt
			out[i].PrincipalPrompt = &prompt
		}
		if len(m.ToolCalls) > 0 {
			tc := make([]ToolCall, len(m.ToolCalls))
			copy(tc, m.ToolCalls)
			out[i].ToolCalls = tc
		}
		if len(m.ThinkingBlocks) > 0 {
			out[i].ThinkingBlocks = append([]ThinkingBlock(nil), m.ThinkingBlocks...)
		}
		if len(m.ReasoningDetails) > 0 {
			out[i].ReasoningDetails = append(json.RawMessage(nil), m.ReasoningDetails...)
		}
		if m.CacheControl != nil {
			cc := *m.CacheControl
			out[i].CacheControl = &cc
		}
	}
	return out
}

// UnknownRole reports whether the role is outside the canonical set.
func UnknownRole(role string) bool {
	switch strings.ToLower(role) {
	case "system", "user", "assistant", "tool":
		return false
	default:
		return true
	}
}

// ReturnAfterBreakName marks the synthetic user-role message that carries the
// "where you left off" summary injected on session resume. Like background
// notices, it is derived context, never the principal's input or a turn.
const ReturnAfterBreakName = "return-after-break"

// TurnAbortNoteName marks the assistant-role note the serve surface appends
// when a turn fails or is cancelled ("[Turn aborted: …]"). The name is
// persistence metadata: replies the model writes never carry it, and it is
// not sent to providers, so a client can tell the server's note from model
// text in the same format.
const TurnAbortNoteName = "turn-abort"

// IsSyntheticUserName reports whether a user-role message with this Name was
// injected by the runtime (background notices and wakes, return-after-break)
// rather than typed by the principal. Hooks that key on the principal's
// latest input skip these.
func IsSyntheticUserName(name string) bool {
	return strings.HasPrefix(name, "bg-") || name == ReturnAfterBreakName
}

// IsNoticeUserName reports whether a user-role message with this Name is a
// notice that never opens a turn of its own: a drained background notice or
// the return-after-break summary. A bg-wake message, by contrast, opens a
// system-initiated turn.
func IsNoticeUserName(name string) bool {
	return name == "bg-notice" || name == ReturnAfterBreakName
}
