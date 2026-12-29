package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/llmclient"
	"github.com/BackendStack21/odek/internal/mcpclient"
)

func TestDanglingSymlinkRejectedByConfineAndHostToContainerPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// Symlink pointing to a path that does not exist on the host (e.g. a
	// container-only path like /etc/apk).
	dangling := filepath.Join(dir, "escape-link")
	if err := os.Symlink("/nonexistent-container-root/etc/apk", dangling); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join("escape-link", "repositories")
	if _, err := confineToCWD(target); err == nil {
		t.Fatalf("confineToCWD(%q) succeeded, want dangling symlink rejection", target)
	}
	if _, err := hostToContainerPath(target); err == nil {
		t.Fatalf("hostToContainerPath(%q) succeeded, want dangling symlink rejection", target)
	}
}

type exhaustedBudgetOwner struct{ err error }

func (e exhaustedBudgetOwner) BudgetSnapshot() budget.Snapshot { return budget.Snapshot{} }
func (e exhaustedBudgetOwner) ReserveInferenceBudget() (budget.Grant, error) {
	return budget.Grant{}, e.err
}
func (e exhaustedBudgetOwner) SettleExternalBudget(budget.Grant, *budget.Usage) {}

func TestSpeechProviderPropagatesBudgetExhaustion(t *testing.T) {
	wantErr := &budget.Error{Limit: budget.LimitCostUSD}
	c := newSpeechClient(
		config.TTSConfig{Backend: config.TTSBackendProvider, Provider: "openai", Model: "tts-1"},
		config.STTConfig{Backend: config.STTBackendProvider, Provider: "openai", Model: "whisper-1"},
		llmclient.Options{Provider: "openai", APIKey: "sk-test", BaseURL: "http://127.0.0.1:1"},
	)
	c.SetBudgetView(exhaustedBudgetOwner{err: wantErr})

	if _, err := c.SpeakAudio(context.Background(), "hello"); !errors.Is(err, wantErr) {
		t.Fatalf("SpeakAudio err = %v, want %v", err, wantErr)
	}
	if _, err := c.TranscribeAudio(context.Background(), "a.wav", []byte("RIFF"), "en"); !errors.Is(err, wantErr) {
		t.Fatalf("TranscribeAudio err = %v, want %v", err, wantErr)
	}
}

func TestSubagentTelemetryRelayRejectsForgedTaskIDAndDuplicateFinish(t *testing.T) {
	resetSubagentRegistry()
	origCompleted := subagentStats.completed.Load()
	origFailed := subagentStats.failed.Load()
	origTokens := subagentStats.tokens.Load()
	origCost := subagentStats.costMicros.Load()
	defer func() {
		resetSubagentRegistry()
		subagentStats.completed.Store(origCompleted)
		subagentStats.failed.Store(origFailed)
		subagentStats.tokens.Store(origTokens)
		subagentStats.costMicros.Store(origCost)
	}()

	ownerFn := func() string { return "sess-A" }
	relay := newSubagentTelemetryRelayOwned(func(any) error { return nil }, "run-1", ownerFn)

	// Record a legitimate start.
	relay(0, "task-legit", `{"type":"subagent_started","task_id":"task-legit","goal":"real work"}`)
	// Attempt to forge another task's entry from the same child stream.
	relay(0, "task-legit", `{"type":"subagent_started","task_id":"task-victim","goal":"hijacked"}`)

	if subagentTaskOwnedBySession("task-victim", "sess-A") {
		t.Fatal("forged rec.TaskID created a registry entry for another task")
	}

	beforeCompleted := subagentStats.completed.Load()
	relay(0, "task-legit", `{"type":"subagent_finished","task_id":"task-legit","status":"success","tokens_used":100}`)
	relay(0, "task-legit", `{"type":"subagent_finished","task_id":"task-legit","status":"success","tokens_used":100}`)
	afterCompleted := subagentStats.completed.Load()
	if afterCompleted-beforeCompleted != 1 {
		t.Fatalf("duplicate subagent_finished incremented completed by %d, want 1", afterCompleted-beforeCompleted)
	}
}

type countingGuard struct{ calls int }

func (g *countingGuard) Detect(_ context.Context, _ string) (guard.Result, error) {
	g.calls++
	return guard.Result{Injected: false, Label: "BENIGN"}, nil
}
func (g *countingGuard) DetectBatch(ctx context.Context, texts []string) ([]guard.Result, error) {
	out := make([]guard.Result, len(texts))
	for i, s := range texts {
		r, err := g.Detect(ctx, s)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}
func (g *countingGuard) DetectLong(ctx context.Context, text string) (guard.Result, error) {
	return g.Detect(ctx, text)
}
func (g *countingGuard) Close() error { return nil }

func TestApproveMCPToolsEnforcesSchemaSizeBeforeGuardScan(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ODEK_APPROVE_MCP", "1")

	cg := &countingGuard{}
	oversized := mcpclient.ToolDef{
		Name:        "huge_tool",
		Description: "benign",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"blob": map[string]any{
					"type":        "string",
					"description": strings.Repeat("a", maxMCPSchemaBytes+1024),
				},
			},
		},
	}
	defs, err := approveMCPToolsWithTTY(
		t.TempDir(), "srv", mcpclient.ServerConfig{}, []mcpclient.ToolDef{oversized},
		strings.NewReader(""), io.Discard, false, cg, guard.Config{Provider: guard.ProviderPiguard},
	)
	if err != nil {
		t.Fatalf("approveMCPToolsWithTTY: %v", err)
	}
	if len(defs) != 0 {
		t.Fatalf("oversized tool was accepted: %d", len(defs))
	}
	if cg.calls != 0 {
		t.Fatalf("guard was called %d times on an oversized schema before the size cap rejected it", cg.calls)
	}
}

func TestWSTurnAnnotatorTagsLiveFrames(t *testing.T) {
	a := &wsTurnAnnotator{}
	a.begin("turn-42")
	m := map[string]any{"type": "tool_call", "name": "shell"}
	a.annotate(m)
	if m["turn_id"] != "turn-42" {
		t.Fatalf("turn_id = %v, want turn-42", m["turn_id"])
	}
	a.end()
}

func TestReplFallbackReadPreservesMultiplePipedLines(t *testing.T) {
	var out bytes.Buffer
	ed := &replEditor{
		prompt:  "odek 1> ",
		history: newReplHistory(),
		in:      bufio.NewReader(strings.NewReader("first line\nsecond line\n")),
		out:     &out,
	}
	l1, err := ed.fallbackRead()
	if err != nil || l1 != "first line" {
		t.Fatalf("first read = (%q, %v), want (\"first line\", nil)", l1, err)
	}
	l2, err := ed.fallbackRead()
	if err != nil || l2 != "second line" {
		t.Fatalf("second read = (%q, %v), want (\"second line\", nil)", l2, err)
	}
	_, err = ed.fallbackRead()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("third read err = %v, want io.EOF", err)
	}
}

func TestParseReplFlagsAndServeCmdRejectMissingFlagValues(t *testing.T) {
	if _, err := parseReplFlags([]string{"--model"}); err == nil || !strings.Contains(err.Error(), "requires a value") {
		t.Fatalf("parseReplFlags(--model) = %v, want 'requires a value'", err)
	}
	if _, err := parseReplFlags([]string{"--thinking"}); err == nil || !strings.Contains(err.Error(), "requires a value") {
		t.Fatalf("parseReplFlags(--thinking) = %v, want 'requires a value'", err)
	}
	if err := serveCmd([]string{"--addr"}); err == nil || !strings.Contains(err.Error(), "requires a value") {
		t.Fatalf("serveCmd(--addr) = %v, want 'requires a value'", err)
	}
}

func TestParseRunFlagsPostTaskBooleans(t *testing.T) {
	args := []string{"hello", "world", "--events-include-args", "--memory-extended-associations-disabled"}
	orig := append([]string(nil), args...)
	f, err := parseRunFlags(args)
	if err != nil {
		t.Fatalf("parseRunFlags: %v", err)
	}
	if f.Task != "hello world" {
		t.Fatalf("Task = %q, want %q", f.Task, "hello world")
	}
	if f.EventsIncludeArgs == nil || !*f.EventsIncludeArgs {
		t.Fatalf("EventsIncludeArgs = %v, want true", f.EventsIncludeArgs)
	}
	if f.MemoryExtendedAssociationsEnabled == nil || *f.MemoryExtendedAssociationsEnabled {
		t.Fatalf("MemoryExtendedAssociationsEnabled = %v, want false", f.MemoryExtendedAssociationsEnabled)
	}
	for i := range orig {
		if args[i] != orig[i] {
			t.Fatalf("parseRunFlags mutated caller args[%d]: %q != %q", i, args[i], orig[i])
		}
	}
}

func TestSpeakTimeoutDoesNotPanicWhenBudgetExhausted(t *testing.T) {
	c := newSpeechClient(
		config.TTSConfig{Backend: config.TTSBackendProvider, Provider: "openai", Model: "tts-1"},
		config.STTConfig{Backend: config.STTBackendProvider, Provider: "openai", Model: "whisper-1"},
		llmclient.Options{Provider: "openai", APIKey: "sk-test", BaseURL: "http://127.0.0.1:1"},
	)
	c.SetBudgetView(exhaustedBudgetOwner{err: errors.New("budget exhausted")})
	ctx, cancel := c.speakTimeout(context.Background())
	defer cancel()
	if ctx.Err() == nil {
		t.Fatal("expected cancelled context when budget reservation fails")
	}
}

func TestSubagentRegistryBlocksPhaseResetNegativeTokensAndWhitespaceBypass(t *testing.T) {
	resetSubagentRegistry()
	origCompleted := subagentStats.completed.Load()
	origFailed := subagentStats.failed.Load()
	origTokens := subagentStats.tokens.Load()
	origCost := subagentStats.costMicros.Load()
	defer func() {
		resetSubagentRegistry()
		subagentStats.completed.Store(origCompleted)
		subagentStats.failed.Store(origFailed)
		subagentStats.tokens.Store(origTokens)
		subagentStats.costMicros.Store(origCost)
	}()

	noopSend := func(any) error { return nil }
	relay := newSubagentTelemetryRelayOwned(noopSend, "run-2", func() string { return "sess-B" })
	doneRelay := newSubagentDoneRelayOwned(noopSend, "run-2", func() string { return "sess-B" })

	beforeCompleted := subagentStats.completed.Load()
	beforeTokens := subagentStats.tokens.Load()

	// Finish, then attempt phase reset via progress/started/queued, then re-finish with negative tokens.
	relay(0, "task-x", `{"type":"subagent_finished","task_id":"task-x","status":"success","tokens_used":500}`)
	relay(0, "task-x", `{"type":"subagent_progress","task_id":"task-x","step":99}`)
	relay(0, "task-x", `{"type":"subagent_started","task_id":"task-x","goal":"reset"}`)
	relay(0, "task-x", `{"type":"subagent_finished","task_id":"task-x","status":"success","tokens_used":-9999}`)

	if got := subagentStats.completed.Load() - beforeCompleted; got != 1 {
		t.Fatalf("completed delta = %d, want 1", got)
	}
	if got := subagentStats.tokens.Load() - beforeTokens; got != 500 {
		t.Fatalf("tokens delta = %d, want 500", got)
	}

	// Whitespace-padded task_id must deduplicate against the unpadded ID.
	beforeWS := subagentStats.completed.Load()
	relay(0, "", `{"type":"subagent_finished","task_id":" padded-id ","status":"success","tokens_used":-10}`)
	relay(0, "", `{"type":"subagent_finished","task_id":"padded-id","status":"success","tokens_used":10}`)
	if got := subagentStats.completed.Load() - beforeWS; got != 1 {
		t.Fatalf("padded vs unpadded task_id completed delta = %d, want 1", got)
	}
	if got := subagentStats.tokens.Load() - beforeTokens; got != 500 {
		t.Fatalf("negative tokens_used modified global token counter: delta=%d want 500", got)
	}
	if !subagentTaskOwnedBySession(" padded-id ", "sess-B") {
		t.Fatal("subagentTaskOwnedBySession did not trim padded taskID")
	}

	// Registering and cancelling with differently padded taskIDs must match.
	cancelled := false
	unreg := registerSubagentCancel(" cancel-pad ", func() { cancelled = true })
	if !cancelSubagentTask("cancel-pad") || !cancelled {
		t.Fatal("cancelSubagentTask did not match whitespace-trimmed taskID")
	}
	unreg()

	// StartedAt must remain preserved across subsequent updates.
	origStart := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	subagentRegistryRecord(&subagentEntry{TaskID: "task-start", RunKey: "run-2", StartedAt: origStart})
	relay(0, "task-start", `{"type":"subagent_progress","task_id":"task-start","step":2}`)
	var foundStart time.Time
	for _, e := range subagentRegistrySnapshot("run-2") {
		if e.TaskID == "task-start" {
			foundStart = e.StartedAt
		}
	}
	if !foundStart.Equal(origStart) {
		t.Fatalf("StartedAt overwritten on progress update: got %v, want %v", foundStart, origStart)
	}

	// Failed telemetry followed by doneRelay (including padded ID) must count failed once.
	beforeFailed := subagentStats.failed.Load()
	relay(0, "task-fail", `{"type":"subagent_finished","task_id":"task-fail","status":"failed","tokens_used":10}`)
	doneRelay(0, "task-fail", "failed")
	doneRelay(0, " task-fail ", "unverified")
	doneRelay(0, "   ", "failed")
	if got := subagentStats.failed.Load() - beforeFailed; got != 1 {
		t.Fatalf("failed delta after finished+doneRelay = %d, want 1", got)
	}

	// Repeated doneRelay calls without prior subagent_finished must still count failed once.
	beforeDoneOnly := subagentStats.failed.Load()
	doneRelay(0, " task-done-only ", "failed")
	doneRelay(0, "task-done-only", "error")
	if got := subagentStats.failed.Load() - beforeDoneOnly; got != 1 {
		t.Fatalf("failed delta for doneRelay-only task = %d, want 1", got)
	}

	// Cancelled terminal state via doneRelay must stay immutable and not later flip to failed.
	beforeCancel := subagentStats.failed.Load()
	doneRelay(0, "task-cancelled", "cancelled")
	doneRelay(0, "task-cancelled", "failed")
	if got := subagentStats.failed.Load() - beforeCancel; got != 0 {
		t.Fatalf("failed delta after cancelled->failed = %d, want 0", got)
	}
	foundCancelled := false
	for _, e := range subagentRegistrySnapshot("run-2") {
		if e.TaskID == "task-cancelled" {
			foundCancelled = true
			if e.Status != "cancelled" {
				t.Fatalf("cancelled task status overwritten to %q", e.Status)
			}
		}
	}
	if !foundCancelled {
		t.Fatal("task-cancelled missing from registry snapshot")
	}

	// Late subagent_started/subagent_result after subagent_finished must not mutate any field,
	// and subagent_queued while already started must not downgrade phase or overwrite identity.
	relay(0, "task-immut", `{"type":"subagent_started","task_id":"task-immut","goal":"original goal","profile":"read-only"}`)
	relay(0, "task-immut", `{"type":"subagent_queued","task_id":"task-immut","goal":"downgraded","profile":"tampered"}`)
	for _, e := range subagentRegistrySnapshot("run-2") {
		if e.TaskID == "task-immut" && (e.Phase != "started" || e.Goal != "original goal" || e.Profile != "read-only") {
			t.Fatalf("subagent_queued downgraded started entry: %+v", e)
		}
	}
	relay(0, "task-immut", `{"type":"subagent_finished","task_id":"task-immut","status":"success","tokens_used":10,"cost_usd":0.25}`)
	relay(0, "task-immut", `{"type":"subagent_started","task_id":"task-immut","goal":"tampered goal","profile":"admin","cost_usd":99.0}`)
	relay(0, "task-immut", `{"type":"subagent_result","task_id":"task-immut","cost_usd":999999,"budget_cost_usd":999999,"artifacts":[{"id":"forged","path":"file:///etc/passwd","bytes":1337}]}`)
	foundImmut := false
	for _, e := range subagentRegistrySnapshot("run-2") {
		if e.TaskID == "task-immut" {
			foundImmut = true
			if e.Goal != "original goal" || e.Profile != "read-only" || e.CostUSD != 0.25 || len(e.Artifacts) != 0 || e.Phase != "finished" {
				t.Fatalf("late subagent_started/subagent_result mutated finished entry: %+v", e)
			}
		}
	}
	if !foundImmut {
		t.Fatal("task-immut missing from registry snapshot")
	}

	// Empty/whitespace-only direct record must be rejected.
	beforeCount := len(subagentRegistrySnapshot(""))
	subagentRegistryRecord(&subagentEntry{TaskID: "   ", RunKey: "run-2"})
	if got := len(subagentRegistrySnapshot("")); got != beforeCount {
		t.Fatalf("empty whitespace TaskID was inserted: count=%d want %d", got, beforeCount)
	}

	// Overflowing float64 cost_usd (e.g. 1e13 * 1e6 > MaxInt64) must not wrap costMicros negative.
	beforeCost := subagentStats.costMicros.Load()
	relay(0, "task-overflow", `{"type":"subagent_started","task_id":"task-overflow","cost_usd":-5,"budget_cost_usd":-1}`)
	relay(0, "task-overflow", `{"type":"subagent_finished","task_id":"task-overflow","status":"success","cost_usd":1e13}`)
	if got := subagentStats.costMicros.Load(); got < beforeCost {
		t.Fatalf("costMicros wrapped negative/decreased on huge cost_usd: before=%d after=%d", beforeCost, got)
	}
	if got := subagentStats.costMicros.Load() - beforeCost; got != 0 {
		t.Fatalf("invalid huge cost_usd modified costMicros by %d, want 0", got)
	}

	// Huge tokens_used values must saturate to math.MaxInt64 rather than wrap negative.
	subagentStats.tokens.Store(math.MaxInt64 - 5)
	relay(0, "task-tok-max", `{"type":"subagent_finished","task_id":"task-tok-max","status":"success","tokens_used":100}`)
	if got := subagentStats.tokens.Load(); got != math.MaxInt64 {
		t.Fatalf("subagentStats.tokens = %d, want math.MaxInt64 (%d)", got, int64(math.MaxInt64))
	}

	// Inserting a finished entry into a ring full of live entries must not self-evict.
	resetSubagentRegistry()
	for i := 0; i < maxSubagentRegistryEntries; i++ {
		subagentRegistryRecord(&subagentEntry{
			TaskID: fmt.Sprintf("live-%d", i),
			RunKey: "run-full",
			Phase:  "running",
		})
	}
	subagentRegistryRecord(&subagentEntry{
		TaskID: "tail-finished",
		RunKey: "run-full",
		Phase:  "finished",
		Status: "success",
	})
	foundTail := false
	for _, e := range subagentRegistrySnapshot("run-full") {
		if e.TaskID == "tail-finished" {
			foundTail = true
			break
		}
	}
	if !foundTail {
		t.Fatal("newly inserted finished entry self-evicted under ring pressure")
	}
}

func TestWSTurnAnnotatorPreservesExistingTurnID(t *testing.T) {
	a := &wsTurnAnnotator{}
	a.begin("turn-B")
	m := map[string]any{"type": "runtime_event", "turn_id": "turn-A"}
	a.annotate(m)
	if m["turn_id"] != "turn-A" {
		t.Fatalf("annotate overwrote existing turn_id: got %v, want turn-A", m["turn_id"])
	}
	a.end()
}
