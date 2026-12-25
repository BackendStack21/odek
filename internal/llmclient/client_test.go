package llmclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/BackendStack21/go-llm-sdk"

	"github.com/BackendStack21/odek/internal/session"
)

func TestSDKTemperature(t *testing.T) {
	if got := sdkTemperature(0); got != -1 {
		t.Fatalf("odek 0 → %v, want -1", got)
	}
	if got := sdkTemperature(-1); got != 0 {
		t.Fatalf("odek -1 → %v, want 0", got)
	}
	if got := sdkTemperature(0.7); got != 0.7 {
		t.Fatalf("odek 0.7 → %v", got)
	}
}

func TestInferProviderAndCanonicalBase(t *testing.T) {
	if got := InferProvider("https://api.anthropic.com/v1"); got != "anthropic" {
		t.Fatalf("infer anthropic: %q", got)
	}
	if got := CanonicalBaseURL("anthropic", "https://api.anthropic.com/v1"); got != "" {
		t.Fatalf("official anthropic /v1 must not be copied, got %q", got)
	}
	if got := CanonicalBaseURL("anthropic", "https://proxy.example/anthropic"); got != "https://proxy.example/anthropic" {
		t.Fatalf("custom anthropic host: %q", got)
	}
	if got := InferProvider("https://api.deepseek.com/v1"); got != "deepseek" {
		t.Fatalf("infer deepseek: %q", got)
	}
	if got := InferProvider("https://openrouter.ai/api/v1"); got != "openrouter" {
		t.Fatalf("infer openrouter: %q", got)
	}
	if got := InferProvider("https://notopenrouter.ai/v1"); got != "" {
		t.Fatalf("spoofed openrouter host should be empty, got %q", got)
	}
	if got := InferProvider("http://localhost:4000/openrouter.ai/v1"); got != "" {
		t.Fatalf("path containing openrouter.ai should be empty, got %q", got)
	}
	if got := InferProvider("http://localhost:11434/v1"); got != "" {
		t.Fatalf("unknown host should be empty, got %q", got)
	}
}

func TestToSDKMessages_ToolNameFromV1Name(t *testing.T) {
	_, msgs := toSDKMessages([]session.Message{
		{Role: "assistant", ToolCalls: []session.ToolCall{{ID: "c1", Type: "function"}}},
		{Role: "tool", Name: "shell", ToolCallID: "c1", Content: "ok"},
	}, false, false)
	if len(msgs) != 2 {
		t.Fatalf("len=%d", len(msgs))
	}
	if msgs[1].ToolName != "shell" || msgs[1].Role != sdk.RoleTool {
		t.Fatalf("tool msg = %+v", msgs[1])
	}
}

func TestToSDKMessages_DropsUnknownRoleWithToolGroup(t *testing.T) {
	_, msgs := toSDKMessages([]session.Message{
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "call", ToolCalls: []session.ToolCall{{ID: "c1", Type: "function"}}},
		{Role: "garbage", Content: "bad"},
		{Role: "tool", Name: "shell", ToolCallID: "c1", Content: "ok"},
		{Role: "user", Content: "next"},
	}, false, false)
	for _, m := range msgs {
		if session.UnknownRole(string(m.Role)) {
			t.Fatalf("unknown role leaked: %q", m.Role)
		}
	}
	// The assistant+tool group containing the garbage row must be dropped together.
	if len(msgs) != 2 || msgs[0].Content != "hi" || msgs[1].Content != "next" {
		b, _ := json.Marshal(msgs)
		t.Fatalf("expected only the two user turns, got %s", b)
	}
}

func TestToSDKMessages_UnknownAfterUnrelatedTurnDoesNotDropEarlierToolGroup(t *testing.T) {
	_, msgs := toSDKMessages([]session.Message{
		{Role: "assistant", Content: "call", ToolCalls: []session.ToolCall{{ID: "c1", Type: "function"}}},
		{Role: "tool", Name: "shell", ToolCallID: "c1", Content: "ok"},
		{Role: "user", Content: "next"},
		{Role: "garbage", Content: "ignored"},
	}, false, false)
	if len(msgs) != 3 || msgs[0].Role != sdk.RoleAssistant || msgs[1].Role != sdk.RoleTool || msgs[2].Role != sdk.RoleUser {
		t.Fatalf("unrelated tool group was dropped: %+v", msgs)
	}
}

func TestToSDKMessages_UnknownRoleGroupingBoundaries(t *testing.T) {
	cases := []struct {
		name string
		in   []session.Message
		want []string
	}{
		{
			name: "consecutive unknown siblings stay with tool group",
			in: []session.Message{
				{Role: "assistant", Content: "call", ToolCalls: []session.ToolCall{{ID: "keep", Type: "function"}}},
				{Role: "mystery", Content: "bad"}, {Role: "also-mystery"},
				{Role: "tool", Name: "shell", ToolCallID: "keep", Content: "result"},
				{Role: "user", Content: "after"},
			},
			want: []string{"after"},
		},
		{
			name: "plain assistant boundary",
			in: []session.Message{
				{Role: "assistant", Content: "answer"}, {Role: "mystery", Content: "bad"},
				{Role: "user", Content: "next"},
			},
			want: []string{"answer", "next"},
		},
		{
			name: "system boundary",
			in: []session.Message{
				{Role: "system", Content: "identity"}, {Role: "mystery", Content: "bad"},
				{Role: "user", Content: "next"},
			},
			want: []string{"next"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, got := toSDKMessages(tc.in, false, false)
			var contents []string
			for _, m := range got {
				contents = append(contents, m.Content)
			}
			if strings.Join(contents, "\x00") != strings.Join(tc.want, "\x00") {
				t.Fatalf("contents=%v want=%v", contents, tc.want)
			}
		})
	}
}

func TestLastResortContext(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"deepseek-flash", 1_000_000},
		{"deepseek-pro", 1_000_000},
		{" DEEPSEEK-FLASH ", 1_000_000},
		{"deepseek-v4-flash", 1_000_000},
		{"deepseek-v4-pro", 1_000_000},
		{"deepseek-v4.1", 1_000_000},
		{"deepseek-v4.1-flash-expires-on-0910", 1_000_000},
		{"deepseek-chat", 131_072},
		{"deepseek-reasoner", 131_072},
		{"gpt-6-astra", 1_050_000},
		{"gpt-6", 1_050_000},
		{"gpt-5.6-luna", 1_050_000},
		{"gpt-5.6-terra", 1_050_000},
		{"gpt-5.6-sol", 1_050_000},
		{"GPT-5.6-Luna", 1_050_000},
		{"gpt-5.5", 1_050_000},
		{"gpt-5.4", 1_050_000},
		{"gpt-5.4-mini", 400_000},
		{"gpt-5.4-nano", 400_000},
		{"gpt-5", 400_000},
		{"gpt-5-mini", 400_000},
		{"gpt-4.1", 1_047_576},
		{"gpt-4o", 128_000},
		{"gpt-4o-mini", 128_000},
		{"o3-mini", 200_000},
		{"my-custom-llm", 0},
	}
	for _, tc := range cases {
		if got := LastResortContext(tc.model); got != tc.want {
			t.Errorf("LastResortContext(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}
}

func TestToSDKMessages_AnthropicCacheMarkers(t *testing.T) {
	sys, msgs := toSDKMessages([]session.Message{
		{Role: "system", Content: "base"},
		{Role: "system", Content: "memory"},
		{Role: "user", Content: "hi"},
		{Role: "assistant", Content: "yo"},
		{Role: "user", Content: "again"},
	}, true, true)
	if len(sys) != 2 || !sys[0].Cache || sys[1].Cache {
		t.Fatalf("unmarked second system must not be cached: %+v", sys)
	}
	if len(msgs) != 3 || !msgs[0].Cache || msgs[1].Cache || msgs[2].Cache {
		t.Fatalf("message cache = %+v", msgs)
	}
}

func TestToSDKMessages_MemoryBlockCache(t *testing.T) {
	sys, _ := toSDKMessages([]session.Message{
		{Role: "system", Content: "base"},
		{Role: "system", Content: "memory", CacheControl: &session.CacheControl{Type: "ephemeral"}},
		{Role: "user", Content: "hi"},
	}, true, true)
	if len(sys) != 2 || !sys[0].Cache || !sys[1].Cache {
		t.Fatalf("memory CacheControl must mark the second system block: %+v", sys)
	}
}

func TestToSDKMessages_NoCacheWhenDisabled(t *testing.T) {
	sys, msgs := toSDKMessages([]session.Message{
		{Role: "system", Content: "base"},
		{Role: "user", Content: "hi"},
	}, false, false)
	if sys[0].Cache || msgs[0].Cache {
		t.Fatal("cache markers must be off when cacheAnthropic is false")
	}
}

func TestToSDKMessages_AnthropicDropsUnsignedReasoning(t *testing.T) {
	_, msgs := toSDKMessages([]session.Message{
		{
			Role:             "assistant",
			Content:          "visible answer",
			ReasoningContent: "reasoning from another provider",
			ToolCalls:        []session.ToolCall{{ID: "c1", Type: "function"}},
		},
		{
			Role:              "assistant",
			Content:           "signed answer",
			ReasoningContent:  "anthropic reasoning",
			ThinkingSignature: "sig",
		},
	}, false, true)
	if msgs[0].ReasoningContent != "" || msgs[0].Content != "visible answer" ||
		len(msgs[0].ToolCalls) != 1 {
		t.Fatalf("unsigned cross-provider message = %+v", msgs[0])
	}
	if msgs[1].ReasoningContent != "anthropic reasoning" ||
		msgs[1].ThinkingSignature != "sig" {
		t.Fatalf("signed Anthropic reasoning was not preserved: %+v", msgs[1])
	}
}

func TestDiscoverContext_NilOrEmpty(t *testing.T) {
	if DiscoverContext(context.Background(), nil, "m") != 0 {
		t.Fatal("nil provider")
	}
	if DiscoverContext(context.Background(), nil, "") != 0 {
		t.Fatal("empty model")
	}
}

func TestDiscoverContext_ListModelsFailure(t *testing.T) {
	c, err := Dial("legacy", "llama3", "k", "http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got := DiscoverContext(ctx, c.Provider, "llama3"); got != 0 {
		t.Fatalf("failed ListModels must return 0, got %d", got)
	}
}

func TestClient_IsAnthropicFormatNotURL(t *testing.T) {
	ant, err := Dial("anthropic", "claude-sonnet-4-5", "sk-test", "")
	if err != nil {
		t.Fatalf("anthropic Dial: %v", err)
	}
	if !ant.IsAnthropic() {
		t.Fatal("anthropic provider must report FormatAnthropic")
	}
	ds, err := Dial("deepseek", "deepseek-v4-flash", "sk-test", "")
	if err != nil {
		t.Fatalf("deepseek Dial: %v", err)
	}
	if ds.IsAnthropic() {
		t.Fatal("deepseek must not report Anthropic format")
	}
	ds.PromptCache = true
	if ds.PromptCache && ds.IsAnthropic() {
		t.Fatal("cache gate must stay closed for OpenAI-format providers")
	}
}

func TestDial_LegacyUnknownHost(t *testing.T) {
	c, err := Dial("", "llama3", "local", "http://127.0.0.1:9/v1")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if c.ProviderID() != "legacy" {
		t.Errorf("ProviderID = %q, want legacy", c.ProviderID())
	}
	if c.Format() != FormatOpenAI {
		t.Errorf("Format = %q, want openai", c.Format())
	}
}

func TestToolsFromSchema_NilAndMap(t *testing.T) {
	def, err := ToolsFromSchema("echo", "desc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if def.Name != "echo" || string(def.Parameters) != `{"type":"object","properties":{}}` {
		t.Fatalf("nil schema = %+v", def)
	}
	def, err = ToolsFromSchema("echo", "desc", map[string]any{"type": "object"})
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(def.Parameters) {
		t.Fatalf("map schema not JSON: %s", def.Parameters)
	}
}

func TestCanonicalBaseURL_GeminiOfficialStripped(t *testing.T) {
	if got := CanonicalBaseURL("gemini", "https://generativelanguage.googleapis.com/v1beta"); got != "" {
		t.Fatalf("official gemini /v1beta must not be copied, got %q", got)
	}
}

func TestMapResult_FlattensToolCalls(t *testing.T) {
	res := mapResult(&sdk.ChatResult{
		Content:   "x",
		ToolCalls: []sdk.ToolCall{{ID: "c1", Name: "shell", Arguments: `{}`}},
		Usage:     sdk.Usage{PromptTokens: 10, CompletionTokens: 2, CacheReadTokens: 3, CacheReported: true},
	})
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "shell" {
		t.Fatalf("toolcalls = %+v", res.ToolCalls)
	}
	if res.InputTokens != 10 || res.CacheReadTokens != 3 || !res.CacheReported {
		t.Fatalf("usage = %+v", res)
	}
}

func TestPrepareSideCall_DisablesThinkingAndTools(t *testing.T) {
	c := &Client{Thinking: "high", ThinkingBudget: 8000, MaxTokens: 16000}
	req := c.prepareSideCall([]session.Message{{Role: "user", Content: "digest this"}})
	if req.Thinking != "disabled" {
		t.Errorf("Thinking = %q, want disabled", req.Thinking)
	}
	if req.ThinkingBudget != 0 {
		t.Errorf("ThinkingBudget = %d, want 0", req.ThinkingBudget)
	}
	if req.Tools != nil {
		t.Errorf("Tools = %v, want nil", req.Tools)
	}
	if req.MaxTokens != SideCallMaxTokens {
		t.Errorf("MaxTokens = %d, want %d", req.MaxTokens, SideCallMaxTokens)
	}
}

func TestPrepareSideCall_HonorsLowerClientMaxTokens(t *testing.T) {
	c := &Client{MaxTokens: 128}
	req := c.prepareSideCall(nil)
	if req.MaxTokens != 128 {
		t.Errorf("MaxTokens = %d, want 128", req.MaxTokens)
	}
}

func TestMarkLastToolCache_CopiesAndMarksLast(t *testing.T) {
	orig := []sdk.ToolDef{
		{Name: "a"},
		{Name: "b"},
	}
	got := markLastToolCache(orig)
	if len(got) != 2 || !got[1].Cache || got[0].Cache {
		t.Fatalf("got %+v", got)
	}
	if orig[1].Cache {
		t.Fatal("markLastToolCache must not mutate the caller's slice")
	}
}

func TestMarkLastToolCache_Empty(t *testing.T) {
	if markLastToolCache(nil) != nil {
		t.Fatal("nil in → nil out")
	}
}

func TestPrincipalPromptMetadataNeverEntersProviderMessages(t *testing.T) {
	principal := "metadata-only principal input"
	_, messages := toSDKMessages([]session.Message{{Role: "user", Content: "Model-facing enriched content", PrincipalPrompt: &principal}}, false, false)
	data, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), principal) || strings.Contains(string(data), "principal_prompt") {
		t.Fatalf("persistence metadata reached provider: %s", data)
	}
}

// discoverWith serves /models with the given body and runs DiscoverContext.
func discoverWith(t *testing.T, body, model string) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := Dial("legacy", model, "k", srv.URL+"/v1")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return DiscoverContext(ctx, c.Provider, model)
}

// A local server listing the model under its repository path, or another case,
// still gives its window, as long as the name is unambiguous.
func TestDiscoverContext_TolerantMatch(t *testing.T) {
	list := `{"data":[{"id":"mlx-community/Qwen3.5-2B-4bit","context_length":262144},{"id":"other","context_length":8192}]}`
	if got := discoverWith(t, list, "qwen3.5-2b-4bit"); got != 262144 {
		t.Fatalf("basename match: %d, want 262144", got)
	}
	ambiguous := `{"data":[{"id":"a/Model","context_length":1000},{"id":"b/model","context_length":2000}]}`
	if got := discoverWith(t, ambiguous, "model"); got != 0 {
		t.Fatalf("ambiguous match: %d, want 0", got)
	}
	exact := `{"data":[{"id":"a/Model","context_length":1000},{"id":"Model","context_length":3000}]}`
	if got := discoverWith(t, exact, "Model"); got != 3000 {
		t.Fatalf("exact id must win: %d, want 3000", got)
	}
}
