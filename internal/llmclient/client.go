// Package llmclient adapts go-llm-sdk for odek. It is not an HTTP client:
// all wire, retry, and streaming logic lives in the SDK. This package
// owns odek's conversation DTO ↔ SDK request mapping, temperature polarity,
// SimpleCall (memory/titles), and SideCall (compaction / progress summaries).
package llmclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	sdk "github.com/BackendStack21/go-llm-sdk"

	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/transport"
)

// Re-export the SDK types the rest of odek still names in callbacks.
type (
	Delta              = sdk.Delta
	DeltaKind          = sdk.DeltaKind
	RateLimitError     = sdk.RateLimitError
	StreamAbortedError = sdk.StreamAbortedError
	APIError           = sdk.APIError
	ChatResult         = sdk.ChatResult
	ToolDef            = sdk.ToolDef
	SystemBlock        = sdk.SystemBlock
)

const (
	DeltaReasoning  = sdk.DeltaReasoning
	DeltaContent    = sdk.DeltaContent
	DeltaToolArgs   = sdk.DeltaToolArgs
	FormatOpenAI    = sdk.FormatOpenAI
	FormatAnthropic = sdk.FormatAnthropic
	FormatGemini    = sdk.FormatGemini
)

// Client is one bound provider+model chat client plus the odek-side
// request knobs (thinking, temperature polarity, prompt caching).
type Client struct {
	SDK      *sdk.SDK
	Chat     *sdk.ChatClient
	Provider *sdk.Provider

	Thinking       string
	ThinkingBudget int
	MaxTokens      int
	// Temperature uses odek polarity: 0 = send explicit 0; <0 = omit.
	Temperature float64
	PromptCache bool
}

// DefaultTimeout is the per-request wall-clock budget when Options.Timeout
// is unset. Matches config.DefaultRequestTimeoutSeconds (300s) so thinking
// models are not cut off before the first token.
const DefaultTimeout = 300 * time.Second

// Options builds an SDK from resolved operator config.
type Options struct {
	Provider    string
	Model       string
	APIKey      string // selected-provider override
	BaseURL     string // selected-provider override
	Providers   map[string]ProviderOverride
	Timeout     time.Duration
	IdleTimeout time.Duration
}

// ProviderOverride is one providers.<id> entry.
type ProviderOverride struct {
	APIKey  string
	BaseURL string
	Format  string // openai | anthropic | gemini; required for custom ids
	// IncludeReasoning overrides the OpenAI-format default (send
	// include_reasoning: true). Nil = default on; false = omit the field
	// for strict gateways that reject it. No learn-once fallback exists
	// for this flag, so a rejecting provider must be configured here.
	IncludeReasoning *bool
}

// NewSDK constructs a process-usable SDK from resolved options. Keys come
// from overrides, not a post-Unsetenv FromEnv(). Transport is odek's pooled
// dialer (HTTP_PROXY + one pool).
func NewSDK(opts Options) (*sdk.SDK, error) {
	installLearnBridge()
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	sdkOpts := []sdk.Option{
		sdk.WithRequestTimeout(timeout),
		// The shared pool, wrapped so a call carrying TrackAttempts sees
		// each HTTP attempt (and so each SDK retry) as it starts.
		sdk.WithTransport(attemptTransport{base: transport.PooledTransport()}),
		// The SDK's default ladder, stated so retry reports can name it.
		sdk.WithRetryPolicy(sdk.RetryPolicy{MaxAttempts: MaxModelAttempts}),
		sdk.WithAttemptObserver(reportAttempt),
	}
	for id, ov := range opts.Providers {
		popts := []sdk.ProviderOption{}
		if ov.APIKey != "" {
			popts = append(popts, sdk.WithAPIKey(ov.APIKey))
		}
		if ov.BaseURL != "" {
			popts = append(popts, sdk.WithBaseURL(ov.BaseURL))
		}
		if ov.Format != "" {
			popts = append(popts, sdk.WithFormat(sdk.Format(ov.Format)))
		}
		// Custom (non built-in) providers get per-format default quirks;
		// with zero quirks the SDK silently drops ChatRequest.Thinking on
		// OpenAI-format gateways (LiteLLM, vLLM) and reasoning tokens never
		// come back. The IncludeReasoning flag is the second half of that:
		// OpenAI-compatible gateways that require an explicit opt-in need
		// include_reasoning before they emit reasoning. Built-ins keep their
		// registry quirks (api.openai.com must not receive the gateway flag,
		// and openrouter uses its built-in ReasoningObject + MaxCompletionTokens).
		if !isBuiltinProviderID(id) {
			format := sdk.Format(ov.Format)
			if format == "" {
				format = sdk.FormatOpenAI
			}
			if q, ok := formatDefaultQuirks(format); ok {
				if format == sdk.FormatOpenAI && ov.IncludeReasoning != nil && !*ov.IncludeReasoning {
					q.IncludeReasoning = false
				}
				popts = append(popts, sdk.WithQuirks(q))
			}
		}
		if len(popts) > 0 {
			sdkOpts = append(sdkOpts, sdk.WithProvider(id, popts...))
		}
	}
	id := opts.Provider
	if id == "" {
		id = "deepseek"
	}
	sel := []sdk.ProviderOption{}
	if opts.APIKey != "" {
		sel = append(sel, sdk.WithAPIKey(opts.APIKey))
	}
	if opts.BaseURL != "" {
		sel = append(sel, sdk.WithBaseURL(opts.BaseURL))
	}
	if len(sel) > 0 {
		sdkOpts = append(sdkOpts, sdk.WithProvider(id, sel...))
	}
	s := sdk.New(sdkOpts...)
	if opts.IdleTimeout > 0 {
		sdk.SetStreamIdleTimeout(opts.IdleTimeout)
	}
	return s, nil
}

// Dial builds a one-off SDK+Chat for a single provider (tests and side paths).
func Dial(providerID, model, apiKey, baseURL string) (*Client, error) {
	if providerID == "" {
		if id := InferProvider(baseURL); id != "" {
			providerID = id
			baseURL = CanonicalBaseURL(id, baseURL)
		} else {
			providerID = "legacy"
		}
	}
	ov := ProviderOverride{APIKey: apiKey, BaseURL: baseURL}
	if providerID == "legacy" {
		ov.Format = "openai"
	}
	s, err := NewSDK(Options{
		Provider:  providerID,
		Model:     model,
		APIKey:    apiKey,
		BaseURL:   baseURL,
		Providers: map[string]ProviderOverride{providerID: ov},
	})
	if err != nil {
		return nil, err
	}
	return New(s, providerID, model)
}

// New binds a ChatClient for provider+model.
func New(s *sdk.SDK, providerID, model string) (*Client, error) {
	if providerID == "" {
		providerID = "deepseek"
	}
	p, err := s.Provider(providerID)
	if err != nil {
		return nil, err
	}
	// Pro is an Odek shortcut until DeepSeek publishes a versionless Pro ID.
	// Keep custom providers' model namespaces untouched.
	if providerID == "deepseek" && model == "deepseek-pro" {
		model = "deepseek-v4-pro"
	}
	chat, err := s.Chat(providerID, model)
	if err != nil {
		return nil, err
	}
	return &Client{SDK: s, Chat: chat, Provider: p}, nil
}

// RebindModel returns a Client for a different model on the same SDK/provider,
// copying thinking/temperature/cache knobs.
func (c *Client) RebindModel(model string) (*Client, error) {
	if c == nil || c.SDK == nil {
		return nil, fmt.Errorf("llm: no sdk")
	}
	n, err := New(c.SDK, c.ProviderID(), model)
	if err != nil {
		return nil, err
	}
	n.Thinking = c.Thinking
	n.ThinkingBudget = c.ThinkingBudget
	n.MaxTokens = c.MaxTokens
	n.Temperature = c.Temperature
	n.PromptCache = c.PromptCache
	return n, nil
}

// Model returns the bound model id.
func (c *Client) Model() string {
	if c == nil || c.Chat == nil {
		return ""
	}
	return c.Chat.Model()
}

// ProviderID returns the bound provider id.
func (c *Client) ProviderID() string {
	if c == nil || c.Provider == nil {
		return ""
	}
	return c.Provider.ID()
}

// RequestTimeout reports the per-request wall-clock budget.
func (c *Client) RequestTimeout() time.Duration {
	if c == nil || c.Chat == nil {
		return 0
	}
	return c.Chat.RequestTimeout()
}

// SetRequestTimeout adjusts the bound client's timeout. Do not call this
// on the main run client for memory-only overrides — mint a second Chat.
func (c *Client) SetRequestTimeout(d time.Duration) {
	if c != nil && c.Chat != nil {
		c.Chat.SetRequestTimeout(d)
	}
}

// Format returns the bound provider's wire format.
func (c *Client) Format() sdk.Format {
	if c == nil || c.Provider == nil {
		return sdk.FormatOpenAI
	}
	return c.Provider.Config().Format
}

// IsAnthropic reports FormatAnthropic (never URL sniffing).
func (c *Client) IsAnthropic() bool {
	return c.Format() == sdk.FormatAnthropic
}

// SimpleCall is the memory/title helper: one buffered turn, no tools.
func (c *Client) SimpleCall(ctx context.Context, systemPrompt, userPrompt string) (_ string, callErr error) {
	defer func() { diagnostics.Report("llm", "simple_call", "", callErr) }()
	req := &sdk.ChatRequest{
		System:      []sdk.SystemBlock{{Text: systemPrompt}},
		Messages:    []sdk.Message{{Role: sdk.RoleUser, Content: userPrompt}},
		Thinking:    "disabled",
		Temperature: temperatureForModel(c.Model(), c.Temperature),
		MaxTokens:   c.MaxTokens,
	}
	res, err := c.callAuxiliary(ctx, req)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", fmt.Errorf("llm: empty response")
	}
	return res.Content, nil
}

// SideCallMaxTokens caps auxiliary completions (compaction digest, budget
// progress summaries). Tight enough for a ~200-word digest; the main think
// step keeps Client.MaxTokens. A lower positive Client.MaxTokens still wins.
const SideCallMaxTokens = 1024

// prepareSideCall builds a tool-less, thinking-disabled request with a
// tighter output cap than the main think step.
func (c *Client) prepareSideCall(messages []session.Message) *sdk.ChatRequest {
	req := c.buildRequest(messages, nil)
	req.Thinking = "disabled"
	req.ThinkingBudget = 0
	req.Tools = nil
	maxTok := SideCallMaxTokens
	if c.MaxTokens > 0 && c.MaxTokens < maxTok {
		maxTok = c.MaxTokens
	}
	req.MaxTokens = maxTok
	return req
}

// SideCall is the compaction / progress-summary helper: one buffered turn,
// thinking off, no tools, capped MaxTokens. Usage still comes back on
// CallResult so the loop can charge budgets.
func (c *Client) SideCall(ctx context.Context, messages []session.Message) (_ *CallResult, callErr error) {
	defer func() { diagnostics.Report("llm", "side_call", "", callErr) }()
	if c == nil || c.Chat == nil {
		return nil, fmt.Errorf("llm: no client")
	}
	req := c.prepareSideCall(messages)
	res, err := c.callAuxiliary(ctx, req)
	if err != nil {
		return c.mapResult(res), err
	}
	return c.mapResult(res), nil
}

// callAuxiliary runs an auxiliary call (SimpleCall / SideCall) that asks for
// Thinking: "disabled". On providers speaking OpenRouter's reasoning protocol
// (Quirks.ReasoningObject), "disabled" maps to reasoning.effort="none", which
// mandatory-reasoning models reject with HTTP 400; retry once with Thinking
// unset so the model can answer using its default reasoning setting.
func (c *Client) callAuxiliary(ctx context.Context, req *sdk.ChatRequest) (*sdk.ChatResult, error) {
	res, err := c.Chat.Call(ctx, req)
	if err == nil || req == nil || req.Thinking != "disabled" || c.Provider == nil || !c.Provider.Config().Quirks.ReasoningObject {
		return res, err
	}
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || !strings.Contains(strings.ToLower(apiErr.Message), "reasoning") {
		return res, err
	}
	retryReq := *req
	retryReq.Thinking = ""
	return c.Chat.Call(ctx, &retryReq)
}

// CallResult is the loop-facing result. Cache fields come from SDK Usage
// when the gap-fix SDK is pinned.
type CallResult struct {
	Content           string
	ReasoningContent  string
	ThinkingSignature string
	// ThinkingBlocks are every signed reasoning segment of the response, in
	// order; ThinkingProvider is the API format that signed them.
	ThinkingBlocks      []session.ThinkingBlock
	ThinkingProvider    string
	ReasoningDetails    json.RawMessage
	ToolCalls           []session.ToolCall
	InputTokens         int
	OutputTokens        int
	CacheCreationTokens int
	CacheReadTokens     int
	CachedTokens        int
	CacheReported       bool
	FinishReason        string
	Termination         Termination
	// DurationMs is wall time of this call, stamped by the engine's think
	// path. TTFTMs / GenerationMs are streaming-only (0 on the buffered
	// path or when no non-tool-args delta arrived).
	DurationMs   int64
	TTFTMs       int64
	GenerationMs int64
}

// Call runs a buffered completion.
func (c *Client) Call(ctx context.Context, messages []session.Message, tools []ToolDef) (*CallResult, error) {
	req := c.buildRequest(messages, tools)
	res, err := c.Chat.Call(ctx, req)
	if err != nil {
		return c.mapResult(res), err
	}
	return c.mapResult(res), nil
}

// CallStream runs a streaming completion.
func (c *Client) CallStream(ctx context.Context, messages []session.Message, tools []ToolDef, cb func(Delta) error) (*CallResult, error) {
	if cb == nil {
		return c.Call(ctx, messages, tools)
	}
	req := c.buildRequest(messages, tools)
	res, err := c.Chat.CallStream(ctx, req, cb)
	if err != nil {
		return c.mapResult(res), err
	}
	return c.mapResult(res), nil
}

func (c *Client) buildRequest(messages []session.Message, tools []ToolDef) *sdk.ChatRequest {
	isAnthropic := c.IsAnthropic()
	sys, msgs := toSDKMessagesFor(messages, c.PromptCache && isAnthropic, isAnthropic, string(c.Format()))
	if c.PromptCache && isAnthropic {
		tools = markLastToolCache(tools)
	}
	return &sdk.ChatRequest{
		System:         sys,
		Messages:       msgs,
		Tools:          tools,
		Thinking:       c.Thinking,
		ThinkingBudget: c.ThinkingBudget,
		MaxTokens:      c.MaxTokens,
		Temperature:    temperatureForModel(c.Model(), c.Temperature),
	}
}

// markLastToolCache copies tools and sets Cache on the last entry so the
// catalog is a stable Anthropic cache prefix. The caller's slice is not
// mutated — buildToolDefs is once per run and must stay identity-stable.
func markLastToolCache(tools []ToolDef) []ToolDef {
	if len(tools) == 0 {
		return tools
	}
	out := append([]ToolDef(nil), tools...)
	out[len(out)-1].Cache = true
	return out
}

// sdkTemperature maps odek polarity onto the SDK:
//
//	odek 0  (default, send explicit 0) → SDK -1
//	odek <0 (omit)                     → SDK 0
//	odek >0                            → same
func temperatureForModel(model string, temperature float64) float64 {
	name := strings.ToLower(model)
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		name = name[slash+1:]
	}
	// GPT-6 family reasoning models reject the temperature parameter
	// outright (LiteLLM/OpenAI HTTP 400). Versioned names use both
	// separators: "gpt-6-astra" and "gpt-6.1-sol" must both omit it.
	if strings.HasPrefix(name, "gpt-6-") || strings.HasPrefix(name, "gpt-6.") || name == "gpt-6" {
		return 0 // SDK zero omits temperature from the wire request.
	}
	return sdkTemperature(temperature)
}

func sdkTemperature(t float64) float64 {
	if t == 0 {
		return -1
	}
	if t < 0 {
		return 0
	}
	return t
}

func toSDKMessages(in []session.Message, cacheAnthropic, requireSignedThinking bool) ([]sdk.SystemBlock, []sdk.Message) {
	return toSDKMessagesFor(in, cacheAnthropic, requireSignedThinking, "")
}

// toSDKMessagesFor converts history for a provider of the given API format.
// Signed reasoning (ThinkingBlocks and the legacy signature) is replayed only
// when the turn's recorded provider matches format: a signature is bound to
// the provider that issued it, so a session continued on another provider
// keeps the visible answer and tool calls and drops the signed reasoning.
// An empty format (or a turn with no recorded provider, as in older
// sessions) disables the check.
func toSDKMessagesFor(in []session.Message, cacheAnthropic, requireSignedThinking bool, format string) ([]sdk.SystemBlock, []sdk.Message) {
	var sys []sdk.SystemBlock
	out := make([]sdk.Message, 0, len(in))
	// Convert-at-call: drop an unknown-role row together with its
	// assistant+tool group (same pairing rule as session trim).
	skip := make(map[int]bool)
	for i, m := range in {
		if session.UnknownRole(m.Role) {
			start, end := groupBounds(in, i)
			for j := start; j < end; j++ {
				skip[j] = true
			}
		}
	}
	// Anthropic allows at most 4 cache breakpoints per request (system
	// blocks, tools and messages share the budget). The first system block,
	// the last tool and the first user message take three; only the last
	// cache-marked later system block (the live memory slot) gets the fourth.
	lastCachedSystem := -1
	for i, m := range in {
		if !skip[i] && m.Role == "system" && m.CacheControl != nil {
			lastCachedSystem = i
		}
	}
	// System messages after the final assistant turn (a corrective re-ask
	// following a superseded draft) are hoisted into the top-level system
	// field on Anthropic, which would leave the draft as the last message —
	// an assistant prefill the model continues, or a 400 with extended
	// thinking. They are delivered as a trailing user turn instead.
	trailingFrom := len(in)
	if requireSignedThinking {
		last := -1
		for i := len(in) - 1; i >= 0; i-- {
			if !skip[i] && in[i].Role != "system" {
				last = i
				break
			}
		}
		if last >= 0 && in[last].Role == "assistant" && len(in[last].ToolCalls) == 0 {
			trailingFrom = last + 1
		}
	}
	var trailing []string
	for i, m := range in {
		if skip[i] {
			continue
		}
		switch m.Role {
		case "system":
			if i >= trailingFrom {
				trailing = append(trailing, m.Content)
				continue
			}
			sb := sdk.SystemBlock{Text: m.Content}
			if cacheAnthropic && (len(sys) == 0 || i == lastCachedSystem) {
				sb.Cache = true
			}
			sys = append(sys, sb)
		case "user":
			out = append(out, sdk.Message{
				Role:    sdk.RoleUser,
				Content: m.Content,
				Cache:   cacheAnthropic && !hasUser(out),
			})
		case "assistant":
			reasoningContent := m.ReasoningContent
			signature := m.ThinkingSignature
			blocks := m.ThinkingBlocks
			if format != "" && m.ThinkingProvider != "" && m.ThinkingProvider != format {
				signature, blocks = "", nil
			}
			if requireSignedThinking && signature == "" && len(blocks) == 0 {
				// Anthropic rejects replayed thinking without its opaque
				// signature. Sessions can originate from other providers or
				// predate signature persistence, so retain the visible answer
				// and tool calls while dropping only unreplayable reasoning.
				reasoningContent = ""
			}
			var reasoningDetails json.RawMessage
			if len(m.ReasoningDetails) > 0 && (format == "" || format == string(sdk.FormatOpenAI)) {
				reasoningDetails = session.NormalizeReasoningDetails(m.ReasoningDetails)
			}
			out = append(out, sdk.Message{
				Role:              sdk.RoleAssistant,
				Content:           m.Content,
				ReasoningContent:  reasoningContent,
				ThinkingSignature: signature,
				ThinkingBlocks:    toSDKThinkingBlocks(blocks),
				ReasoningDetails:  reasoningDetails,
				ToolCalls:         toSDKToolCalls(m.ToolCalls),
			})
		case "tool":
			out = append(out, sdk.Message{
				Role:       sdk.RoleTool,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName(),
			})
		}
	}
	if len(trailing) > 0 {
		out = append(out, sdk.Message{Role: sdk.RoleUser, Content: strings.Join(trailing, "\n\n")})
	}
	return sys, out
}

func hasUser(msgs []sdk.Message) bool {
	for _, m := range msgs {
		if m.Role == sdk.RoleUser {
			return true
		}
	}
	return false
}

func groupBounds(in []session.Message, i int) (start, end int) {
	// Walk back only across the contiguous tool group immediately preceding
	// this row. Never scan across a user/assistant turn: an unknown row after an
	// unrelated turn must not cause that earlier tool group to be dropped.
	start = i
	for start > 0 && in[start-1].Role == "tool" {
		start--
	}
	if start > 0 && in[start-1].Role == "assistant" && len(in[start-1].ToolCalls) > 0 {
		start--
	} else if session.UnknownRole(in[i].Role) && start == i {
		return i, i + 1
	}
	end = i + 1
	if start < len(in) && in[start].Role == "assistant" && len(in[start].ToolCalls) > 0 {
		end = start + 1
		for end < len(in) && (in[end].Role == "tool" || session.UnknownRole(in[end].Role)) {
			end++
		}
	}
	return start, end
}

func toSDKToolCalls(in []session.ToolCall) []sdk.ToolCall {
	if len(in) == 0 {
		return nil
	}
	out := make([]sdk.ToolCall, len(in))
	for i, tc := range in {
		out[i] = sdk.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments}
	}
	return out
}

func toSDKThinkingBlocks(in []session.ThinkingBlock) []sdk.ThinkingBlock {
	if len(in) == 0 {
		return nil
	}
	out := make([]sdk.ThinkingBlock, len(in))
	for i, b := range in {
		out[i] = sdk.ThinkingBlock{Text: b.Text, Signature: b.Signature, Redacted: b.Redacted}
	}
	return out
}

// mapResult maps an SDK result and stamps the signing provider on any signed
// reasoning so a later replay can refuse a different provider.
func (c *Client) mapResult(res *sdk.ChatResult) *CallResult {
	out := mapResult(res)
	// The SDK reports Anthropic stop reasons outside its canonical set
	// (pause_turn, model_context_window_exceeded) as an empty finish reason,
	// while end_turn arrives as "stop". An empty reason with no tool calls from
	// an Anthropic provider is therefore an unfinished answer, not a complete
	// one.
	if out != nil && out.FinishReason == "" && len(out.ToolCalls) == 0 && c.IsAnthropic() {
		out.Termination = TerminationInterrupted
	}
	if out != nil && (out.ThinkingSignature != "" || len(out.ThinkingBlocks) > 0) {
		out.ThinkingProvider = string(c.Format())
	}
	return out
}

func mapResult(res *sdk.ChatResult) *CallResult {
	if res == nil {
		return nil
	}
	out := &CallResult{
		Content:             res.Content,
		ReasoningContent:    res.ReasoningContent,
		ThinkingSignature:   res.ThinkingSignature,
		FinishReason:        res.FinishReason,
		Termination:         NormalizeTermination(res.FinishReason),
		InputTokens:         res.Usage.PromptTokens,
		OutputTokens:        res.Usage.CompletionTokens,
		CacheCreationTokens: res.Usage.CacheCreationTokens,
		CacheReadTokens:     res.Usage.CacheReadTokens,
		CachedTokens:        res.Usage.CachedTokens,
		CacheReported:       res.Usage.CacheReported,
	}
	for _, tb := range res.ThinkingBlocks {
		out.ThinkingBlocks = append(out.ThinkingBlocks, session.ThinkingBlock{Text: tb.Text, Signature: tb.Signature, Redacted: tb.Redacted})
	}
	if len(res.ReasoningDetails) > 0 {
		out.ReasoningDetails = session.NormalizeReasoningDetails(res.ReasoningDetails)
	}
	for _, tc := range res.ToolCalls {
		var st session.ToolCall
		st.ID = tc.ID
		st.Type = "function"
		st.Function.Name = tc.Name
		st.Function.Arguments = tc.Arguments
		out.ToolCalls = append(out.ToolCalls, st)
	}
	return out
}

// ToolsFromSchema converts registry tools to SDK ToolDefs.
func ToolsFromSchema(name, desc string, schema any) (ToolDef, error) {
	var params json.RawMessage
	switch s := schema.(type) {
	case json.RawMessage:
		params = s
	case []byte:
		params = s
	case string:
		if strings.TrimSpace(s) != "" {
			params, _ = json.Marshal(map[string]any{"type": "object", "raw_schema": s})
		} else {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
	default:
		b, err := json.Marshal(schema)
		if err != nil {
			return ToolDef{}, err
		}
		params = b
	}
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return ToolDef{Name: name, Description: desc, Parameters: params}, nil
}

// registryProbe is a no-option SDK used only to ask "is this id a built-in?".
// New() always seeds the registry, so a successful Provider lookup means the
// id ships with the SDK — custom ids must not overwrite those quirks.
var (
	registryProbeOnce sync.Once
	registryProbe     *sdk.SDK
)

func isBuiltinProviderID(id string) bool {
	registryProbeOnce.Do(func() { registryProbe = sdk.New() })
	_, err := registryProbe.Provider(id)
	return err == nil
}

// formatDefaultQuirks returns the safe default quirks for a wire format —
// what every mainstream OpenAI-compatible gateway (and the official
// Anthropic API) accepts. The OpenAI set includes the gateway reasoning
// opt-in: mainstream custom gateways (LiteLLM, vLLM) accept
// include_reasoning and need it to return reasoning at all, while strict
// gateways opt out per provider via include_reasoning=false (the SDK has
// no learn-once fallback for this flag). Built-ins like openrouter keep
// their own registry quirks. Gemini needs none; unknown formats are left alone.
func formatDefaultQuirks(f sdk.Format) (sdk.Quirks, bool) {
	switch f {
	case sdk.FormatOpenAI:
		return sdk.Quirks{ReasoningEffort: true, IncludeReasoning: true}, true
	case sdk.FormatAnthropic:
		return sdk.Quirks{ThinkingObject: true, AnthropicVersion: "2023-06-01"}, true
	case sdk.FormatGemini:
		return sdk.Quirks{}, false
	default:
		return sdk.Quirks{}, false
	}
}

// InferProvider maps a v1 base URL host onto a built-in SDK id.
// Official Anthropic/Gemini path suffixes are stripped by the caller
// before this is used as a WithBaseURL value.
func InferProvider(baseURL string) string {
	u := strings.ToLower(baseURL)
	switch {
	case strings.Contains(u, "api.anthropic.com"):
		return "anthropic"
	case strings.Contains(u, "generativelanguage.googleapis.com"):
		return "gemini"
	case strings.Contains(u, "api.openai.com"):
		return "openai"
	case strings.Contains(u, "api.deepseek.com"):
		return "deepseek"
	case strings.Contains(u, "api.z.ai") || strings.Contains(u, "bigmodel.cn"):
		return "zai"
	case strings.Contains(u, "api.moonshot.ai"):
		return "kimi"
	case isURLHost(baseURL, "openrouter.ai"):
		return "openrouter"
	default:
		return ""
	}
}

func isURLHost(rawURL, host string) bool {
	u, err := neturl.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == host || strings.HasSuffix(h, "."+host)
}

// CanonicalBaseURL returns the URL to store on a built-in provider override.
// Anthropic/Gemini SDK clients join /v1/messages and /v1beta/... themselves,
// so a v1 config of https://api.anthropic.com/v1 must not be copied as-is.
func CanonicalBaseURL(providerID, baseURL string) string {
	trimmed := strings.TrimRight(baseURL, "/")
	switch providerID {
	case "anthropic":
		trimmed = strings.TrimSuffix(trimmed, "/v1")
		if trimmed == "" || trimmed == "https://api.anthropic.com" {
			return "" // use SDK default
		}
	case "gemini":
		trimmed = strings.TrimSuffix(trimmed, "/v1beta")
		if trimmed == "" || trimmed == "https://generativelanguage.googleapis.com" {
			return ""
		}
	}
	return trimmed
}

// LastResortContext is the safety-net window when ListModels reports 0.
// Official OpenAI /v1/models never includes a window field, so gpt-*
// prefixes live here — otherwise Bodek and the WebUI hide the ctx gauge
// and the engine skips trimming. No thinking/timeout defaults live here.
func LastResortContext(model string) int {
	type entry struct {
		prefix string
		ctx    int
	}
	// Longest prefix wins — same order as the old KnownProfiles table.
	table := []entry{
		{"glm-5.3", 1_000_000},
		{"glm-5.2", 1_000_000},
		{"glm-5-turbo", 200_000},
		{"glm-", 131_072},
		{"kimi-", 262_144},
		{"k3-256k", 262_144},
		{"k3", 1_000_000},
		{"deepseek-v4", 1_000_000}, // pro, flash, v4.1-* (official 1M window)
		{"deepseek-flash", 1_000_000},
		{"deepseek-pro", 1_000_000},
		{"deepseek-", 131_072}, // v3 chat / reasoner
		// OpenAI — api.openai.com ListModels omits context_length.
		{"gpt-6", 1_050_000},
		{"gpt-5.6", 1_050_000},
		{"gpt-5.5", 1_050_000},
		{"gpt-5.4-mini", 400_000},
		{"gpt-5.4-nano", 400_000},
		{"gpt-5.4", 1_050_000},
		{"gpt-5", 400_000},
		{"gpt-4.1", 1_047_576},
		{"gpt-4o", 128_000},
		{"gpt-4-turbo", 128_000},
		{"o4", 200_000},
		{"o3", 200_000},
		{"o1", 200_000},
	}
	model = strings.ToLower(strings.TrimSpace(model))
	best, bestLen := 0, 0
	for _, e := range table {
		if strings.HasPrefix(model, e.prefix) && len(e.prefix) > bestLen {
			best, bestLen = e.ctx, len(e.prefix)
		}
	}
	return best
}

// DiscoverContext asks ListModels for the model's window (5s bound).
func DiscoverContext(ctx context.Context, p *sdk.Provider, model string) int {
	if p == nil || model == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	models, err := p.ListModels(ctx)
	if err != nil {
		return 0
	}
	for _, m := range models {
		if m.ID == model && m.ContextWindow > 0 {
			return m.ContextWindow
		}
	}
	// Local servers often list a model under another spelling: its repository
	// path or another case ("mlx-community/Qwen3.5-2B-4bit" for
	// "Qwen3.5-2B-4bit"). Accept a case-insensitive match on the last path
	// segment, but only when exactly one listed model has it.
	want := lastPathSegment(model)
	match, n := 0, 0
	for _, m := range models {
		if strings.EqualFold(lastPathSegment(m.ID), want) {
			match, n = m.ContextWindow, n+1
		}
	}
	if n == 1 {
		return match
	}
	return 0
}

// lastPathSegment is the part of a model id after its last "/".
func lastPathSegment(id string) string {
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		return id[i+1:]
	}
	return id
}
