# Go SDK Guide

> **Looking for the HTTP/WebSocket API?** The `odek serve` REST endpoints and the WS protocol are documented in [WEBUI.md](WEBUI.md). This guide covers embedding odek as a Go library.

Use odek as a **Go library** — build autonomous agents, custom tools, and AI-powered workflows without any frameworks or runtime overhead.

```go
import "github.com/BackendStack21/odek"
```

One binary. One loop. Zero frameworks.

---

## Quickstart

```go
package main

import (
    "context"
    "fmt"
    "os"

    "github.com/BackendStack21/odek"
)

func main() {
    agent, err := odek.New(odek.Config{
        Provider: "deepseek",
        Model:    "deepseek-v4-flash",
        APIKey:   os.Getenv("DEEPSEEK_API_KEY"),
    })
    if err != nil {
        fmt.Fprintf(os.Stderr, "odek: %v\n", err)
        os.Exit(1)
    }
    defer agent.Close()

    result, err := agent.Run(context.Background(), "What files are in this project?")
    if err != nil {
        fmt.Fprintf(os.Stderr, "run: %v\n", err)
        os.Exit(1)
    }
    fmt.Println(result)
}
```

Save, run:

```bash
export DEEPSEEK_API_KEY=sk-...
go mod init my-agent
go mod tidy
go run main.go
```

---

## Architecture

```
┌─────────────────────────────────────────────────┐
│                   Your Code                      │
│  odek.New(Config) → Agent                        │
│  Agent.Run(ctx, task) → result                   │
│  Agent.Close()                                    │
└──────────────┬──────────────────────────────────┘
               │
┌──────────────▼──────────────────────────────────┐
│                  odek Agent                       │
│                                                   │
│  ┌─────────┐  ┌──────────┐  ┌────────────────┐  │
│  │  LLM     │  │  Tools   │  │  Memory /      │  │
│  │  Client  │◄─┤  Registry│  │  Skills /       │  │
│  │          │  │          │  │  Sandbox        │  │
│  └─────────┘  └──────────┘  └────────────────┘  │
└──────────────────────────────────────────────────┘
```

The **Agent** manages one ReAct loop: **think** (LLM decides) → **act** (tool executes) → **observe** (result fed back) → repeat until done.

You provide:
- **`Config`** — provider, model, API key, tools, system message
- **`Tool` implementations** — one interface, one method
- **`context.Context`** — cancellation, deadlines

odek handles: LLM calls, tool dispatch, iteration limits, memory persistence, skill loading, sandbox lifecycle.

---

## Core Types

### `odek.Config`

All configuration for an agent instance. Zero values fall back to sensible defaults.

```go
type Config struct {
    // go-llm-sdk registry id (deepseek, openai, anthropic, gemini, zai, kimi, openrouter).
    // Empty defaults to "deepseek".
    Provider string

    // Model identifier (e.g. "deepseek-v4-flash", "gpt-4o").
    // Default: "deepseek-v4-flash". No auto-thinking / auto-timeout from the name.
    Model string

    // Selected-provider URL override. Empty keeps the SDK default
    // (DeepSeek: "https://api.deepseek.com", no /v1).
    BaseURL string

    // API key for the selected provider. Empty falls back to the
    // provider env key (DEEPSEEK_API_KEY for the default provider).
    APIKey string

    // Per-id api_key / base_url / format overrides.
    Providers map[string]llmclient.ProviderOverride

    // Reasoning depth. Public values: "disabled", "low", "medium", "high".
    // Empty omits the field (provider default). Aliases (enabled/on → medium,
    // off → disabled, mid → medium, max → high) are accepted inbound.
    // go-llm-sdk maps the canonical values onto provider fields.
    // Not inferred from the model name.
    Thinking string

    // Tools registered with the agent. The LLM can invoke these
    // during the ReAct loop. Built-in tools are not included by
    // default — if you want shell, read_file, etc., implement
    // them as your own Tool wrappers.
    Tools []Tool

    // Maximum think→act cycles (default: 90).
    // A simple query typically takes 1-3 iterations.
    // Complex multi-step tasks may need 10-20.
    MaxIterations int

    // System prompt injected at the start of every run.
    // If AGENTS.md exists in the working directory and
    // NoProjectFile is false, it's appended automatically.
    SystemMessage string

    // Skip AGENTS.md auto-loading.
    NoProjectFile bool

    // Cleanup function called by Close() — used by the CLI
    // to destroy the Docker sandbox container. When nil, Close()
    // is a no-op.
    SandboxCleanup func() error

    // Terminal renderer for colored stdout output. The CLI
    // provides one; when nil, the agent runs silently (no
    // iteration headers, no emoji prefixes).
    Renderer *render.Renderer

    // Skills configuration. When nil, skills are disabled.
    Skills *skills.SkillsConfig

    // Pre-loaded skill manager. When nil, New() auto-loads
    // from ~/.odek/skills/ and ./.odek/skills/.
    SkillManager *skills.SkillManager

    // Directory for persistent memory storage.
    // Default: ~/.odek/memory/
    MemoryDir string

    // Memory system configuration (facts, buffer, episodes).
    // Default: memory.DefaultMemoryConfig()
    MemoryConfig memory.MemoryConfig

    // PromptCaching enables Anthropic-format cache_control markers on
    // the system prompt, unchanged memory block, first user message, and last tool. OpenAI-format providers
    // are unaffected (prefix stability only). Default: false.
    PromptCaching bool

    // MaxToolParallel controls tool call concurrency per iteration.
    // When the LLM emits multiple tool calls in one response, they
    // execute concurrently — this caps the max simultaneous goroutines.
    // 0 = use default (4). I/O-bound tools benefit most.
    MaxToolParallel int

    // Approver gates dangerous tool operations. When set and the LLM
    // returns multiple tool calls in one iteration, a single batch
    // approval prompt is shown instead of N individual prompts.
    // If denied, no tools run for that iteration.
    Approver danger.Approver

    // EventHandler, if set, receives the structured runtime event
    // stream (schema odek.event/v1): run_started, iteration_completed,
    // tool_call_started/completed/failed, session_saved,
    // context_trimmed, budget_exceeded, plan_created, plan_updated,
    // plan_blocked, plan_reassessment, subagent_denied, subagent_spawned,
    // subagent_completed, subagent_concurrency_wait,
    // run_completed, run_failed.
    // Dispatch is non-blocking (buffered, drop-on-full) and
    // panic-isolated — a slow or panicking handler can never stall
    // or crash the loop. Events never contain raw tool arguments
    // (SHA-256 digest + sizes only). See docs/EXTENSIONS.md.
    EventHandler func(event events.Event)

    // ExternalRefs carries operator-supplied pointers to state that
    // lives outside odek (CI runs, dashboards, object stores).
    // The caller attaches them to the session via
    // session.Session.AddExternalRefs; odek stores and returns them
    // verbatim and NEVER resolves or dereferences their URIs.
    // New rejects invalid refs with a descriptive error.
    ExternalRefs []session.ExternalRef

    // Limits configures hard execution budgets for a run: wall-clock
    // runtime, tool-call count, cumulative input/output tokens, and
    // estimated cost. The zero value disables enforcement. On
    // exhaustion the loop emits a budget_exceeded event, persists the
    // latest safe session state, and returns a typed *budget.Error
    // (match with budget.As). Cost enforcement is active only when
    // MaxCostUSD and both per-million prices are configured.
    Limits budget.Limits
}
```

### Runtime events

When `EventHandler` is set, `New` emits `run_started` and every `Run` /
`RunWithMessages` call ends with `run_completed` or `run_failed`. A random
128-bit `run_id` is generated per agent and stamped on every event;
`Agent.RunID()` returns it. Call `Agent.SetEventSessionID(id)` as soon as the
session ID is known so later events carry `session_id` (earlier events simply
omit it). `Agent.EmitEvent(ev)` lets the caller push its own events (e.g.
`session_saved` from a persistence layer) through the same pipeline. Events
are dispatched from a dedicated goroutine over a buffered channel; when the
buffer fills, new events are dropped rather than blocking the loop, and
handler panics are recovered. `Agent.Close()` drains the queue.

```go
import "github.com/BackendStack21/odek/internal/events"

agent, err := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    EventHandler: func(ev events.Event) {
        // e.g. append to your own JSONL sink or metrics pipeline
        fmt.Printf("%s %s\n", ev.Type, ev.RunID)
    },
})
```

### External session references

`Config.ExternalRefs` attaches operator-supplied pointers to state outside
odek (a CI run, a dashboard, an object-store key) to the session. odek stores
and transports the refs verbatim — it **never resolves or dereferences** the
URIs, so a ref is opaque metadata, not a fetch instruction. Refs are validated
(`kind` 1–64 chars `[a-z0-9_-]`; `uri` 1–2048 chars, no control characters;
`created_by` 1–128 chars), deduplicated on `(kind, uri, created_by)`, and
survive `Save`/`Append`, session trimming, and `odek continue`.

```go
import "github.com/BackendStack21/odek/internal/session"

agent, err := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    ExternalRefs: []session.ExternalRef{
        {Kind: "ci-run", URI: "https://ci.example.test/runs/4821", CreatedBy: "ci-orchestrator", ReadOnly: true},
    },
})
```

### Execution budgets

`Config.Limits` sets hard per-run budgets. On exhaustion the run stops
deterministically: a `budget_exceeded` event is emitted, the latest safe
session state is persisted via the messages-persist callback, and `Run`
returns a typed `*budget.Error`:

```go
import "github.com/BackendStack21/odek/internal/budget"

agent, err := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    Limits: budget.Limits{
        MaxRuntimeSeconds: 600,
        MaxToolCalls:      200,
        MaxInputTokens:    500000,
        MaxCostUSD:        0.50,
        InputCostPerMillionUSD:  0.28,
        OutputCostPerMillionUSD: 0.42,
    },
})

result, err := agent.Run(ctx, task)
if berr, ok := budget.As(err); ok {
    // Budget stop, not a model/tool failure: berr.Limit is one of
    // "runtime", "tool_calls", "input_tokens", "output_tokens", "cost_usd".
    fmt.Fprintf(os.Stderr, "budget exhausted: %v\n", berr)
}
```

Cost enforcement is active only when `MaxCostUSD` and both per-million prices
are set (`Limits.CostEnforcementActive()`); odek never hard-codes provider
prices. The CLI maps a budget error to exit code 4.

> **Note:** Some types (`render.Renderer`, `skills.SkillsConfig`, `memory.MemoryConfig`, `events.Event`, `session.ExternalRef`, `budget.Limits`) live in `internal/` packages and are not directly accessible outside the module. For most SDK use cases, you only need `Model`, `APIKey`, `Tools`, `SystemMessage`, and `MaxIterations`.

### `odek.Tool` Interface

The only extension point. Tools are plain Go structs with four methods.

```go
type Tool interface {
    Name() string
    Description() string
    Schema() any  // JSON Schema describing parameters
    Call(args string) (string, error)
}
```

| Method | Purpose |
|--------|---------|
| `Name()` | Unique identifier — the LLM uses this to invoke the tool. Lowercase, underscore-separated (e.g. `read_file`, `delegate_tasks`). |
| `Description()` | Natural-language description of what the tool does. The LLM reads this to decide when to call it. Be specific: "Search file contents using ripgrep" vs "Search tool". |
| `Schema()` | JSON Schema object defining the tool's parameters. The LLM uses this to construct valid JSON arguments. |
| `Call(args)` | The implementation. Receives JSON-marshalled arguments, returns a string that's fed back to the LLM in the next iteration. |

### `odek.Agent`

The agent runtime returned by `New()`.

```go
type Agent struct { /* unexported */ }

func New(cfg Config) (*Agent, error)

func (a *Agent) Run(ctx context.Context, task string) (string, error)
func (a *Agent) RunWithMessages(ctx context.Context, messages []session.Message) (string, []session.Message, error)
func (a *Agent) Thinking() string
func (a *Agent) SwitchThinking(thinking string)
func (a *Agent) TotalInputTokens() int
func (a *Agent) TotalOutputTokens() int
func (a *Agent) LastCallMetrics() CallMetrics
func (a *Agent) TotalLLMDurationMs() int64
func (a *Agent) Close() error
func (a *Agent) Memory() *memory.MemoryManager
```

### Model identity (v2)

```go
func ProfileLabel(model string) string // returns the model id
func LoadProjectFile() string

const ProjectFileName = "AGENTS.md"
```

v2 has no `KnownProfiles` / `LookupProfile` / `ModelProfile`. Context windows
come from `llm.context_window`, `ListModels`, or a last-resort table for shipped
ids. See [MIGRATION.md](MIGRATION.md) and [PROVIDERS.md](PROVIDERS.md).

`odek.Config` now has `Provider`, `Providers`, `RequestTimeout`, and
`ContextWindow`. `BaseURL` / `APIKey` are selected-provider overrides.

---

## Single-Shot Tasks

```go
result, err := agent.Run(ctx, "How many Go files are in this project?")
```

The agent loop:
1. Sends `task` (with system message + memory context) to the LLM
2. LLM responds with text or a tool call
3. If tool call: executes the tool, feeds result back, repeats
4. If text response: returns it as the final answer

### With custom tools

```go
agent, err := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    Tools:  []odek.Tool{&slackNotifier{}},
})

result, err := agent.Run(ctx, "Send a Slack message saying 'Deploy complete'")
```

### With system prompt

```go
agent, err := odek.New(odek.Config{
    Model:         "deepseek-v4-flash",
    APIKey:        os.Getenv("DEEPSEEK_API_KEY"),
    SystemMessage: "You are a Go code reviewer. Be concise and specific.",
    MaxIterations: 15,
})
```

---

## Multi-Turn Sessions

Use `RunWithMessages` to continue conversations across turns, loading prior message history:

```go
import "github.com/BackendStack21/odek/internal/session"

// First turn
answer, messages, err := agent.RunWithMessages(ctx, []session.Message{
    {Role: "user", Content: "Read the main.go file"},
})

// Second turn — continue the conversation
messages = append(messages, session.Message{Role: "user", Content: "Now refactor it"})
answer, messages, err = agent.RunWithMessages(ctx, messages)

// Third turn — continue again
messages = append(messages, session.Message{Role: "user", Content: "Add error handling"})
answer, messages, err = agent.RunWithMessages(ctx, messages)
```

### Persisting sessions

odek's `session.Store` handles persistence. Use it to save and resume sessions:

```go
import "github.com/BackendStack21/odek/internal/session"

store, _ := session.NewStore()
sess, _ := store.Create(messages, "deepseek-v4-flash", "Refactor auth")

// Later...
sess, _ := store.Load("20260520-abc123")
msgs := sess.GetMessages()
msgs = append(msgs, session.Message{Role: "user", Content: "Add tests"})
answer, allMsgs, err := agent.RunWithMessages(ctx, msgs)
store.Append(sess.ID, allMsgs[len(msgs):])
```

---

## Custom Tools — Complete Walkthrough

### Step 1: Define the struct

```go
type gitLogTool struct{}
```

### Step 2: Implement Name and Description

```go
func (t *gitLogTool) Name() string { return "git_log" }

func (t *gitLogTool) Description() string {
    return "Show recent git commits. Parameters: path (optional, git directory), count (number of commits, default 10). Returns commit hashes, authors, and messages."
}
```

### Step 3: Define the JSON Schema

```go
func (t *gitLogTool) Schema() any {
    return map[string]any{
        "type": "object",
        "properties": map[string]any{
            "path": map[string]any{
                "type":        "string",
                "description": "Git repository path (default: current dir)",
            },
            "count": map[string]any{
                "type":        "integer",
                "description": "Number of commits to show (default: 10)",
                "minimum":     1,
                "maximum":     100,
            },
        },
    }
}
```

### Step 4: Implement Call

```go
func (t *gitLogTool) Call(args string) (string, error) {
    var params struct {
        Path  string `json:"path,omitempty"`
        Count int    `json:"count,omitempty"`
    }
    if err := json.Unmarshal([]byte(args), &params); err != nil {
        return "", fmt.Errorf("git_log: parse args: %w", err)
    }
    if params.Count <= 0 {
        params.Count = 10
    }

    cmd := exec.Command("git", "log", fmt.Sprintf("-%d", params.Count),
        "--oneline", "--pretty=format:%h %an: %s")
    if params.Path != "" {
        cmd.Dir = params.Path
    }

    out, err := cmd.Output()
    if err != nil {
        return fmt.Sprintf("git log error: %v", err), nil
    }
    return string(out), nil
}
```

### Step 5: Register and use

```go
agent, _ := odek.New(odek.Config{
    Model: "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    Tools:  []odek.Tool{&gitLogTool{}},
})

result, _ := agent.Run(ctx, "What changed in the last 5 commits?")
```

### Tool patterns

| Pattern | Description |
|---------|-------------|
| **Zero-allocation descriptors** | `Name()` and `Description()` should be static strings or struct fields. The LLM calls these frequently during schema generation. |
| **Graceful errors** | Return errors as strings, not Go errors, when the tool ran but failed. The LLM reads the string to decide next steps. Return Go errors only for parse failures. |
| **Always return something** | If a tool produces no output, return `"(no output)"` or a descriptive message. The LLM needs a response for every tool call. |
| **JSON Schema constraints** | Use `minimum`, `maximum`, `enum`, `pattern` to constrain LLM output. The stronger the schema, the fewer hallucinated arguments. |
| **Stateless by design** | Tools should not depend on agent state. The LLM passes all context it needs via arguments. |

---

## Memory System (Agent.Memory())

Access persistent facts, buffer, and episodes through the agent's `Memory()` method:

```go
mm := agent.Memory()
if mm == nil {
    // Memory is disabled (MemoryConfig was nil or memory disabled)
    return
}
```

### Facts (persistent text entries)

```go
// Add a fact about the user
mm.AddFact("user", "User prefers snake_case for variable names")
mm.AddFact("env", "Project uses Go 1.25")

// Read all facts
userContent, envContent, err := mm.ReadFacts()

// Update a fact
mm.ReplaceFact("user", "snake_case", "User prefers camelCase for exported names")

// Remove a fact
mm.RemoveFact("user", "snake_case")

// Consolidate related entries using LLM
mm.Consolidate("user")
```

### Session Buffer (short-term conversation memory)

```go
// Append to the running buffer
mm.AppendBuffer("user", "Asked about Go version")
mm.AppendBuffer("assistant", "Responded with 1.25")

// Read buffer lines
lines := mm.BufferLines()

// Clear
mm.ClearBuffer()
```

### Episodes (LLM-extracted session summaries)

```go
// Extract episode from recent messages (typically called on session close)
mm.ExtractEpisode(sessionID, messages)
```

### Full memory lifecycle in a server application

Memory is enabled by default when odek loads a config file with memory settings. Programmatically, the memory manager activates automatically when a `MemoryDir` is set or when using CLI/web modes. Call methods on `agent.Memory()` to access facts, buffer, and episodes:

```go
agent, _ := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: os.Getenv("DEEPSEEK_API_KEY"),
    // Memory is enabled via ~/.odek/config.json (the memory section is
    // operator-only — ./odek.json cannot set it)
})

// Each turn — memory manager is nil if disabled
if mm := agent.Memory(); mm != nil {
    mm.AppendBuffer("user", userMsg[:min(len(userMsg), 100)])
    result, _, _ := agent.RunWithMessages(ctx, messages)
    mm.AppendBuffer("assistant", result[:min(len(result), 100)])
}

---

## Model identity (v2)

v2 has no static profile table. Set `Config.Provider`, `Config.Model`, and
optional `Config.ContextWindow` / `llm.request_timeout_seconds`.
`ProfileLabel` returns the model id. See [MIGRATION.md](MIGRATION.md).

---

## Project Files (AGENTS.md)

odek automatically loads `AGENTS.md` from the working directory and appends it to the system message:

```markdown
# Project Instructions

This project follows:
- Standard Go project layout
- `internal/` for private packages
- Test files alongside source
```

```go
// Disable auto-loading
agent, _ := odek.New(odek.Config{
    NoProjectFile: true,
    // ...
})

// Read manually
content := odek.LoadProjectFile()
```

---

## Token Tracking

```go
result, err := agent.Run(ctx, "Refactor the auth module")

fmt.Printf("Input tokens:  %d\n", agent.TotalInputTokens())
fmt.Printf("Output tokens: %d\n", agent.TotalOutputTokens())
fmt.Printf("Total tokens:  %d\n", agent.TotalInputTokens()+agent.TotalOutputTokens())

m := agent.LastCallMetrics()
if m.GenerationTokensPerSecond > 0 {
    fmt.Printf("Generation:    %.1f tok/s\n", m.GenerationTokensPerSecond)
} else if m.TokensPerSecond > 0 {
    fmt.Printf("Throughput:    %.1f tok/s\n", m.TokensPerSecond)
}
```

`LastCallMetrics` is the last **main think-step** LLM call only (not tools, not side calls). `TokensPerSecond` is end-to-end (`call output / call wall time`); `GenerationTokensPerSecond` is streaming-only (`call output / time after first delta`) and is omitted on the buffered path. Cumulative `TotalOutputTokens` must not be divided by `TotalLLMDurationMs` if you also charged sub-agent or side-call tokens — use `LastCallMetrics` for a single call, or the `tokens_per_second` field on `run_completed` / `run_failed` events for think-step output over summed think-step duration.

Token counts reset on each `Run` / `RunWithMessages` call. For session-level tracking, accumulate across turns:

```go
var sessionInput, sessionOutput int

for _, task := range tasks {
    result, err := agent.Run(ctx, task)
    sessionInput += agent.TotalInputTokens()
    sessionOutput += agent.TotalOutputTokens()
}

fmt.Printf("Session total: %d tokens\n", sessionInput+sessionOutput)
```

---

## Error Handling

### Agent creation failures

```go
agent, err := odek.New(odek.Config{
    Model:  "deepseek-v4-flash",
    APIKey: "", // missing!
})
// err: "odek: no API key for provider \"deepseek\" (set providers.deepseek.api_key, ODEK_API_KEY, or the provider env key)"
```

### Run failures

```go
result, err := agent.Run(ctx, task)
if err != nil {
    if errors.Is(err, context.DeadlineExceeded) {
        // Agent took too long
    }
    if errors.Is(err, context.Canceled) {
        // User cancelled
    }
    // Other errors: LLM API errors, tool failures, etc.
}
```

### Tool errors

Return errors as strings when the tool ran but had a problem:

```go
func (t *myTool) Call(args string) (string, error) {
    out, err := exec.Command("some-tool").Output()
    if err != nil {
        // Return the error as a string — LLM reads it
        return fmt.Sprintf("tool failed: %v\nstderr: %s", err, stderr), nil
    }
    return string(out), nil
}
```

Return Go errors only when the arguments can't be parsed:

```go
func (t *myTool) Call(args string) (string, error) {
    var params struct { ... }
    if err := json.Unmarshal([]byte(args), &params); err != nil {
        // Go error — agent will report it as a system error
        return "", fmt.Errorf("my_tool: parse args: %w", err)
    }
    // ...
}
```

---

## Complete Example

```go
package main

import (
    "context"
    "encoding/json"
    "fmt"
    "os"
    "os/exec"
    "strings"

    "github.com/BackendStack21/odek"
)

// ── Custom tool: file line count ──

type lineCountTool struct{}

func (t *lineCountTool) Name() string { return "line_count" }

func (t *lineCountTool) Description() string {
    return "Count lines in a file. Returns the line count and file size."
}

func (t *lineCountTool) Schema() any {
    return map[string]any{
        "type": "object",
        "properties": map[string]any{
            "path": map[string]any{
                "type":        "string",
                "description": "Path to the file",
            },
        },
        "required": []string{"path"},
    }
}

func (t *lineCountTool) Call(args string) (string, error) {
    var params struct {
        Path string `json:"path"`
    }
    if err := json.Unmarshal([]byte(args), &params); err != nil {
        return "", fmt.Errorf("line_count: %w", err)
    }

    // Count lines with wc (works on any OS with Unix tools)
    cmd := exec.Command("wc", "-l", params.Path)
    out, err := cmd.Output()
    if err != nil {
        return fmt.Sprintf("error: cannot read %q: %v", params.Path, err), nil
    }

    // Parse output: "  42 filename.txt"
    parts := strings.Fields(string(out))
    if len(parts) > 0 {
        return fmt.Sprintf("File %q has %s lines.", params.Path, parts[0]), nil
    }
    return "(no output)", nil
}

// ── Custom tool: Slack notifier ──

type slackNotifyTool struct {
    webhookURL string
}

func (t *slackNotifyTool) Name() string { return "slack_notify" }

func (t *slackNotifyTool) Description() string {
    return "Send a message to the team Slack channel."
}

func (t *slackNotifyTool) Schema() any {
    return map[string]any{
        "type": "object",
        "properties": map[string]any{
            "message": map[string]any{
                "type":        "string",
                "description": "The message to send",
            },
        },
        "required": []string{"message"},
    }
}

func (t *slackNotifyTool) Call(args string) (string, error) {
    var params struct {
        Message string `json:"message"`
    }
    if err := json.Unmarshal([]byte(args), &params); err != nil {
        return "", fmt.Errorf("slack_notify: %w", err)
    }
    // In production, POST to Slack webhook
    return fmt.Sprintf("Sent to Slack: %q", params.Message), nil
}

// ── Main ──

func main() {
    agent, err := odek.New(odek.Config{
        Model:         "deepseek-v4-flash",
        APIKey:        os.Getenv("DEEPSEEK_API_KEY"),
        SystemMessage: "You are a build engineer analyzing Go projects. Use line_count to examine files and slack_notify to report results.",
        MaxIterations: 10,
        Tools: []odek.Tool{
            &lineCountTool{},
            &slackNotifyTool{webhookURL: os.Getenv("SLACK_WEBHOOK")},
        },
    })
    if err != nil {
        fmt.Fprintf(os.Stderr, "odek: %v\n", err)
        os.Exit(1)
    }
    defer agent.Close()

    ctx := context.Background()
    result, err := agent.Run(ctx, "Count lines in main.go, then notify the team")
    if err != nil {
        fmt.Fprintf(os.Stderr, "run: %v\n", err)
        os.Exit(1)
    }
    fmt.Println(result)

    // Track token usage
    fmt.Printf("\n---\nTokens: %d in / %d out\n",
        agent.TotalInputTokens(), agent.TotalOutputTokens())
}
```

---

## Package Reference

All public symbols exported by `github.com/BackendStack21/odek`:

### Functions

| Signature | Description |
|-----------|-------------|
| `New(Config) (*Agent, error)` | Create a new agent with the given configuration |
| `ProfileLabel(string) string` | Display name for a model (the model id in v2) |
| `LoadProjectFile() string` | Read AGENTS.md from working directory |

### Constants

| Symbol | Value | Description |
|--------|-------|-------------|
| `ProjectFileName` | `"AGENTS.md"` | Name of the project instructions file |

### Types

| Type | Description |
|------|-------------|
| `Config` | Agent configuration (Provider, Model, APIKey, Tools, …) |
| `Agent` | Agent runtime with Run, Close, Memory methods |
| `Tool` | Plugin interface: Name, Description, Schema, Call |

---

## Import Path

```go
import "github.com/BackendStack21/odek"
```

```
module github.com/your-project

go 1.25.0

require github.com/BackendStack21/odek v0.16.1
```

All `internal/` packages (`internal/llmclient`, `internal/memory`, `internal/skills`, `internal/config`, `internal/session`, `internal/danger`, `internal/resource`, `internal/render`, `internal/ws`) are not importable outside the module due to Go's `internal` package visibility rules.


## Web task supervision

The serve API also exposes `GET /api/workspace`, strict session-authenticated
`GET /api/sessions/{id}/recovery`, and
`GET /api/schedules/preview?cron=…&timezone=…`. Recovery checks revision and
generation under execution ownership before continuing. WebSocket prompts and
`POST /api/prompt` accept tighter `limits`; they cannot raise operator caps or
supply prices. Session detail/export includes bounded, redacted `decisions`
separate from the model transcript; the `command` of an approval decision is
the sanitized text the human was shown (control, bidi and invisible characters
escaped, long values shortened), not the raw bytes. Run list/detail includes a redacted `task`
label. See [WEBUI.md](WEBUI.md#task-supervision-api-additions) for the complete
wire contract and [v2.29.0 release notes](https://github.com/BackendStack21/odek/releases/tag/v2.29.0) for the cumulative UI changes.
