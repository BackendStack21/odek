package llmclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	sdk "github.com/BackendStack21/go-llm-sdk"
	"github.com/BackendStack21/odek/internal/session"
)

func quirksEqual(got, want sdk.Quirks) bool {
	return reflect.DeepEqual(got, want)
}

func mustProvider(t *testing.T, s *sdk.SDK, id string) *sdk.Provider {
	t.Helper()
	p, err := s.Provider(id)
	if err != nil {
		t.Fatalf("provider %s: %v", id, err)
	}
	return p
}

// Custom (non built-in) providers registered through NewSDK must receive
// per-format default quirks. Zero quirks silently drop ChatRequest.Thinking
// on OpenAI-format gateways (LiteLLM, vLLM), so reasoning tokens never come back.
func TestNewSDK_DefaultQuirksForCustomProviders(t *testing.T) {
	s, err := NewSDK(Options{
		Provider: "litellm",
		Model:    "gpt-5.6-luna",
		// Selected-provider overlay (APIKey/BaseURL) is the production
		// odek.New path; quirks applied in the Providers loop must survive it.
		APIKey:  "overlay-key",
		BaseURL: "http://localhost:4000/v1",
		Providers: map[string]ProviderOverride{
			"litellm":   {APIKey: "k", BaseURL: "http://localhost:4000/v1", Format: "openai"},
			"my-anth":   {APIKey: "k", BaseURL: "https://proxy.example/anthropic", Format: "anthropic"},
			"my-gem":    {APIKey: "k", BaseURL: "https://proxy.example/gemini", Format: "gemini"},
			"legacy-ov": {APIKey: "k", BaseURL: "http://localhost:9999/v1"}, // no format → openai default
		},
	})
	if err != nil {
		t.Fatalf("NewSDK: %v", err)
	}
	for id, want := range map[string]sdk.Quirks{
		// OpenAI-format custom gateways: ReasoningEffort alone is not enough —
		// gateways that require an explicit opt-in also need include_reasoning
		// or they return no reasoning at all.
		"litellm":   {ReasoningEffort: true, IncludeReasoning: true},
		"my-anth":   {ThinkingObject: true, AnthropicVersion: "2023-06-01"},
		"my-gem":    {},
		"legacy-ov": {ReasoningEffort: true, IncludeReasoning: true},
	} {
		got := mustProvider(t, s, id).Config().Quirks
		if !quirksEqual(got, want) {
			t.Fatalf("%s quirks = %+v, want %+v", id, got, want)
		}
	}
	litellm := mustProvider(t, s, "litellm").Config()
	if litellm.APIKey != "overlay-key" {
		t.Fatalf("selected-provider overlay API key = %q, want overlay-key", litellm.APIKey)
	}
}

// A built-in id keeps its registry quirks when re-registered. openai's
// registry quirks match the OpenAI-format default, so this table includes
// deepseek/kimi/zai whose registry flags differ — those would change if
// format defaults leaked onto built-ins.
func TestNewSDK_BuiltInQuirksUntouched(t *testing.T) {
	ids := []string{"openai", "deepseek", "zai", "kimi", "anthropic", "gemini", "openrouter"}
	providers := make(map[string]ProviderOverride, len(ids))
	for _, id := range ids {
		providers[id] = ProviderOverride{APIKey: "k"}
	}
	// Existing configs that explicitly kept format/base_url on openrouter
	// must still retain the built-in OpenRouter registry quirks.
	providers["openrouter"] = ProviderOverride{
		APIKey:  "k",
		Format:  "openai",
		BaseURL: "https://openrouter.ai/api/v1",
	}
	s, err := NewSDK(Options{
		Provider:  "openai",
		Model:     "gpt-5",
		APIKey:    "overlay-key",
		Providers: providers,
	})
	if err != nil {
		t.Fatalf("NewSDK: %v", err)
	}
	fresh := sdk.New()
	for _, id := range ids {
		got := mustProvider(t, s, id).Config().Quirks
		want := mustProvider(t, fresh, id).Config().Quirks
		if !quirksEqual(got, want) {
			t.Errorf("%s quirks = %+v, want registry %+v", id, got, want)
		}
	}
}

func TestIsBuiltinProviderID_MatchesSDKRegistry(t *testing.T) {
	fresh := sdk.New()
	for _, id := range []string{"openai", "gemini", "deepseek", "zai", "kimi", "anthropic", "openrouter"} {
		if _, err := fresh.Provider(id); err != nil {
			t.Fatalf("SDK registry missing %s: %v", id, err)
		}
		if !isBuiltinProviderID(id) {
			t.Errorf("%s should be treated as built-in", id)
		}
	}
	for _, id := range []string{"litellm", "legacy", "local"} {
		if isBuiltinProviderID(id) {
			t.Errorf("%s must not be treated as built-in", id)
		}
	}
}

func TestOpenRouter_BuiltInReasoningDetailsRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			io.WriteString(w, `{"id":"c1","model":"anthropic/claude","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_details":[{"type":"reasoning.text","text":"step one","signature":"sig-1234567890"}],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
			return
		}
		io.WriteString(w, `{"id":"c2","model":"anthropic/claude","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":15,"completion_tokens":3}}`)
	}))
	t.Cleanup(srv.Close)

	c, err := Dial("openrouter", "anthropic/claude", "sk-or-test", srv.URL)
	if err != nil {
		t.Fatalf("Dial openrouter: %v", err)
	}
	c.Thinking = "medium"
	msgs := []session.Message{{Role: "user", Content: "go"}}
	res, err := c.Call(context.Background(), msgs, nil)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if !strings.Contains(string(res.ReasoningDetails), "sig-1234567890") {
		t.Fatalf("ReasoningDetails = %s, want signature preserved", res.ReasoningDetails)
	}
	msgs = append(msgs, session.Message{
		Role:             "assistant",
		Content:          res.Content,
		ReasoningContent: res.ReasoningContent,
		ReasoningDetails: res.ReasoningDetails,
		ToolCalls:        res.ToolCalls,
	}, session.Message{Role: "tool", Name: "f", ToolCallID: res.ToolCalls[0].ID, Content: "42"})
	if _, err := c.Call(context.Background(), msgs, nil); err != nil {
		t.Fatalf("second call: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("requests = %d, want 2", len(bodies))
	}
	var firstReq map[string]any
	if err := json.Unmarshal([]byte(bodies[0]), &firstReq); err != nil {
		t.Fatalf("decode first request: %v", err)
	}
	if _, ok := firstReq["reasoning"]; !ok {
		t.Fatalf("built-in openrouter request missing reasoning object: %s", bodies[0])
	}
	if _, ok := firstReq["include_reasoning"]; ok {
		t.Fatalf("built-in openrouter must use reasoning object, not legacy include_reasoning: %s", bodies[0])
	}
	if !strings.Contains(bodies[1], `"reasoning_details"`) || !strings.Contains(bodies[1], "sig-1234567890") {
		t.Fatalf("second request did not replay reasoning_details verbatim: %s", bodies[1])
	}
}

func TestOpenRouter_AuxiliaryCallsFallbackOnMandatoryReasoning(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		var req map[string]any
		_ = json.Unmarshal(b, &req)
		if reasoning, ok := req["reasoning"].(map[string]any); ok && reasoning["effort"] == "none" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Reasoning is mandatory for this endpoint and cannot be disabled."}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"ok","model":"deepseek/deepseek-r1","choices":[{"index":0,"message":{"role":"assistant","content":"summary"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
	}))
	t.Cleanup(srv.Close)

	c, err := Dial("openrouter", "deepseek/deepseek-r1", "sk-or-test", srv.URL)
	if err != nil {
		t.Fatalf("Dial openrouter: %v", err)
	}
	got, err := c.SimpleCall(context.Background(), "sys", "summarize")
	if err != nil {
		t.Fatalf("SimpleCall failed on mandatory-reasoning OpenRouter model: %v", err)
	}
	if got != "summary" {
		t.Fatalf("SimpleCall = %q, want summary", got)
	}
	side, err := c.SideCall(context.Background(), []session.Message{{Role: "user", Content: "compact"}})
	if err != nil {
		t.Fatalf("SideCall failed on mandatory-reasoning OpenRouter model: %v", err)
	}
	if side == nil || side.Content != "summary" {
		t.Fatalf("SideCall = %+v, want summary", side)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("requests = %d, want 4 (two initial disabled + two retries)", len(bodies))
	}
	for _, idx := range []int{1, 3} {
		if strings.Contains(bodies[idx], `"reasoning"`) {
			t.Fatalf("retry request %d should omit reasoning object: %s", idx, bodies[idx])
		}
	}
}

func TestToSDKMessages_NormalizesInvalidReasoningDetails(t *testing.T) {
	_, msgs := toSDKMessagesFor([]session.Message{
		{Role: "assistant", Content: "a", ReasoningDetails: json.RawMessage(`null`)},
		{Role: "assistant", Content: "b", ReasoningDetails: json.RawMessage(`[]`)},
		{Role: "assistant", Content: "c", ReasoningDetails: json.RawMessage(`{broken`)},
		{Role: "assistant", Content: "d", ReasoningDetails: json.RawMessage(`[{"type":"reasoning.text","text":"ok"}]`)},
	}, false, false, string(sdk.FormatOpenAI))
	if len(msgs) != 4 {
		t.Fatalf("len = %d, want 4", len(msgs))
	}
	for i := 0; i < 3; i++ {
		if msgs[i].ReasoningDetails != nil {
			t.Errorf("msgs[%d].ReasoningDetails = %s, want nil", i, msgs[i].ReasoningDetails)
		}
	}
	if string(msgs[3].ReasoningDetails) != `[{"type":"reasoning.text","text":"ok"}]` {
		t.Errorf("msgs[3].ReasoningDetails = %s", msgs[3].ReasoningDetails)
	}
}

// Dial of an unknown host registers the v1 "legacy" OpenAI-format provider
// and overlays selected-provider key/URL — the same path as a custom gateway.

func TestTemperatureForModel_OmitsUnsupportedGPT6Temperature(t *testing.T) {
	for _, model := range []string{"gpt-6-astra", "openai/gpt-6-astra", "GPT-6-ASTRA", "gpt-6.1-sol", "openai/gpt-6.1-sol", "GPT-6.1-SOL"} {
		if got := temperatureForModel(model, 0); got != 0 {
			t.Errorf("temperatureForModel(%q, 0) = %v, want SDK omit sentinel 0", model, got)
		}
	}
	if got := temperatureForModel("gpt-4o", 0); got != -1 {
		t.Errorf("temperatureForModel(gpt-4o, 0) = %v, want explicit-zero sentinel -1", got)
	}
}

func TestDial_LegacyGetsOpenAIReasoningQuirks(t *testing.T) {
	c, err := Dial("", "llama3", "local", "http://127.0.0.1:9/v1")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	got := c.Provider.Config().Quirks
	want := sdk.Quirks{ReasoningEffort: true, IncludeReasoning: true}
	if !quirksEqual(got, want) {
		t.Fatalf("legacy quirks = %+v, want %+v", got, want)
	}
}
