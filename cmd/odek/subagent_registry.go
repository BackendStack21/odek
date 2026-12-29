package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/session"
)

// ── Sub-agent registry (telemetry) ────────────────────────────────
//
// A serve-global, bounded ring of sub-agent lifecycle entries. The Web UI's
// cards are driven by live WS subagent_state messages; this registry is the
// reload/replay half — GET /api/subagents returns a snapshot so a page
// reload mid-batch restores state. Entries are operator-surface data
// (session-scoped auth applies); goals are redacted + truncated.

const (
	// maxSubagentRegistryEntries bounds the ring; oldest entries are evicted.
	maxSubagentRegistryEntries = 256
	// maxSubagentRegistryGoalChars truncates stored goals. Raised from 200
	// to 2048 (wire v2): the goal rides every subagent_state frame so
	// clients (e.g. bodek) can render usable task text, not an ellipsis.
	maxSubagentRegistryGoalChars = 2048
	// maxSubagentCostUSD caps a single child-reported USD amount well below
	// math.MaxInt64/1e6 so float64→int64 micro-dollar conversion cannot overflow.
	maxSubagentCostUSD = 1e9
)

func validCostUSD(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 && v <= maxSubagentCostUSD
}

func addSaturatingInt64(counter *atomic.Int64, delta int64) {
	if delta <= 0 {
		return
	}
	for {
		cur := counter.Load()
		var next int64
		if cur > math.MaxInt64-delta {
			next = math.MaxInt64
		} else {
			next = cur + delta
		}
		if counter.CompareAndSwap(cur, next) {
			return
		}
	}
}

// subagentArtifact is the bounded metadata block the registry and the
// subagent_state terminal frame carry for one artifact produced by a
// sub-agent (wire v2). Metadata only — content is never inlined; the
// model-facing render path keeps the fail-closed artifact.Validate gate.
type subagentArtifact struct {
	ID    string `json:"id"`
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// subagentEntry is one delegated task's lifecycle record.
type subagentEntry struct {
	TaskID           string             `json:"task_id"`
	RunKey           string             `json:"run_key"`
	OwnerSession     string             `json:"session_id,omitempty"` // session that spawned the task; recorded at spawn so it survives reconnects
	Goal             string             `json:"goal,omitempty"`
	Status           string             `json:"status,omitempty"`
	Phase            string             `json:"phase"` // queued | started | active | finished
	PID              int                `json:"pid,omitempty"`
	StartedAt        time.Time          `json:"started_at"`
	FinishedAt       time.Time          `json:"finished_at,omitempty"`
	Iterations       int                `json:"iterations,omitempty"`
	Step             int                `json:"step,omitempty"`
	LastTool         string             `json:"last_tool,omitempty"`
	DurationSeconds  float64            `json:"duration_seconds,omitempty"`
	TokensUsed       int                `json:"tokens_used,omitempty"`
	Profile          string             `json:"profile,omitempty"`  // requested on queued; effective (post-clamp) once the child reports
	MaxRisk          string             `json:"max_risk,omitempty"` // requested on queued; effective (post-clamp) once the child reports
	BudgetSeconds    int                `json:"budget_seconds,omitempty"`
	BudgetIterations int                `json:"budget_iterations,omitempty"`
	CostUSD          float64            `json:"cost_usd,omitempty"`        // cumulative child-reported spend
	BudgetCostUSD    float64            `json:"budget_cost_usd,omitempty"` // present only when the child reports a cost cap
	Artifacts        []subagentArtifact `json:"artifacts,omitempty"`       // terminal metadata from the framed result envelope
	statsRecorded    bool               // internal monotonic guard: lifetime counters increment at most once per task
}

var subagentReg = struct {
	mu      sync.Mutex
	entries []*subagentEntry // oldest first
	byID    map[string]*subagentEntry
}{
	byID: map[string]*subagentEntry{},
}

// subagentRegistryRecord inserts a new entry (or merges into the existing
// one by task_id) and evicts the oldest when the ring overflows.
func subagentRegistryRecord(e *subagentEntry) {
	subagentReg.mu.Lock()
	defer subagentReg.mu.Unlock()
	subagentRegistryRecordLocked(e)
}

// subagentRegistryRecordLocked performs the insert/merge under subagentReg.mu
// and returns the live entry pointer stored in the ring, or nil for empty IDs.
func subagentRegistryRecordLocked(e *subagentEntry) *subagentEntry {
	e.TaskID = strings.TrimSpace(e.TaskID)
	if e.TaskID == "" {
		return nil
	}
	if prev, ok := subagentReg.byID[e.TaskID]; ok {
		// Merge: the new record's set fields win, zero/empty fields keep
		// the accumulated state. The v1 restore-old-into-new behavior made
		// any re-record a no-op — the wire-v2 queued → started transition
		// relies on the started record overwriting the declared identity
		// (profile/max_risk) with the effective values and carrying the
		// budgets in.
		mergeEntry(prev, e)
		return prev
	}
	cp := *e
	if cp.StartedAt.IsZero() {
		cp.StartedAt = time.Now()
	}
	subagentReg.entries = append(subagentReg.entries, &cp)
	subagentReg.byID[e.TaskID] = &cp
	if len(subagentReg.entries) > maxSubagentRegistryEntries {
		// Prefer evicting the oldest FINISHED entry (excluding the newly
		// appended entry at the tail): ring pressure must not erase a
		// still-running task's card (its next progress record would recreate a
		// hollow entry without RunKey, making it invisible to run-filtered
		// snapshots — the reload-restore path this registry exists for). Fall
		// back to the oldest entry only when every earlier entry is live.
		evictIdx := 0
		for i := 0; i < len(subagentReg.entries)-1; i++ {
			if subagentReg.entries[i].Phase == "finished" {
				evictIdx = i
				break
			}
		}
		oldest := subagentReg.entries[evictIdx]
		subagentReg.entries = append(subagentReg.entries[:evictIdx], subagentReg.entries[evictIdx+1:]...)
		delete(subagentReg.byID, oldest.TaskID)
	}
	return &cp
}

// subagentPhaseRank orders sub-agent lifecycle phases monotonically so late
// or child-emitted records cannot regress a running or finished task.
func subagentPhaseRank(phase string) int {
	switch phase {
	case "queued":
		return 1
	case "started":
		return 2
	case "active":
		return 3
	case "finished":
		return 4
	default:
		return 0
	}
}

// mergeEntry folds a fresh record into the accumulated entry: every set
// field on src wins; zero/empty fields keep dst's accumulated value.
// Once an entry has reached the terminal "finished" phase, late records
// (such as out-of-order subagent_started/queued) must not overwrite it, and
// earlier phases (such as "queued") cannot downgrade an already-started entry.
func mergeEntry(dst, src *subagentEntry) {
	if dst.Phase == "finished" {
		return
	}
	if src.Phase != "" && subagentPhaseRank(src.Phase) < subagentPhaseRank(dst.Phase) {
		return
	}
	if src.Goal != "" {
		dst.Goal = src.Goal
	}
	if src.RunKey != "" {
		dst.RunKey = src.RunKey
	}
	if dst.OwnerSession == "" {
		dst.OwnerSession = src.OwnerSession
	}
	if src.Status != "" {
		dst.Status = src.Status
	}
	if src.Phase != "" {
		dst.Phase = src.Phase
	}
	if src.PID != 0 {
		dst.PID = src.PID
	}
	if dst.StartedAt.IsZero() && !src.StartedAt.IsZero() {
		dst.StartedAt = src.StartedAt
	}
	if !src.FinishedAt.IsZero() {
		dst.FinishedAt = src.FinishedAt
	}
	if src.Iterations != 0 {
		dst.Iterations = src.Iterations
	}
	if src.Step != 0 {
		dst.Step = src.Step
	}
	if src.LastTool != "" {
		dst.LastTool = src.LastTool
	}
	if src.DurationSeconds != 0 {
		dst.DurationSeconds = src.DurationSeconds
	}
	if src.TokensUsed != 0 {
		dst.TokensUsed = src.TokensUsed
	}
	if src.Profile != "" {
		dst.Profile = src.Profile
	}
	if src.MaxRisk != "" {
		dst.MaxRisk = src.MaxRisk
	}
	if src.BudgetSeconds != 0 {
		dst.BudgetSeconds = src.BudgetSeconds
	}
	if src.BudgetIterations != 0 {
		dst.BudgetIterations = src.BudgetIterations
	}
	if src.CostUSD != 0 {
		dst.CostUSD = src.CostUSD
	}
	if src.BudgetCostUSD != 0 {
		dst.BudgetCostUSD = src.BudgetCostUSD
	}
	if len(src.Artifacts) > 0 {
		dst.Artifacts = src.Artifacts
	}
}

// subagentRegistryUpdate applies fn to the entry with the given task_id
// atomically under subagentReg.mu so concurrent ring eviction cannot drop the
// entry between record and update.
func subagentRegistryUpdate(taskID, runKey string, fn func(*subagentEntry)) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	subagentReg.mu.Lock()
	defer subagentReg.mu.Unlock()
	e := subagentRegistryRecordLocked(&subagentEntry{TaskID: taskID, RunKey: runKey})
	if e == nil {
		return
	}
	fn(e)
}

// subagentRegistrySnapshot returns a copy of the entries, optionally
// filtered by run key (empty = all), oldest first.
func subagentRegistrySnapshot(runKey string) []subagentEntry {
	subagentReg.mu.Lock()
	defer subagentReg.mu.Unlock()
	out := make([]subagentEntry, 0, len(subagentReg.entries))
	for _, e := range subagentReg.entries {
		if runKey == "" || e.RunKey == runKey {
			out = append(out, *e)
		}
	}
	return out
}

// ── Telemetry relay: log fan-out + state fan-out + registry ──────────

// newSubagentTelemetryRelay wraps the log relay: every line is relayed
// as a (redacted, capped) subagent_log message; lifecycle records
// additionally update the registry and emit a subagent_state WS message.
func newSubagentTelemetryRelay(send func(v any) error, runKey string) func(taskIdx int, taskID string, line string) {
	return newSubagentTelemetryRelayOwned(send, runKey, nil)
}

// newSubagentTelemetryRelayOwned is newSubagentTelemetryRelay with an owner
// resolver: every entry it creates is stamped with the owning session id at
// record time, so ownership no longer depends on the spawning connection
// still being live. owner may be nil (no recorded owner).
func newSubagentTelemetryRelayOwned(send func(v any) error, runKey string, owner func() string) func(taskIdx int, taskID string, line string) {
	logRelay := newSubagentLogRelay(send)
	return func(taskIdx int, taskID string, line string) {
		logRelay(taskIdx, taskID, line)
		ownerID := ""
		if owner != nil {
			ownerID = owner()
		}

		var rec struct {
			Type             string             `json:"type"`
			TaskID           string             `json:"task_id,omitempty"`
			PID              int                `json:"pid,omitempty"`
			Goal             string             `json:"goal,omitempty"`
			Status           string             `json:"status,omitempty"`
			Step             int                `json:"step,omitempty"`
			Tool             string             `json:"tool,omitempty"`
			Iterations       int                `json:"iterations,omitempty"`
			DurationS        float64            `json:"duration_s,omitempty"`
			TokensUsed       int                `json:"tokens_used,omitempty"`
			Profile          string             `json:"profile,omitempty"`
			MaxRisk          string             `json:"max_risk,omitempty"`
			BudgetSeconds    int                `json:"budget_seconds,omitempty"`
			BudgetIterations int                `json:"budget_iterations,omitempty"`
			CostUSD          float64            `json:"cost_usd,omitempty"`
			BudgetCostUSD    float64            `json:"budget_cost_usd,omitempty"`
			Artifacts        []subagentArtifact `json:"artifacts,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return
		}
		taskID = strings.TrimSpace(taskID)
		recTaskID := strings.TrimSpace(rec.TaskID)
		if taskID != "" {
			// Never let an untrusted child stream hijack another task's
			// registry slot or evict live entries by forging rec.TaskID.
			if recTaskID != "" && recTaskID != taskID {
				return
			}
		} else if recTaskID != "" {
			taskID = recTaskID
		}
		if taskID == "" {
			return // no correlation id — nothing to track
		}

		switch rec.Type {
		case "subagent_queued":
			// Parent-synthesized (delegate_tasks pre-spawn): the task was
			// accepted but has not been spawned — the concurrency limiter
			// may still be holding it. profile/max_risk carry the DECLARED
			// values; the child's started record overwrites them with the
			// effective post-clamp values.
			subagentRegistryRecord(&subagentEntry{
				TaskID:       taskID,
				RunKey:       runKey,
				OwnerSession: ownerID,
				Goal:         redactGoal(rec.Goal),
				Profile:      rec.Profile,
				MaxRisk:      rec.MaxRisk,
				Phase:        "queued",
				Status:       "queued",
				StartedAt:    time.Now(),
			})
		case "subagent_started":
			started := &subagentEntry{
				TaskID:           taskID,
				RunKey:           runKey,
				OwnerSession:     ownerID,
				Goal:             redactGoal(rec.Goal),
				Phase:            "started",
				Status:           "running",
				PID:              rec.PID,
				StartedAt:        time.Now(),
				Profile:          rec.Profile,
				MaxRisk:          rec.MaxRisk,
				BudgetSeconds:    rec.BudgetSeconds,
				BudgetIterations: rec.BudgetIterations,
			}
			if validCostUSD(rec.CostUSD) {
				started.CostUSD = rec.CostUSD
			}
			if validCostUSD(rec.BudgetCostUSD) {
				started.BudgetCostUSD = rec.BudgetCostUSD
			}
			subagentRegistryRecord(started)
		case "subagent_progress":
			subagentRegistryUpdate(taskID, runKey, func(e *subagentEntry) {
				stampOwner(e, ownerID)
				if e.Phase == "finished" {
					return
				}
				e.Phase = "active"
				e.Step = rec.Step
				e.LastTool = rec.Tool
				// Budget/identity fields are re-asserted (and may first
				// arrive) on progress records; last report wins.
				if rec.Profile != "" {
					e.Profile = rec.Profile
				}
				if rec.MaxRisk != "" {
					e.MaxRisk = rec.MaxRisk
				}
				if rec.BudgetSeconds > 0 {
					e.BudgetSeconds = rec.BudgetSeconds
				}
				if rec.BudgetIterations > 0 {
					e.BudgetIterations = rec.BudgetIterations
				}
				if validCostUSD(rec.CostUSD) {
					e.CostUSD = rec.CostUSD
				}
				if validCostUSD(rec.BudgetCostUSD) {
					e.BudgetCostUSD = rec.BudgetCostUSD
				}
			})
		case "subagent_finished":
			alreadyFinished := false
			subagentRegistryUpdate(taskID, runKey, func(e *subagentEntry) {
				stampOwner(e, ownerID)
				if e.statsRecorded || e.Phase == "finished" {
					alreadyFinished = true
					return
				}
				e.statsRecorded = true
				e.Phase = "finished"
				e.Status = rec.Status
				e.Iterations = rec.Iterations
				e.DurationSeconds = rec.DurationS
				if rec.TokensUsed > 0 {
					e.TokensUsed = rec.TokensUsed
				}
				if validCostUSD(rec.CostUSD) {
					e.CostUSD = rec.CostUSD
				}
				if validCostUSD(rec.BudgetCostUSD) {
					e.BudgetCostUSD = rec.BudgetCostUSD
				}
				if len(rec.Artifacts) > 0 {
					e.Artifacts = rec.Artifacts
				}
				e.FinishedAt = time.Now()
			})
			if !alreadyFinished {
				if rec.Status == "success" || rec.Status == "partial" {
					subagentStats.completed.Add(1)
				} else {
					subagentStats.failed.Add(1)
				}
				if rec.TokensUsed > 0 {
					addSaturatingInt64(&subagentStats.tokens, int64(rec.TokensUsed))
				}
				if validCostUSD(rec.CostUSD) {
					addSaturatingInt64(&subagentStats.costMicros, int64(rec.CostUSD*1e6))
				}
			}
		case "subagent_result":
			// Parent-synthesized refinement: cost + artifact metadata
			// extracted from the framed result envelope (the envelope
			// itself never reaches this relay). Merge-only — once a task
			// has reached the terminal "finished" phase, ignore late
			// subagent_result records so untrusted streams cannot tamper
			// with cost or artifact fields.
			ignored := false
			subagentRegistryUpdate(taskID, runKey, func(e *subagentEntry) {
				stampOwner(e, ownerID)
				if e.Phase == "finished" {
					ignored = true
					return
				}
				if validCostUSD(rec.CostUSD) {
					e.CostUSD = rec.CostUSD
				}
				if validCostUSD(rec.BudgetCostUSD) {
					e.BudgetCostUSD = rec.BudgetCostUSD
				}
				if len(rec.Artifacts) > 0 {
					e.Artifacts = rec.Artifacts
				}
			})
			if ignored {
				return
			}
		default:
			return // tool_call/tool_result/unknown — log-only
		}

		// Fan the state transition out to the UI.
		subagentRegistryEmitState(send, taskID, taskIdx)
	}
}

// stampOwner records the owning session on an entry that has none yet; the
// first recorded owner is kept.
func stampOwner(e *subagentEntry, owner string) {
	if e.OwnerSession == "" {
		e.OwnerSession = owner
	}
}

// redactGoal redacts and caps a goal for storage/relay (operator surface,
// but model-controlled text — same treatment as the log relay).
func redactGoal(goal string) string {
	goal = redact.RedactSecrets(goal)
	// Rune-safe truncation: the constant promises chars, and a byte slice
	// at the boundary split multi-byte runes, corrupting the goal text with
	// invalid UTF-8 exactly when the clamp engaged (long goals are the
	// normal case for real tasks).
	if r := []rune(goal); len(r) > maxSubagentRegistryGoalChars {
		goal = string(r[:maxSubagentRegistryGoalChars])
	}
	return goal
}

// subagentRegistryEmitState fans a task's current registry entry out to
// the UI as a subagent_state WS message. Shared by the line relay
// (child-driven transitions) and the done relay (parent-driven terminal
// states for children that died without reporting).
func subagentRegistryEmitState(send func(v any) error, taskID string, taskIdx int) {
	snap := subagentRegistrySnapshot("")
	for _, e := range snap {
		if e.TaskID == taskID {
			msg := map[string]any{
				"type":             "subagent_state",
				"task_id":          e.TaskID,
				"task_idx":         taskIdx,
				"run_key":          e.RunKey,
				"phase":            e.Phase,
				"status":           e.Status,
				"step":             e.Step,
				"iterations":       e.Iterations,
				"tool":             e.LastTool,
				"duration_seconds": e.DurationSeconds,
				"tokens_used":      e.TokensUsed,
			}
			// Wire v2 fields — omitted when unset (0/empty), matching the
			// registry entry's omitempty JSON contract.
			if e.Goal != "" {
				msg["goal"] = e.Goal
			}
			if e.Profile != "" {
				msg["profile"] = e.Profile
			}
			if e.MaxRisk != "" {
				msg["max_risk"] = e.MaxRisk
			}
			if e.BudgetSeconds > 0 {
				msg["budget_seconds"] = e.BudgetSeconds
			}
			if e.BudgetIterations > 0 {
				msg["budget_iterations"] = e.BudgetIterations
			}
			if e.CostUSD > 0 {
				msg["cost_usd"] = e.CostUSD
			}
			if e.BudgetCostUSD > 0 {
				msg["budget_cost_usd"] = e.BudgetCostUSD
			}
			if len(e.Artifacts) > 0 {
				msg["artifacts"] = e.Artifacts
			}
			_ = send(msg)
			break
		}
	}
}

// ── Sub-agent stop control (per-card stop) ──────────────────────────
//
// Process-global registry of live per-task cancel functions, mirroring
// the promptCancels precedent: the WS subagent_cancel handler resolves a
// task_id to its cancel func without needing the owning connection's
// tool instance. Entries exist ONLY while a task is running — runTask
// registers before spawn and unregisters on every exit path, so the map
// is bounded by live tasks and stale ids are naturally rejected.

var subagentCtl struct {
	mu   sync.Mutex
	byID map[string]context.CancelFunc
}

// registerSubagentCancel records cancel as the live cancel func for
// taskID. The returned unregister removes the entry unconditionally —
// task ids are random per-task UUIDs, so no generation guard is needed.
func registerSubagentCancel(taskID string, cancel context.CancelFunc) (unregister func()) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || cancel == nil {
		return func() {}
	}
	subagentCtl.mu.Lock()
	if subagentCtl.byID == nil {
		subagentCtl.byID = map[string]context.CancelFunc{}
	}
	subagentCtl.byID[taskID] = cancel
	subagentCtl.mu.Unlock()

	return func() {
		subagentCtl.mu.Lock()
		delete(subagentCtl.byID, taskID)
		subagentCtl.mu.Unlock()
	}
}

// cancelSubagentTask cancels the running sub-agent for taskID, if any.
// Returns true when a live task was found and its cancel func invoked.
func cancelSubagentTask(taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}
	subagentCtl.mu.Lock()
	cancel, ok := subagentCtl.byID[taskID]
	subagentCtl.mu.Unlock()
	if !ok || cancel == nil {
		return false
	}
	cancel()
	return true
}

// newSubagentDoneRelay bridges parent-side terminal outcomes for
// sub-agents that died WITHOUT emitting their own subagent_finished
// record (user cancel, turn cancel, timeout, flood-kill, crash) into the
// registry and the WS subagent_state stream, so cards do not stay
// "running" forever. Known double-count edge: a child that emitted
// subagent_finished but whose framed result still failed to parse is
// counted twice in the failure counter — a counter-only inaccuracy on a
// malformed-output path.
func newSubagentDoneRelay(send func(v any) error, runKey string) func(taskIdx int, taskID, status string) {
	return newSubagentDoneRelayOwned(send, runKey, nil)
}

// newSubagentDoneRelayOwned is newSubagentDoneRelay with an owner resolver
// (see newSubagentTelemetryRelayOwned).
func newSubagentDoneRelayOwned(send func(v any) error, runKey string, owner func() string) func(taskIdx int, taskID, status string) {
	return func(taskIdx int, taskID, status string) {
		taskID = strings.TrimSpace(taskID)
		if taskID == "" {
			return
		}
		// First terminal report wins: this relay exists for children that
		// died without reporting (or whose framed result never parsed). Once
		// an entry has reached any terminal finished state (success, partial,
		// failed, error, or cancelled), subsequent calls must not overwrite
		// its status or double-count lifetime stats.
		alreadyRecorded := false
		ownerID := ""
		if owner != nil {
			ownerID = owner()
		}
		subagentRegistryUpdate(taskID, runKey, func(e *subagentEntry) {
			stampOwner(e, ownerID)
			if e.Phase == "finished" || e.statsRecorded {
				alreadyRecorded = true
				return
			}
			e.statsRecorded = true
			e.Phase = "finished"
			e.Status = status
			e.FinishedAt = time.Now()
		})
		// A user-initiated cancel is neither success nor failure for the
		// lifetime counters; every other no-result outcome is a failure.
		if !alreadyRecorded && status != "cancelled" {
			subagentStats.failed.Add(1)
		}
		// Fan the terminal state out to the UI.
		subagentRegistryEmitState(send, taskID, taskIdx)
	}
}

// ── Lifetime sub-agent counters (telemetry) ──────────────────────

var subagentStats struct {
	completed atomic.Int64
	failed    atomic.Int64
	tokens    atomic.Int64
	// costMicros accumulates the child-reported final cost estimates in
	// micro-USD (int64 atomic — float atomics are not available). Exposed
	// as the subagent_cost_usd sub-total so clients can render a total
	// including sub-agents without client-side arithmetic.
	costMicros atomic.Int64
}

// subagentStatsSnapshot returns the lifetime sub-agent counters plus the
// number of currently non-finished registry entries. Queued entries
// (accepted but not yet spawned) count as neither active nor finished.
func subagentStatsSnapshot() map[string]any {
	active := 0
	for _, e := range subagentRegistrySnapshot("") {
		// queued tasks are accepted-but-not-spawned: neither live nor done.
		if e.Phase == "started" || e.Phase == "active" {
			active++
		}
	}
	return map[string]any{
		"completed":   subagentStats.completed.Load(),
		"failed":      subagentStats.failed.Load(),
		"active":      active,
		"tokens_used": subagentStats.tokens.Load(),
		"cost_usd":    float64(subagentStats.costMicros.Load()) / 1e6,
	}
}

// handleSubagentRegistry serves GET /api/subagents — the registry snapshot
// (optionally filtered by ?key=<run_key>). With session_id it is scoped to
// that session (session token required, like /api/jobs). Without session_id
// it is the operator view of every run, available only to a caller that
// presents the instance token in its header and a local (or absent) Origin.
func handleSubagentRegistry(store *session.Store, instanceToken string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("key")
		var entries []subagentEntry
		if r.URL.Query().Get("session_id") == "" {
			if !presentsInstanceTokenHeader(r, instanceToken) {
				http.Error(w, "missing session_id", http.StatusBadRequest)
				return
			}
			if err := exactLocalOrigin(r.Header.Get("Origin"), r.Host); err != nil {
				http.Error(w, "Origin not allowed", http.StatusForbidden)
				return
			}
			entries = subagentRegistrySnapshot(key)
		} else {
			sess, code, msg := authenticateJobsRequest(store, r)
			if code != 0 {
				http.Error(w, msg, code)
				return
			}
			live := subagentRunKeysForSession(sess.ID)
			all := subagentRegistrySnapshot("")
			entries = make([]subagentEntry, 0, len(all))
			for _, e := range all {
				if subagentEntryOwnedBy(e, sess.ID, live) && (key == "" || e.RunKey == key) {
					entries = append(entries, e)
				}
			}
		}
		if entries == nil {
			entries = []subagentEntry{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entries": entries,
			"count":   len(entries),
		})
	})
}

// subagentEntryOwnedBy reports whether an entry belongs to sessionID: by the
// owner recorded at spawn, or — for entries with no recorded owner — by the
// live run keys currently bound to the session.
func subagentEntryOwnedBy(e subagentEntry, sessionID string, liveRunKeys map[string]bool) bool {
	if e.OwnerSession != "" {
		return e.OwnerSession == sessionID
	}
	return e.RunKey != "" && liveRunKeys[e.RunKey]
}

// subagentRunKeysForSession returns the registry run keys that belong to a
// session: the ids of live WebSocket connections currently bound to it and
// the ids of headless runs started for it.
func subagentRunKeysForSession(sessionID string) map[string]bool {
	keys := map[string]bool{}
	if sessionID == "" {
		return keys
	}
	for _, c := range wsConnsForSession(sessionID) {
		keys[c.ID] = true
	}
	// run.SessionID is written under run.mu (session frame, turn end), so
	// collect the runs under the registry lock and read each one under its
	// own lock afterwards, without nesting the two.
	serveRuns.mu.Lock()
	runs := make(map[string]*serveRun, len(serveRuns.runs))
	for id, run := range serveRuns.runs {
		runs[id] = run
	}
	serveRuns.mu.Unlock()
	for id, run := range runs {
		run.mu.Lock()
		match := run.SessionID == sessionID
		run.mu.Unlock()
		if match {
			keys[id] = true
		}
	}
	return keys
}

// subagentTaskOwnedBySession reports whether taskID was spawned by sessionID.
// Unknown tasks are not owned by anyone.
func subagentTaskOwnedBySession(taskID, sessionID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || sessionID == "" {
		return false
	}
	subagentReg.mu.Lock()
	e, ok := subagentReg.byID[taskID]
	var snap subagentEntry
	if ok {
		snap = *e
	}
	subagentReg.mu.Unlock()
	if !ok {
		return false
	}
	if snap.OwnerSession != "" {
		return snap.OwnerSession == sessionID
	}
	return snap.RunKey != "" && subagentRunKeysForSession(sessionID)[snap.RunKey]
}
