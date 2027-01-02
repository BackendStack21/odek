package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/artifact"
	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/events"
	"github.com/BackendStack21/odek/internal/loop"
)

// delegateTasksTool is a built-in tool that spawns sub-agent OS processes
// to work on focused sub-tasks in parallel. Each sub-agent gets its own
// process, config, and context window.
//
// The tool serializes tasks to temp files and calls odek subagent for each.
// Sub-agents run in parallel up to maxConcurrency. Results are collated
// and returned to the calling agent as a formatted summary.
type delegateTasksTool struct {
	// ctxTool embeds the agent-context plumbing. This tool previously
	// reimplemented SetContext with a bare field — a data race when the
	// loop emits two delegate_tasks calls in one turn (parallel goroutines
	// calling SetContext on the shared instance), exactly the bug ctxTool
	// exists to prevent (2026-08 audit).
	ctxTool

	maxConcurrency int

	// sharedSem is the process-wide child limiter wired by builtinTools
	// (sharedChildSem): provider plans are account-wide, so every
	// delegate_tasks instance in the process — sibling tool calls in one
	// parallel batch, and concurrent serve sessions — shares a single
	// subagent.max_concurrency bound. Nil (bare-struct tests) falls back
	// to a private per-call semaphore.
	sharedSem chan struct{}
	runTaskFn func(taskIdx int, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir string) string
	odekPath  string // path to the odek binary
	apiKey    string // re-injected into sub-agent environment
	timeout   time.Duration

	// sessionID is the parent agent's session id, stamped via SetSessionID
	// (Agent.SetToolSessionID) at every surface that knows the session —
	// serve rebinds per prompt because a connection can switch sessions.
	// Artifact outputs file under <artifactsRoot>/<sessionID>/<taskID>/ so
	// session deletion cascades; empty or invalid means the defensive
	// "unfiled" subtree, which the janitor sweeps at task granularity.
	sessionID string

	// sandboxed is set when the parent's sandbox came up: every spawned
	// child is then required to sandbox itself (ODEK_SANDBOX=true in its
	// environment, so setup failure is fatal), whatever its own config says.
	sandboxed bool
	sessMu    sync.Mutex

	// childSandbox is the parent's resolved container posture, stamped into
	// every task file so a child's container is never weaker than the
	// parent's (read-only mount, image, network, limits, user).
	childSandbox *taskSandboxPosture
	// childToolFilter is the tool filter the parent was configured with (nil
	// when it has none). A child applies it and can never regain a tool the
	// parent was configured without.
	childToolFilter *config.ToolConfig

	// artifactsRoot is the artifacts home (~/.odek/artifacts in production,
	// wired in builtinTools). When empty, no artifact dirs are created and
	// tasks run without the artifact channel — the bare-struct tests stay
	// side-effect free.
	artifactsRoot string

	// artifactReadAvailable mirrors artifactReadEnabled(tcfg) at construction:
	// the truncation marker's next-action hint names artifact_read ONLY when
	// this process actually has the tool (mid-tree parents don't — R2-3).
	artifactReadAvailable bool

	// profiles carries the operator's resolved capability profiles
	// for parent-side fail-closed validation: an unknown profile name must
	// fail the task BEFORE a child is spawned. Nil = operator defined no
	// profiles; the child remains the fail-closed authority in that case.
	profiles map[string]config.ProfileConfig

	// LLM identity stamped into the task envelope so the child does not
	// LoadConfig into a different provider than the parent.
	provider string
	model    string
	baseURL  string

	// maxDepth caps delegation nesting: a process at depth N (its own
	// level, stamped by its parent via ODEK_SUBAGENT_DEPTH) may only spawn
	// children while N+1 <= maxDepth. 0 = uncapped (legacy/test default).
	maxDepth int

	// budgetInherit is config.BudgetInheritOperator (default) or
	// config.BudgetInheritShare: in share mode the run's remaining
	// budget is written into each task file so the child enforces
	// min(operator limits, parent remaining).
	budgetInherit string

	// budgetView is the parent engine's budget view, injected by odek.New
	// for tools implementing SetBudgetView. Guarded: tool calls may run in
	// parallel goroutines.
	budgetMu   sync.Mutex
	budgetView budget.View

	// selfTrust is THIS process's own effective trust level: stamped
	// into every spawned task file so trust cannot increase downward.
	// Empty = top-level operator run (trusted).
	selfTrust string

	// selfMaxRisk is THIS sub-agent process's own effective risk cap:
	// stamped into every spawned task file so a child's cap cannot be
	// escaped by delegating again. Empty = no inherited cap (top-level run).
	selfMaxRisk string

	// telegramChatID, when non-zero, is stamped into every spawned task file
	// so children enforce the parent Telegram chat's media read scope.
	telegramChatID int64

	// eventMu/emitEventFn carry the runtime event emitter injected by
	// odek.New (SetEventEmitter); used to surface child denials as
	// subagent_denied events.
	eventMu      sync.Mutex
	emitEventFn  func(events.Event)
	eventContext events.Context

	// OnSubagentLog, if set, is called with each NDJSON progress line
	// emitted by a sub-agent. taskIdx is the index within the current
	// batch; taskID is the correlation id stamped into the task envelope
	// and echoed by protocol-2 children on every record. Used by the WebUI
	// for live log streaming.
	OnSubagentLog func(taskIdx int, taskID string, line string)

	// OnSubagentDone, if set, is called ONCE when a sub-agent terminates
	// WITHOUT a parsed result (user cancel, turn cancel, timeout,
	// flood-kill, crash) — the cases where the child cannot emit its own
	// subagent_finished record. serve wires it to the registry/WS done
	// relay so cards do not stay "running" forever. Not called when the
	// child reported its own finish. Signature: (taskIdx, taskID, status).
	OnSubagentDone func(taskIdx int, taskID string, status string)
}

// SetSessionID records the parent agent's session id so per-task artifact
// dirs file under artifacts/<session_id>/ (session deletion then cascades
// over them). Guarded because serve rebinds between prompts — a connection
// can session_switch while parallel Call goroutines read the current id.
func (t *delegateTasksTool) SetSessionID(id string) {
	t.sessMu.Lock()
	t.sessionID = id
	t.sessMu.Unlock()
}

// getSessionID returns the currently bound parent session id ("" when
// none — tasks then file under the defensive unfiled bucket).
func (t *delegateTasksTool) getSessionID() string {
	t.sessMu.Lock()
	defer t.sessMu.Unlock()
	return t.sessionID
}

// CancelTask cancels the running sub-agent for taskID (user-initiated
// stop, e.g. the WebUI card stop button). The per-task cancel func lives
// in the process-global stop control registry, so any holder of the
// tool's process can resolve it — same model as session prompt cancels.
// Returns false when no such task is live (unknown id, already finished,
// or the child exited before the stop arrived).
// emitSubagentQueued records + fans out the queued phase for a task that
// delegate_tasks accepted but has not spawned yet (concurrency ceiling).
// It synthesizes the same record shape the telemetry line relay parses, so
// registry state and WS subagent_state fan-out stay on one path. profile
// and max_risk carry the DECLARED values here; the child's started record
// overwrites them with the effective post-clamp values.
func (t *delegateTasksTool) emitSubagentQueued(taskIdx int, taskID, goal, profile, maxRisk string) {
	t.emitSubagentEvent(events.Event{Type: "subagent_queued", TaskID: taskID, Data: map[string]any{"task_index": taskIdx, "profile": profile, "max_risk": maxRisk}})
	if t.OnSubagentLog == nil {
		return // no wire attached (bare-struct tests, non-serve runs)
	}
	rec := map[string]any{"type": "subagent_queued", "goal": goal}
	if profile != "" {
		rec["profile"] = profile
	}
	if maxRisk != "" {
		rec["max_risk"] = maxRisk
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	t.OnSubagentLog(taskIdx, taskID, string(b))
}

func (t *delegateTasksTool) CancelTask(taskID string) bool {
	return cancelSubagentTask(taskID)
}

func (t *delegateTasksTool) Name() string { return "delegate_tasks" }

// SetBudgetView is called by odek.New for tools implementing the budget
// interface: it hands the tool a view of the run's remaining budget, used
// when subagent.budget_inherit is "share" to pass headroom to children.
func (t *delegateTasksTool) SetBudgetView(v budget.View) {
	t.budgetMu.Lock()
	defer t.budgetMu.Unlock()
	t.budgetView = v
}

// SetEventEmitter is called by odek.New for tools implementing the
// emitter interface: it hands the tool the runtime event stream so child
// denials surface as subagent_denied events.
func (t *delegateTasksTool) SetEventEmitter(fn func(events.Event)) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	t.emitEventFn = fn
}

func (t *delegateTasksTool) Description() string {
	return `Spawn sub-agent processes for independent sub-tasks. Each child has a fresh context — put everything it needs in goal/context. Children never prompt for approvals (denials are listed). Trust never increases downward. Depth is capped. Set a task's optional model to select another model from the same configured provider (for example, a faster model for a simple reviewer); omitted inherits the parent model.

Result delivery — two channels per sub-agent:
- Headline: the sub-agent's final answer, capped at ~2000 characters keeping the END (verdicts, next actions) — a leading … marks the cut.
- Artifacts: validated file deliverables (id, type, size, one-line summary). text/* ≤32 KB is inlined; fetch the rest with artifact_read(id). For artifact-heavy work, set guidance to write a flat file in your artifact dir and keep the final answer to a short headline.`
}

func (t *delegateTasksTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"tasks": map[string]any{
				"type":        "array",
				"description": "Array of sub-tasks to execute. All run in parallel up to max concurrency.",
				"minItems":    1,
				"maxItems":    8,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"goal": map[string]any{
							"type":        "string",
							"description": "Required. The specific goal for this sub-agent. Be precise: what to build, where, and key constraints.",
						},
						"context": map[string]any{
							"type":        "string",
							"description": "Optional. Background context: file paths, architecture decisions, API contracts.",
						},
						"guidance": map[string]any{
							"type":        "string",
							"description": "Optional. How the child should approach the task (not a system-prompt override). For output-heavy work: deliver as a flat file in your artifact dir, final answer a short headline.",
						},
						"trust_level": map[string]any{
							"type":        "string",
							"enum":        []string{"trusted", "untrusted"},
							"description": "Trust level of the goal/context strings. Omitted = \"untrusted\" (safer). Set \"trusted\" only when all of goal/context is internally sourced — no fetched pages, outside-CWD files, or MCP tool output.",
						},
						"max_risk": map[string]any{
							"type":        "string",
							"enum":        []string{"safe", "local_write", "system_write", "destructive", "code_execution", "network_egress", "network_upload", "install", "blocked"},
							"description": "Optional cap on the sub-agent's allowed risk class; calls above it are denied without prompting.",
						},
						"profile": map[string]any{
							"type":        "string",
							"description": "Optional. Operator-defined capability profile name (profiles config); its max_risk/allowlist/tool-filter override global config. Call list_subagent_profiles first to pick one. Omitted = subagent.default_profile.",
						},
						"model": map[string]any{
							"type":        "string",
							"minLength":   1,
							"maxLength":   256,
							"description": "Optional. Model name for this child task. Omitted = inherit the parent model.",
						},
					},
					"required": []string{"goal"},
				},
			},
			"description": map[string]any{
				"type":        "string",
				"description": "Optional. Explain why you're delegating these tasks. Shown in logs for debugging.",
			},
		},
		"required": []string{"tasks"},
	}
}

func (t *delegateTasksTool) Call(args string) (string, error) {
	// F: per-run registry floor — this call's artifacts stay resolvable for
	// the whole collation, even if concurrent sessions pressure the registry.
	runMark := beginArtifactRegistryRun()
	defer endArtifactRegistryRun(runMark)

	var input struct {
		Tasks []struct {
			Goal       string  `json:"goal"`
			Context    string  `json:"context"`
			Guidance   string  `json:"guidance,omitempty"`
			TrustLevel string  `json:"trust_level,omitempty"`
			MaxRisk    string  `json:"max_risk,omitempty"`
			Profile    string  `json:"profile,omitempty"`
			Model      *string `json:"model,omitempty"`
		} `json:"tasks"`
		Description string `json:"description,omitempty"`
	}
	if err := json.Unmarshal([]byte(args), &input); err != nil {
		return fmt.Sprintf(`{"error":"parse failed: %v"}`, err), nil
	}
	if len(input.Tasks) == 0 {
		return `{"error":"no tasks provided"}`, nil
	}
	if len(input.Tasks) > 8 {
		return `{"error":"max 8 tasks per call"}`, nil
	}
	selectedModels := make([]string, len(input.Tasks))
	for i, task := range input.Tasks {
		if task.Model == nil {
			continue
		}
		model, err := validateSubagentModel(*task.Model)
		if err != nil {
			return fmt.Sprintf(`{"error":"task %d model: %v"}`, i+1, err), nil
		}
		selectedModels[i] = model
	}
	// Trust is provenance-derived, not model-declarable. Once this run has
	// ingested external content, a tool call cannot label attacker-derived
	// goal/context as trusted to recover MCP access or a looser child policy.
	if !loop.IngestProvenanceTracked(t.toolCtx()) || loop.UntrustedIngested(t.toolCtx()) {
		for i := range input.Tasks {
			input.Tasks[i].TrustLevel = "untrusted"
		}
	}

	// Delegation depth cap: refuse to fan out beyond the configured
	// nesting limit. Fail the whole call — every task would hit the same
	// wall, and the parent is better served by the error than by N
	// identical failures.
	depth := subagentDepth()
	if t.maxDepth > 0 && depth >= t.maxDepth {
		return fmt.Sprintf(`{"error":"delegation depth limit reached (depth %d, max %d); do this work yourself instead of delegating"}`, depth, t.maxDepth), nil
	}

	// Run sub-agents in parallel with a concurrency limit. sem is the
	// process-wide shared limiter when wired (provider plans are
	// account-wide — sibling delegate_tasks calls in one batch and
	// concurrent serve sessions share it); bare-struct tests fall back to
	// a private per-call semaphore. Capacity < 1 is normalized to 1: an
	// unbuffered channel would deadlock the acquire-before-spawn loop.
	results := make([]string, len(input.Tasks))
	dirs := make([]string, len(input.Tasks))    // per-task artifact dirs (parent-created)
	taskIDs := make([]string, len(input.Tasks)) // per-task unique ids (artifact registry keys)
	sem := t.concurrencySem()
	var mu sync.Mutex
	var wg sync.WaitGroup
	t.eventMu.Lock()
	emitFn := t.emitEventFn
	t.eventMu.Unlock()

	// Snapshot the parent session id once so a mid-batch session switch
	// cannot split artifact directory creation from registry registration.
	sessionID := t.getSessionID()

	for i, task := range input.Tasks {
		// Task id is minted HERE (not inside runTask) so the per-task
		// artifact dir can be created serially and correlated with the id
		// the child echoes on every telemetry record.
		taskID := newTaskID()
		taskIDs[i] = taskID
		// Wire v2: record + emit the queued phase BEFORE acquiring a
		// limiter slot, so clients see every accepted task immediately —
		// including the ones still waiting for a concurrency slot.
		t.emitSubagentQueued(i, taskID, task.Goal, task.Profile, task.MaxRisk)
		// Per-task artifact dir is created serially (MkdirAll idempotent, but
		// serial keeps 0700 semantics obvious) and captured by the goroutine.
		// Skipped entirely when no artifacts root is wired (bare-struct tests).
		if t.artifactsRoot != "" {
			if d, dirErr := taskArtifactDir(t.artifactsRoot, sessionID, taskID); dirErr == nil {
				dirs[i] = d
			}
		}
		queuedAt := time.Now()
		waitEmit := emitFn
		if emitFn != nil {
			waitEmit = func(ev events.Event) {
				ev.TaskID = taskID
				ev.ParentTaskID = t.childEventContext(taskID).ParentTaskID
				emitFn(ev)
			}
		}
		if !t.acquireSem(t.toolCtx(), sem, waitEmit, i) {
			t.emitSubagentEvent(events.Event{Type: "subagent_failed", TaskID: taskID, Data: map[string]any{"error_class": "cancelled", "duration_seconds": time.Since(queuedAt).Seconds()}})
			if t.OnSubagentDone != nil {
				t.OnSubagentDone(i, taskID, "cancelled")
			}
			mu.Lock()
			results[i] = `{"status":"cancelled","error":"parent context cancelled while waiting for sub-agent concurrency slot","summary":"","files_changed":null,"iterations":0,"tokens_used":0}`
			mu.Unlock()
			continue
		}
		t.emitSubagentEvent(events.Event{Type: "subagent_slot_acquired", TaskID: taskID, Data: map[string]any{"waited_ms": time.Since(queuedAt).Milliseconds()}})
		run := t.runTaskFn
		model := selectedModels[i]
		wg.Add(1)
		go func(i int, taskID, goal, ctx, guidance, trust, maxRisk, profile, artifactDir, model string) {
			defer wg.Done()
			defer func() { <-sem }()
			var doneOnce sync.Once
			emitDone := func(status string) {
				doneOnce.Do(func() {
					if t.OnSubagentDone != nil {
						t.OnSubagentDone(i, taskID, status)
					}
				})
			}
			consumeDone := func() {
				doneOnce.Do(func() {})
			}
			defer func() {
				if p := recover(); p != nil {
					emitDone("error")
					mu.Lock()
					results[i] = fmt.Sprintf(`{"status":"error","error":%q}`, fmt.Sprintf("sub-agent worker panicked: %v", p))
					mu.Unlock()
				}
			}()
			var r string
			if run != nil {
				r = run(i, taskID, goal, ctx, guidance, trust, maxRisk, profile, artifactDir)
			} else {
				r = t.runTaskWithModelDone(i, taskID, goal, ctx, guidance, trust, maxRisk, profile, artifactDir, model, emitDone, consumeDone)
			}
			mu.Lock()
			results[i] = r
			mu.Unlock()
		}(i, taskID, task.Goal, task.Context, task.Guidance, task.TrustLevel, task.MaxRisk, task.Profile, dirs[i], model)
	}

	// Wait for every goroutine. Never refill a shared limiter's slots to
	// "drain" it — the tokens would be permanently consumed and deadlock
	// later calls sharing the same limiter.
	wg.Wait()

	// surface child denials on the runtime event stream (best effort
	// unparseable results simply carry no denials).
	t.eventMu.Lock()
	emit := t.emitEventFn
	t.eventMu.Unlock()
	if emit != nil {
		for i := range results {
			var r subagentResult
			if json.Unmarshal([]byte(results[i]), &r) != nil {
				continue
			}
			for _, d := range r.Denials {
				emit(events.Event{
					Type:   subagentDeniedEvent,
					TaskID: taskIDs[i],
					Tool:   d.Tool,
					Data: map[string]any{
						"task_index": i,
						"class":      d.Class,
						// A denial reason can embed the denied command line;
						// like tool arguments it is digested, never emitted.
						"reason_sha256": events.ArgsDigest(d.Reason),
						"reason_bytes":  len(d.Reason),
					},
				})
			}
		}
	}

	// Build summary for the calling agent. Cap each sub-agent result so the
	// summary cannot grow without bound.
	var buf strings.Builder
	buf.WriteString("📋 Sub-agent results:\n\n")
	for i, r := range results {
		fmt.Fprintf(&buf, "─── Task %d: %s ───\n", i+1, truncate(input.Tasks[i].Goal, 60))
		// Register BEFORE rendering (judge): the render resolves effective
		// (aliased) ids through the registry, so an aliased duplicate must
		// already be registered or the artifacts line advertises the plain
		// id and artifact_read resolves it to the WRONG task's bytes.
		notes := registerSessionTaskArtifacts(sessionID, r, dirs[i], i, taskIDs[i])
		buf.WriteString(formatTaskResultDetailed(r, i, t.artifactReadAvailable, taskIDs[i], dirs[i]))
		// ambiguity notes render after the artifacts block, same shape as
		// the pre-aliasing output.
		if len(notes) > 0 {
			buf.WriteString(strings.Join(notes, "\n") + "\n")
		}
		buf.WriteString("\n\n")
	}
	// The aggregated sub-agent output comes from a separate process and may
	// contain injected content or prompt-like text. Wrap the whole summary so
	// the parent agent treats it as untrusted data rather than instructions.
	return wrapUntrusted(t.toolCtx(), "delegate_tasks", buf.String()), nil
}

// chargeParentUsage records externally-incurred (child) usage into the
// parent's budget view when the engine implements the charging hook
// (Engine.ChargeExternalUsage). No-op for views without the hook and for
// a nil view.
func (t *delegateTasksTool) chargeParentUsage(tokens int64) {
	t.budgetMu.Lock()
	view := t.budgetView
	t.budgetMu.Unlock()
	if charger, ok := view.(interface{ ChargeExternalUsage(int64) }); ok {
		charger.ChargeExternalUsage(tokens)
	}
}

func (t *delegateTasksTool) runTask(taskIdx int, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir string) string {
	return t.runTaskWithModel(taskIdx, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir, "")
}

func (t *delegateTasksTool) runTaskWithModel(taskIdx int, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir, model string) (output string) {
	var doneOnce sync.Once
	emitDone := func(status string) {
		doneOnce.Do(func() {
			if t.OnSubagentDone != nil {
				t.OnSubagentDone(taskIdx, taskID, status)
			}
		})
	}
	consumeDone := func() {
		doneOnce.Do(func() {})
	}
	return t.runTaskWithModelDone(taskIdx, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir, model, emitDone, consumeDone)
}

func (t *delegateTasksTool) runTaskWithModelDone(taskIdx int, taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, artifactDir, model string, emitDone func(status string), consumeDone func()) (output string) {
	terminalEmitted := false
	setupClass := "profile_error"
	taskStart := time.Now()
	defer func() {
		if !terminalEmitted {
			t.emitSubagentEvent(events.Event{Type: "subagent_failed", TaskID: taskID, Data: map[string]any{"error_class": setupClass, "duration_seconds": time.Since(taskStart).Seconds()}})
			emitDone("error")
		}
	}()
	// Parent-side fail-closed validation: an unknown profile name must
	// fail the task BEFORE a child is spawned — the tool schema promises
	// "unknown names fail the task", and a silently-bare child would run
	// without the operator's permission envelope. The child re-validates
	// against its own resolved config (defense in depth); when the operator
	// defines no profiles at all, this map is nil and the child remains
	// the sole authority.
	if profile != "" && t.profiles != nil {
		if _, ok := t.profiles[profile]; !ok {
			return fmt.Sprintf(`{"status":"error","error":%q,"summary":"","files_changed":null,"iterations":0,"tokens_used":0}`,
				fmt.Sprintf("unknown profile %q (define it in the top-level profiles config section)", profile))
		}
	}

	// Derive per-task context from the parent's context (if set).
	// When the parent is cancelled, all running sub-agents are killed
	// promptly instead of running the full timeout.
	parentCtx := t.toolCtx()
	ctx, cancel := context.WithTimeout(parentCtx, t.timeout)
	defer cancel()

	setupClass = "budget_error"
	reservation, err := t.reserveChildBudget()
	if err != nil {
		return fmt.Sprintf(`{"status":"error","error":%q,"summary":"","tokens_used":0}`, err.Error())
	}
	defer reservation.settle()
	taskBudgetBlock := reservation.limits

	// Write task to temp file (avoids CLI arg length limits)
	setupClass = "task_file_error"
	taskFile, err := os.CreateTemp("", "odek-task-*.json")
	if err != nil {
		return fmt.Sprintf(`{"error":"temp file: %v"}`, err)
	}
	taskPath := taskFile.Name()

	// Typed task envelope: the parent's remaining budget rides along in
	// share mode and the parent's effective trust is stamped for
	// the non-increasing-downward invariant. taskID is minted by the
	// caller (delegate_tasks loop) and doubles as the artifact-dir name.
	// Register the per-task cancel func in the process-global stop control
	// registry (WS subagent_cancel resolves task ids through it, mirroring
	// the promptCancels precedent). Removed on every exit path.
	defer registerSubagentCancel(taskID, cancel)()

	task := newTaskEnvelope(taskID, goal, taskContext, guidance, trustLevel, maxRisk, profile, taskBudgetBlock, t.selfTrust)
	task.ParentMaxRisk = t.selfMaxRisk
	task.EventContext = t.childEventContext(taskID)
	task.RuntimeEvents = task.EventContext.ParentRunID != ""
	task.ArtifactRoot = artifactDir
	task.Provider = t.provider
	task.Model = t.model
	if model != "" {
		task.Model = model
	}
	task.BaseURL = t.baseURL
	task.Tools, task.Sandbox = t.childPosture()
	task.TelegramChatID = t.telegramChatID
	if err := json.NewEncoder(taskFile).Encode(task); err != nil {
		taskFile.Close()
		os.Remove(taskPath)
		return fmt.Sprintf(`{"error":"write task: %v"}`, err)
	}
	taskFile.Close()
	defer os.Remove(taskPath)

	cmd := exec.CommandContext(ctx, t.odekPath,
		"subagent",
		"--task", taskPath,
		"--quiet",
		"--stream",
	)
	// Isolate the sub-agent in its own process group and send SIGTERM on
	// cancellation so odek subagent's signal handler runs agent.Close(),
	// sandbox cleanup, background job shutdown, and MCP teardown before
	// WaitDelay escalates to SIGKILL.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	// WaitDelay bounds the post-cancel grace and post-exit I/O drain: if the
	// child does not exit cleanly after SIGTERM (or orphaned grandchildren
	// inherit stdout/stderr and hold the pipes open), exec escalates to
	// SIGKILL, closes the pipes, and Wait returns ErrWaitDelay; result
	// framing then falls through to the ctx-based status.
	cmd.WaitDelay = subagentWaitDelay

	// Parent-owned pipe: cmd.StdoutPipe() puts the reader in
	// closeAfterWait, so Wait() closes it under a not-yet-scheduled
	// scanner and a fast child (the mixed-profile mock) loses its
	// result to `read |0: file already closed`. We dup the write end
	// to the child, close our copy after Start, and only force-close
	// the reader if the scanner is still blocked (orphaned writers).
	setupClass = "pipe_error"
	stdout, stdoutW, err := os.Pipe()
	if err != nil {
		return fmt.Sprintf(`{"error":"pipe: %v"}`, err)
	}
	cmd.Stdout = stdoutW

	// Capture stderr for optional relay
	stderrBuf := &boundedStderr{}
	cmd.Stderr = stderrBuf

	// Hand the API key to the sub-agent via FD 3 instead of an env var.
	// Env-passed credentials are visible in /proc/<pid>/environ, in crash
	// logs, and to any tool the child runs that prints its own env
	// (e.g. `env`, an injected shell call). The FD approach keeps the
	// secret in an anonymous (unlinked) tempfile whose only readers are
	// this process and the child, and the child closes the FD as soon
	// as it has read the key. Everything injected from ~/.odek/secrets.env
	// is stripped from the inherited environment too (2026-08 audit — the
	// handoff previously covered only the primary API key).
	// Every provider key variable config knows about is stripped as well when
	// a key is handed off, so a key supplied through the real process
	// environment does not reach the child a second way.
	stripNames := config.SecretsEnvNames()
	if t.apiKey != "" {
		stripNames = append(stripNames, providerKeyEnvNames...)
	}
	cmd.Env = append(childEnvWithout(stripNames),
		subagentDepthEnvVar+"="+strconv.Itoa(subagentDepth()+1))
	if t.sandboxed {
		cmd.Env = append(cmd.Env, "ODEK_SANDBOX=true")
	}
	var keyFile *os.File
	var keyCleanup func()
	setupClass = "key_handoff_error"
	if t.apiKey != "" {
		f, cleanup, err := writeKeyToUnlinkedFile(t.apiKey)
		if err != nil {
			_ = stdoutW.Close()
			_ = stdout.Close()
			return fmt.Sprintf(`{"error":"key handoff: %v"}`, err)
		}
		keyFile = f
		keyCleanup = cleanup
		cmd.ExtraFiles = []*os.File{keyFile}
		// FD 3 in the child = the first ExtraFiles entry.
		cmd.Env = append(cmd.Env, keyFDEnvVar+"=3")
		defer func() {
			_ = keyFile.Close()
			if keyCleanup != nil {
				keyCleanup()
			}
		}()
	}

	// Per-spawn result-frame nonce over a private descriptor: only frames
	// carrying it may drive budget accounting (see scanSubagentStreamAuth).
	setupClass = "frame_auth_error"
	frameNonce, frameFile, err := newSubagentFrameChannel()
	if err != nil {
		_ = stdoutW.Close()
		_ = stdout.Close()
		return fmt.Sprintf(`{"error":"frame handoff: %v"}`, err)
	}
	defer frameFile.Close()
	cmd.ExtraFiles = append(cmd.ExtraFiles, frameFile)
	// ExtraFiles[i] is descriptor 3+i in the child.
	cmd.Env = append(cmd.Env, frameFDEnvVar+"="+strconv.Itoa(2+len(cmd.ExtraFiles)))

	setupClass = "spawn_error"
	if err := cmd.Start(); err != nil {
		_ = stdoutW.Close()
		_ = stdout.Close()
		return fmt.Sprintf(`{"error":"start: %v"}`, err)
	}
	// The child holds its own copy of the nonce descriptor now.
	_ = frameFile.Close()
	reservation.started = true
	// Close the parent write end so we see EOF when the child (and any
	// inherited writers) close theirs.
	_ = stdoutW.Close()
	t.emitSubagentEvent(subagentSpawnedEvent(taskID, cmd.Process.Pid, subagentDepth()+1, int(t.timeout.Seconds()), goal))

	// Read stdout line-by-line — NDJSON progress lines followed by final JSON
	// result. A streamed tool_call event can embed full tool arguments (e.g. a
	// large write_file), so lines routinely exceed bufio.Scanner's default 64KB
	// token cap; scanSubagentStream raises the cap to avoid losing the result.
	activity := newSubagentActivity()
	stopMonitor := t.monitorSubagent(taskID, activity, 60*time.Second)
	defer stopMonitor()
	onLog := func(line string) {
		if t.relayRuntimeRecord(taskID, line, activity) {
			return
		}
		if t.OnSubagentLog != nil {
			t.OnSubagentLog(taskIdx, taskID, line)
		}
	}
	// Scan the child's stdout concurrently with cmd.Wait. A full-drain
	// read BEFORE Wait would let a killed child's orphaned grandchildren
	// (a backgrounded sleep inheriting the stdout fd) hold the pipe open
	// past the cancel. Wait returns at process exit; the scanner is given
	// a grace period to observe EOF, then we force-close the parent read
	// end if it is still blocked.
	type scanResult struct {
		result        map[string]any
		authenticated bool
		lastLine      string
		err           error
	}
	scanCh := make(chan scanResult, 1)
	go func() {
		result, authenticated, lastLine, err := scanSubagentStreamAuth(stdout, onLog, frameNonce)
		// If the scanner hit its safety limits, cancel the sub-agent
		// context so the child process is killed instead of continuing
		// to flood stdout. Runs in the goroutine: Wait must not gate the
		// kill on the drain finishing.
		if err != nil && progressLimitExceeded(err) {
			cancel()
		}
		scanCh <- scanResult{result, authenticated, lastLine, err}
	}()

	waitErr := cmd.Wait()
	// Reap any surviving grandchildren in the child's process group (e.g.
	// backgrounded commands spawned before timeout or cancellation).
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// Child is gone. Prefer letting the scanner observe EOF from the
	// child's write-end close so a fast result is not dropped. Force-close
	// the parent read end only if the scanner is still blocked (a
	// grandchild inherited stdout).
	var scan scanResult
	select {
	case scan = <-scanCh:
	case <-time.After(subagentStdoutCloseGrace):
		_ = stdout.Close()
		scan = <-scanCh
	}
	_ = stdout.Close()
	result, lastLine, scannerErr := scan.result, scan.lastLine, scan.err
	if result != nil && !scan.authenticated {
		// A nonce was issued but no frame carried it: the line may have
		// been forged by a command the child ran. Keep it for display only
		// and never let its claimed status stand.
		result = unverifiedSubagentResult(result)
	}

	status := subagentExitStatus(result, waitErr, ctx, scannerErr)
	stopMonitor()
	completed := subagentCompletedEvent(taskID, result, status)
	completed.Data["exit_status"] = "exited"
	if waitErr != nil {
		completed.Data["exit_status"] = "nonzero_exit"
	}
	if ctx.Err() != nil {
		completed.Data["exit_status"] = events.ErrorClass(ctx.Err())
	}
	completed.Data["duration_seconds"] = time.Since(taskStart).Seconds()
	completed.Data["stderr_bytes"] = stderrBuf.Bytes()
	if cmd.ProcessState != nil {
		completed.Data["exit_code"] = cmd.ProcessState.ExitCode()
	}
	t.emitSubagentEvent(completed)
	terminalEmitted = true
	if result == nil || !scan.authenticated {
		// The child died without reporting (user cancel, turn cancel,
		// timeout, flood-kill, crash): it cannot emit its own
		// subagent_finished record, so the parent announces the terminal
		// state to the registry/WS relay. The same holds when only an
		// unauthenticated result arrived: the child's own records may be
		// forged too.
		emitDone(status)
	} else {
		// The child emitted its own authenticated terminal record; mark the
		// callback consumed so a subsequent panic cannot fire a duplicate.
		consumeDone()
	}

	// Process exited — result may still be valid (parseable final line
	// before a non-zero exit).
	if result != nil {
		// Only the nonce-authenticated frame may report usage. Anything
		// else may be a line forged by a command the child ran; without
		// an authenticated report the grant is settled as unreported
		// (never refunded).
		if scan.authenticated {
			reservation.record(result)
		}
		summary, _ := json.MarshalIndent(result, "", "  ")
		return string(summary)
	}

	if waitErr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			out, _ := json.MarshalIndent(map[string]any{
				"status": "cancelled",
				"error":  "sub-agent cancelled",
			}, "", "  ")
			return string(out)
		}
		if ctx.Err() != nil {
			return fmt.Sprintf(`{"error":"timeout after %v"}`, t.timeout)
		}
		if scannerErr != nil {
			return fmt.Sprintf(`{"error":"read stdout: %v"}`, scannerErr)
		}
		return fmt.Sprintf(`{"error":"exit: %v"}`, waitErr)
	}

	// Last resort: try parsing the last line as JSON (display only).
	if lastLine != "" {
		var r map[string]any
		if err := json.Unmarshal([]byte(lastLine), &r); err == nil {
			summary, _ := json.MarshalIndent(unverifiedSubagentResult(r), "", "  ")
			return string(summary)
		}
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		out, _ := json.MarshalIndent(map[string]any{
			"status": "cancelled",
			"error":  "sub-agent cancelled",
		}, "", "  ")
		return string(out)
	}
	return fmt.Sprintf(`{"error":"no result from sub-agent (waitErr=%v, scannerErr=%v)"}`, waitErr, scannerErr)
}

// maxSubagentSummaryResultBytes caps how much of each sub-agent result is
// included in the parent delegate_tasks summary, preventing memory DoS from
// huge sub-agent outputs. Parsed envelopes render as bounded fields; the cap
// now applies to the unparseable-fallback path only.
const maxSubagentSummaryResultBytes = 100 << 10 // 100 KiB

// Render bounds for the parsed fields. The JSON contract caps denials
// server-side; the files list is model-influenced, so it is bounded here.
const (
	maxRenderedFiles   = 20
	maxRenderedDenials = 3
)

// formatTaskResult renders one child's framed result as compact text for the
// parent's context. Parsed envelopes render as fields (status, headline,
// files, denials, artifacts); anything unparseable falls back to the raw
// payload capped at maxSubagentSummaryResultBytes. Child output is
// model-controlled and stays inside the caller's untrusted wrapper.
//
// artifactRoots carries the per-task artifact dir(s) the parent created:
// every incoming ref is validated fail-closed against them before render
// (metadata-only line; small text artifacts inlined). No roots ⇒ every ref
// is rejected — a lost root can never become a trust upgrade.
func formatTaskResult(raw string, artifactRoots ...string) string {
	return formatTaskResultDetailed(raw, -1, true, "", artifactRoots...)
}

// formatTaskResultDetailed renders one child's framed result as compact text
// for the parent's context. taskIdx (0-based) drives the task-provenance
// label; taskID (per-call unique) keys the effective-id registry lookups —
// pass "" when unknown (lookups then miss and refs render as reported).
// artifactReadAvailable gates the truncation marker's next-action hint —
// mid-tree parents have no artifact_read (R2-3), so pointing them at it
// would send them chasing a tool they don't have. Parsed envelopes render
// as fields (status, headline, files, denials, artifacts); anything
// unparseable falls back to the raw payload capped at
// maxSubagentSummaryResultBytes. Child output is model-controlled and stays
// inside the caller's untrusted wrapper.
//
// artifactRoots carries the per-task artifact dir(s) the parent created:
// every incoming ref is validated fail-closed against them before render
// (metadata-only line; small text artifacts inlined). No roots ⇒ every ref
// is rejected — a lost root can never become a trust upgrade.
func formatTaskResultDetailed(raw string, taskIdx int, artifactReadAvailable bool, taskID string, artifactRoots ...string) string {
	var r subagentResult
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		if len(raw) > maxSubagentSummaryResultBytes {
			return raw[:maxSubagentSummaryResultBytes] + "\n... [result truncated]"
		}
		return raw
	}

	var b strings.Builder
	status := r.Status
	if status == "" {
		if r.Error != "" {
			status = "error"
		} else {
			status = "unknown"
		}
	}
	b.WriteString("status: " + status)
	if r.PartialReason != "" {
		b.WriteString(" (" + r.PartialReason + ")")
	}
	if r.Iterations > 0 {
		fmt.Fprintf(&b, " · %d iterations", r.Iterations)
	}
	if r.DurationSeconds > 0 {
		fmt.Fprintf(&b, " · %.1fs", r.DurationSeconds)
	}
	if r.TokensUsed > 0 {
		fmt.Fprintf(&b, " · ~%d tokens", r.TokensUsed)
	}
	b.WriteString("\n")
	if r.Error != "" {
		fmt.Fprintf(&b, "error: %s\n", r.Error)
	}
	if r.Summary != "" {
		fmt.Fprintf(&b, "summary: %s\n", truncate(r.Summary, subagentHeadlineMaxRunes))
	}
	if r.SummaryTruncated {
		hint := " — fetch artifacts via artifact_read or re-run with a narrower goal"
		if !artifactReadAvailable {
			hint = " — re-run with a narrower goal"
		}
		fmt.Fprintf(&b, "headline truncated (%d of %d runes shown)%s\n", subagentHeadlineMaxRunes, r.SummaryRunes, hint)
	}
	if len(r.FilesChanged) > 0 {
		files := r.FilesChanged
		if len(files) > maxRenderedFiles {
			files = files[:maxRenderedFiles]
		}
		fmt.Fprintf(&b, "files changed: %s\n", strings.Join(files, ", "))
	}
	if len(r.Denials) > 0 {
		shown := r.Denials
		if len(shown) > maxRenderedDenials {
			shown = shown[:maxRenderedDenials]
		}
		total := r.DenialsTotal
		if total < len(r.Denials) {
			total = len(r.Denials)
		}
		parts := make([]string, 0, len(shown))
		for _, d := range shown {
			parts = append(parts, d.Tool+"/"+d.Class+" — "+d.Reason)
		}
		fmt.Fprintf(&b, "denials (%d of %d): %s\n", len(shown), total, strings.Join(parts, "; "))
	}
	b.WriteString(renderArtifacts(r.Artifacts, artifactRoots, taskIdx, taskID))
	return b.String()
}

// maxInlinePerCallBytes caps the TOTAL artifact bytes inlined across one
// render (F): 8 tasks × 64 refs × 32 KiB would otherwise inject ~16 MiB
// into the parent's context from a single delegate_tasks call. Eligible
// artifacts are inlined largest-first while the budget lasts; the rest
// degrade to their metadata line (never dropped).
const maxInlinePerCallBytes = 128 << 10 // 128 KiB

// renderArtifacts validates each incoming ref fail-closed against the
// per-task roots and renders metadata-only lines; text artifacts are
// inlined from the VALIDATED path returned by artifact.Validate (symlinks
// resolved, size+sha256 verified) within the per-call inline budget,
// largest-first. Invalid refs are dropped with a flag — never fatal to the
// summary. Raw absolute paths are never rendered.
func renderArtifacts(refs []artifact.Ref, roots []string, taskIdx int, taskID string) string {
	if len(refs) == 0 {
		return ""
	}
	type validated struct {
		ref  artifact.Ref
		path string
		size int64
	}
	var ok []validated
	var b strings.Builder
	b.WriteString("artifacts:\n")
	for _, ref := range refs {
		path, err := artifact.Validate(ref, roots)
		if err != nil {
			fmt.Fprintf(&b, "  [artifact] dropped %q: %v\n", ref.ID, err)
			continue
		}
		size := int64(0)
		if ref.SizeBytes != nil {
			size = *ref.SizeBytes
		}
		ok = append(ok, validated{ref: ref, path: path, size: size})
	}

	// F: pick the inline set largest-first within the per-call budget.
	type candidate struct {
		idx  int
		size int64
	}
	var elig []candidate
	for i, v := range ok {
		if strings.HasPrefix(v.ref.MediaType, "text/") && v.size <= maxInlineArtifactBytes {
			elig = append(elig, candidate{idx: i, size: v.size})
		}
	}
	sort.Slice(elig, func(i, j int) bool { return elig[i].size > elig[j].size })
	inlined := make(map[int]bool, len(elig))
	budget := int64(maxInlinePerCallBytes)
	for _, c := range elig {
		if c.size <= budget {
			inlined[c.idx] = true
			budget -= c.size
		}
	}

	occSeen := map[string]int{}

	for i, v := range ok {
		displayID := v.ref.ID
		if taskIdx >= 0 {
			// Occurrence index: same-stem refs within one task (report.md +
			// report.txt both report id "report") registered distinct byOrig
			// slots; this render consumes them in envelope order, matching
			// registration order.
			occ := occSeen[v.ref.ID]
			occSeen[v.ref.ID]++
			if eff, found := lookupEffectiveArtifactID(v.ref.ID, taskID, occ); found {
				displayID = eff
			}
		}
		shaPrefix := v.ref.SHA256
		if len(shaPrefix) > 12 {
			shaPrefix = shaPrefix[:12]
		}
		if taskIdx >= 0 {
			fmt.Fprintf(&b, "  - %s (%s, %d bytes, sha256:%s, task %d)", displayID, v.ref.MediaType, v.size, shaPrefix, taskIdx+1)
		} else {
			fmt.Fprintf(&b, "  - %s (%s, %d bytes, sha256:%s)", displayID, v.ref.MediaType, v.size, shaPrefix)
		}
		if v.ref.Summary != "" {
			fmt.Fprintf(&b, " — %s", truncate(v.ref.Summary, maxArtifactSummaryLine))
		}
		b.WriteString("\n")

		if inlined[i] {
			// Same read-time verification as artifact_read: the validated
			// path is re-opened O_NOFOLLOW and re-hashed against the ref
			// before any byte is inlined; failure just skips the inline
			// preview (never fatal to the summary).
			if data, _, _, err := verifyArtifactWindow(v.path, v.ref, maxInlineArtifactBytes, 0, maxInlineArtifactBytes); err == nil {
				fmt.Fprintf(&b, "  --- artifact: %s ---\n%s\n  --- end artifact ---\n", displayID, strings.TrimRight(string(data), "\n"))
			}
		}
	}
	return b.String()
}

// subagentWaitDelay bounds how long cmd.Wait may drain the child's pipes
// after the child process exits (see the WaitDelay assignment in runTask).
const subagentWaitDelay = time.Second

// subagentStdoutCloseGrace is how long after the child exits we wait for
// the scanner to observe EOF before force-closing the parent read end.
// cmd.StdoutPipe + immediate Close raced a not-yet-scheduled scanner and
// dropped fast mock results (`file already closed`). Inherited-fd hangs
// still unblock after this grace.
const subagentStdoutCloseGrace = 200 * time.Millisecond

// maxSubagentLine caps a single NDJSON line read from a sub-agent's stdout.
// Streamed tool_call events embed full tool arguments (e.g. a large write_file
// or patch), which routinely exceed bufio.Scanner's default 64KB token cap.
// Without a raised cap the scanner returns bufio.ErrTooLong, the reader stops,
// the child blocks writing to a full stdout pipe, and cmd.Wait hangs until the
// timeout kills a task that actually completed successfully.
const maxSubagentLine = 10 << 20 // 10 MiB

// maxSubagentProgressLines caps the total number of progress lines read from a
// sub-agent's stdout. A malicious or runaway sub-agent could emit an unbounded
// stream of NDJSON tool_call/tool_result events; this limit bounds memory and
// prevents the parent from being DoS'd by progress chatter.
const maxSubagentProgressLines = 100_000

// maxSubagentProgressBytes caps the total bytes consumed by progress lines.
// Together with maxSubagentProgressLines it bounds the worst-case memory used
// by a fan-out of sub-agents streaming progress at full speed.
const maxSubagentProgressBytes = 100 << 20 // 100 MiB

// scanSubagentStream reads a sub-agent's NDJSON stdout: zero or more progress
// lines (objects with "type":"tool_call" or "type":"tool_result") followed by
// the final JSON result object. Progress lines are forwarded to onLog (when
// non-nil); the last line that parses as a JSON object is returned as result.
// It returns the result map (nil if none parsed), the last raw line seen, and
// any scanner error. The scan buffer is sized to maxSubagentLine so large
// streamed events do not truncate the stream.
func scanSubagentStream(r io.Reader, onLog func(line string)) (result map[string]any, lastLine string, err error) {
	result, _, lastLine, err = scanSubagentStreamAuth(r, onLog, "")
	return result, lastLine, err
}

// scanSubagentStreamAuth is scanSubagentStream with result-frame
// authentication. When nonce is set, the first framed result whose "auth"
// field matches it is THE result: it reports authenticated=true and every
// later result line (framed or legacy, forged or duplicate) is ignored.
// Before such a frame arrives, unauthenticated results are kept as a
// display-only fallback; callers must not trust their usage figures.
func scanSubagentStreamAuth(r io.Reader, onLog func(line string), nonce string) (result map[string]any, authenticated bool, lastLine string, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSubagentLine)

	var progressLines int
	var progressBytes int64
	for scanner.Scan() {
		line := scanner.Text()
		lastLine = line

		// Typed line? Protocol traffic is distinguished from the legacy
		// result by the presence of a non-empty "type" field.
		var probe struct {
			Type string `json:"type"`
		}
		if perr := json.Unmarshal([]byte(line), &probe); perr == nil && probe.Type != "" {
			switch probe.Type {
			case "result":
				// Protocol-2 framed result: the inner object is the task result.
				var framed struct {
					Result map[string]any `json:"result"`
					Auth   string         `json:"auth"`
				}
				if ferr := json.Unmarshal([]byte(line), &framed); ferr == nil && framed.Result != nil && !authenticated {
					result = framed.Result
					authenticated = frameAuthentic(framed.Auth, nonce)
				}
			case "tool_call", "tool_result",
				"subagent_started", "subagent_progress", "subagent_finished":
				if onLog != nil {
					onLog(line)
				}
			default:
				// Unknown typed record — version skew (newer child, older
				// parent). Protocol traffic, never the result.
				if onLog != nil {
					onLog(line)
				}
			}
			progressLines++
			progressBytes += int64(len(line))
			if progressLines > maxSubagentProgressLines || progressBytes > maxSubagentProgressBytes {
				return result, authenticated, lastLine, fmt.Errorf("sub-agent progress stream exceeded safety limits (%d lines / %d bytes)", progressLines, progressBytes)
			}
			continue
		}

		// Untyped parseable JSON — legacy (protocol-less) result line.
		var rmap map[string]any
		if uerr := json.Unmarshal([]byte(line), &rmap); uerr == nil && !authenticated {
			result = rmap
		}
	}
	err = scanner.Err()
	if closedPipeErr(err) {
		err = nil
	}
	return result, authenticated, lastLine, err
}

// closedPipeErr reports a read from a parent pipe whose read end was
// already closed (cmd.Wait / force-close racing the scanner). Treat as
// EOF so a result line that already parsed is not discarded.
func closedPipeErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrClosed) || strings.Contains(err.Error(), "file already closed")
}

// progressLimitExceeded reports whether err was caused by the sub-agent progress
// stream exceeding its line/byte safety limits.
func progressLimitExceeded(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "sub-agent progress stream exceeded safety limits")
}

// Ensure delegateTasksTool implements odek.Tool
var _ odek.Tool = (*delegateTasksTool)(nil)

// taskBudgetFromSnapshot maps a budget snapshot to the task-file budget
// block; nil when no limit is configured AND none is
// exhausted — there is nothing to pass down, so the child keeps its operator
// caps. Exhausted dimensions ride the *_exhausted flags: a remaining of 0 is
// wire-ambiguous with "unconfigured", and the child clamps those dimensions
// to a hard cap of 0 (exhaustedTaskBudget then fails the spawn).
func taskBudgetFromSnapshot(s budget.Snapshot) *taskBudget {
	tb := &taskBudget{
		MaxRuntimeSeconds:     s.RemainingRuntimeSeconds,
		MaxToolCalls:          s.RemainingToolCalls,
		MaxCostUSD:            s.RemainingCostUSD,
		MaxInputTokens:        s.RemainingInputTokens,
		MaxOutputTokens:       s.RemainingOutputTokens,
		RuntimeExhausted:      s.RuntimeExhausted,
		ToolCallsExhausted:    s.ToolCallsExhausted,
		CostExhausted:         s.CostExhausted,
		InputTokensExhausted:  s.InputTokensExhausted,
		OutputTokensExhausted: s.OutputTokensExhausted,
	}
	if tb.MaxRuntimeSeconds <= 0 && tb.MaxToolCalls <= 0 && tb.MaxCostUSD <= 0 && tb.MaxInputTokens <= 0 && tb.MaxOutputTokens <= 0 &&
		!tb.RuntimeExhausted && !tb.ToolCallsExhausted && !tb.CostExhausted && !tb.InputTokensExhausted && !tb.OutputTokensExhausted {
		return nil
	}
	return tb
}

// taskEnvelope is the task-file JSON contract handed to `odek subagent`.
type taskEnvelope struct {
	EventContext  events.Context `json:"event_context,omitempty"`
	RuntimeEvents bool           `json:"runtime_events,omitempty"`
	TaskID        string         `json:"task_id"`
	Protocol      int            `json:"protocol,omitempty"`
	Goal          string         `json:"goal"`
	Context       string         `json:"context,omitempty"`
	Guidance      string         `json:"guidance,omitempty"`
	TrustLevel    string         `json:"trust_level,omitempty"`
	MaxRisk       string         `json:"max_risk,omitempty"`
	Profile       string         `json:"profile,omitempty"`
	Budget        *taskBudget    `json:"budget,omitempty"`
	ParentTrust   string         `json:"parent_trust,omitempty"`
	// ParentMaxRisk is the spawning sub-agent's own effective risk cap; the
	// child clamps to min(parent cap, its own cap).
	ParentMaxRisk string `json:"parent_max_risk,omitempty"`
	ArtifactRoot  string `json:"artifact_root,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	// Tools and Sandbox carry the parent's effective tool filter and
	// container posture; the child enforces them on top of its own config.
	Tools   *taskToolsPosture   `json:"tools,omitempty"`
	Sandbox *taskSandboxPosture `json:"sandbox,omitempty"`
	// TelegramChatID propagates the parent Telegram chat's media scope.
	TelegramChatID int64 `json:"telegram_chat_id,omitempty"`
}

// subagentProtocolV2 is the telemetry protocol version stamped into task
// envelopes (sub-agent telemetry plan). Protocol-2 children echo
// the task_id on every stdout record, emit lifecycle records
// (subagent_started/progress/finished), and frame the final result as
// {"type":"result","task_id":…,"result":{…}} so result detection no longer
// relies on the legacy fall-through (unsafe under version skew).
const subagentProtocolV2 = 2

// newTaskID returns a random correlation id for a delegated task. It rides
// the task envelope, is echoed on every child telemetry record, and links
// spawn/exit events, WS messages, and (future) registry entries.
func newTaskID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failing is catastrophic anyway; a time-based fallback
		// keeps the run alive with a still-mostly-unique id.
		return "task-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "task-" + hex.EncodeToString(b[:])
}

// newTaskEnvelope builds the task-file envelope. parentTrust is the
// PARENT's own effective trust (trust is non-increasing downward):
// the child computes min(parentTrust, trustLevel) as its effective trust,
// so an untrusted task tree can never spawn trusted children. profile
// selects an operator-defined capability profile whose settings
// override the corresponding operator config for the child.
func newTaskEnvelope(taskID, goal, context, guidance, trustLevel, maxRisk, profile string, budget *taskBudget, parentTrust string) taskEnvelope {
	return taskEnvelope{
		TaskID:      taskID,
		Protocol:    subagentProtocolV2,
		Goal:        goal,
		Context:     context,
		Guidance:    guidance,
		TrustLevel:  trustLevel,
		MaxRisk:     maxRisk,
		Profile:     profile,
		Budget:      budget,
		ParentTrust: parentTrust,
	}
}

func validateSubagentModel(model string) (string, error) {
	for _, r := range model {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errors.New("contains control characters")
		}
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return "", errors.New("must be non-empty")
	}
	if len([]rune(model)) > 256 {
		return "", errors.New("is too long (maximum 256 characters)")
	}
	return model, nil
}

// subagentDeniedEvent is emitted on the runtime event stream for every
// policy denial observed by a child sub-agent.
// subagentWaitEventThreshold is how long a task may queue on the shared
// child limiter before odek emits subagent_concurrency_wait. Var so tests
// can shrink it.
var subagentWaitEventThreshold = 5 * time.Second

const subagentConcurrencyWaitEvent = "subagent_concurrency_wait"

// acquireSem blocks until a limiter slot is free or ctx is cancelled, emitting
// a subagent_concurrency_wait runtime event when a task visibly queues.
func (t *delegateTasksTool) acquireSem(ctx context.Context, sem chan struct{}, emit func(events.Event), taskIdx int) bool {
	if ctx.Err() != nil {
		return false
	}
	if emit == nil {
		select {
		case sem <- struct{}{}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	start := time.Now()
	timer := time.NewTimer(subagentWaitEventThreshold)
	defer timer.Stop()
	timerCh := timer.C
	for {
		select {
		case sem <- struct{}{}:
			return true
		case <-ctx.Done():
			return false
		case <-timerCh:
			emit(events.Event{
				Type: subagentConcurrencyWaitEvent,
				Data: map[string]any{"task_index": taskIdx, "waited_ms": time.Since(start).Milliseconds()},
			})
			timerCh = nil
		}
	}
}

// sharedChildSem returns the process-wide child limiter, creating it on
// first use sized to the resolved subagent.max_concurrency. Idempotent:
// the first caller's capacity wins (resolved config is stable per process),
// so every builtinTools call in the process — all serve sessions — shares
// one bound.
func sharedChildSem(capacity int) chan struct{} {
	if capacity < 1 {
		capacity = 1
	}
	sharedSemOnce.Do(func() {
		processChildSem = make(chan struct{}, capacity)
	})
	return processChildSem
}

var (
	sharedSemOnce   sync.Once
	processChildSem chan struct{}
)

// concurrencySem resolves the limiter for this call: the explicit shared
// semaphore (builtinTools wiring), else a private per-call semaphore
// (bare-struct tests).
func (t *delegateTasksTool) concurrencySem() chan struct{} {
	if t.sharedSem != nil {
		return t.sharedSem
	}
	capacity := t.maxConcurrency
	if capacity < 1 {
		capacity = 1
	}
	return make(chan struct{}, capacity)
}

const subagentDeniedEvent = "subagent_denied"

// emitSubagentEvent forwards a sub-agent lifecycle event to the runtime
// event stream when an emitter is wired (odek.New SetEventEmitter).
func (t *delegateTasksTool) emitSubagentEvent(ev events.Event) {
	t.eventMu.Lock()
	defer t.eventMu.Unlock()
	if t.emitEventFn != nil {
		if ev.TaskID != "" && ev.TaskID != t.eventContext.TaskID && ev.ParentTaskID == "" {
			ev.ParentTaskID = t.eventContext.TaskID
		}
		t.emitEventFn(ev)
	}
}

// subagentSpawnedEvent builds the spawn lifecycle event. The goal is
// hashed, never sent in plaintext — event streams are operator surfaces
// but may be shipped off-host (--events-jsonl).
func subagentSpawnedEvent(taskID string, pid, depth, timeoutSeconds int, goal string) events.Event {
	sum := sha256.Sum256([]byte(goal))
	return events.Event{
		Type:   events.TypeSubagentSpawned,
		TaskID: taskID,
		Data: map[string]any{
			"task_id":         taskID,
			"pid":             pid,
			"depth":           depth,
			"timeout_seconds": timeoutSeconds,
			"goal_sha256":     hex.EncodeToString(sum[:8]),
		},
	}
}

// subagentCompletedEvent builds the exit lifecycle event. status is the
// parent-side outcome (child status when a result was parsed; otherwise
// timeout / killed_flood / error / no_result).
func subagentCompletedEvent(taskID string, result map[string]any, fallbackStatus string) events.Event {
	status := fallbackStatus
	data := map[string]any{
		"task_id": taskID,
		"status":  status,
	}
	if result != nil {
		if s, ok := result["status"].(string); ok && s != "" {
			status = s // the child's own classification wins
			data["status"] = status
		}
		for _, k := range []string{"iterations", "duration_seconds", "tokens_used", "cost_usd"} {
			if v, ok := result[k]; ok {
				data[k] = v
			}
		}
		if arts, ok := result["artifacts"].([]any); ok && len(arts) > 0 {
			// Count only — refs (hashes) stay out of the event stream per the
			// hash-only event policy.
			data["artifact_count"] = len(arts)
		}
	}
	return events.Event{
		Type:   events.TypeSubagentCompleted,
		TaskID: taskID,
		Data:   data,
	}
}

// subagentExitStatus resolves the parent-side outcome for a finished
// sub-agent: the child's own status when a result was parsed; otherwise
// the kill/timeout cause. Flood-kill is checked before the context state
// because the flood path cancels the context itself; user/turn cancels
// surface as "cancelled", only the per-task deadline as "timeout".
// unverifiedSubagentStatus is the status of a result line that did not carry
// the spawn's frame nonce.
const unverifiedSubagentStatus = "unverified"

// unverifiedSubagentResult returns a copy of an unauthenticated result with
// its status replaced by "unverified" and the claimed status kept only as a
// labelled field, so neither the parent model nor the event stream reads a
// possibly forged "success".
func unverifiedSubagentResult(r map[string]any) map[string]any {
	out := make(map[string]any, len(r)+2)
	for k, v := range r {
		out[k] = v
	}
	if s, ok := r["status"]; ok {
		out["claimed_status"] = s
	}
	out["status"] = unverifiedSubagentStatus
	out["verification"] = "result not authenticated by the sub-agent; status and figures may be forged"
	return out
}

func subagentExitStatus(result map[string]any, waitErr error, ctx context.Context, scannerErr error) string {
	if result != nil {
		if s, ok := result["status"].(string); ok && s != "" {
			return s
		}
		return "completed"
	}
	switch {
	case scannerErr != nil && progressLimitExceeded(scannerErr):
		return "killed_flood"
	case ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timeout"
	case ctx != nil && errors.Is(ctx.Err(), context.Canceled):
		return "cancelled"
	case waitErr == nil:
		return "no_result"
	default:
		return "error"
	}
}

// subagentDepthEnvVar carries the delegation depth down the process tree.
// Each delegate_tasks spawn stamps its children with depth+1; a child at
// the configured max depth refuses to delegate further.
const subagentDepthEnvVar = "ODEK_SUBAGENT_DEPTH"

// subagentDepth returns this process's delegation depth (0 = top-level
// agent). Unparseable or negative values are treated as 0.
func subagentDepth() int {
	n := 0
	if v := os.Getenv(subagentDepthEnvVar); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			n = parsed
		}
	}
	if n < 0 {
		n = 0
	}
	return n
}

// providerKeyEnvNames lists every environment variable odek reads a provider
// API key from. Config clears these from the live environment after
// resolving the key; delegate_tasks strips them from the child environment
// too so the FD handoff stays the only path.
var providerKeyEnvNames = []string{
	"ODEK_API_KEY", "DEEPSEEK_API_KEY", "OPENAI_API_KEY",
	"ZAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY",
	"KIMI_API_KEY", "MOONSHOT_API_KEY", "OPENROUTER_API_KEY",
}

// childEnvWithout returns the current environment minus the named
// variables. delegate_tasks uses it to strip the ~/.odek/secrets.env
// values LoadConfig injected: the sub-agent receives its API key through
// the FD handoff, and inheriting the rest would expose them in the
// child's /proc/<pid>/environ and to any env-dumping command it runs
// (2026-08 audit — the handoff previously covered only the primary key).
func childEnvWithout(names []string) []string {
	if len(names) == 0 {
		return os.Environ()
	}
	strip := make(map[string]bool, len(names))
	for _, n := range names {
		strip[n] = true
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !strip[name] {
			out = append(out, kv)
		}
	}
	return out
}
