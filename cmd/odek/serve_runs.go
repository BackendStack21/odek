package main

// serve_runs.go — headless REST agent runs + server observability:
//
//	POST   /api/prompt                     start a run (no WebSocket needed)
//	GET    /api/runs                       recent runs
//	GET    /api/runs/{id}                  run detail (status, result, events)
//	DELETE /api/runs/{id}                  cancel a run
//	GET    /api/runs/{id}/approvals        pending approval requests
//	POST   /api/runs/{id}/approvals/{aid}  answer one (approve|deny|trust)
//	POST   /api/runs/{id}/cancel           cancel a run
//	GET    /api/events                     recent odek.event/v1 runtime events
//	GET    /api/usage                      server-lifetime usage aggregates
//	GET    /api/connections                live WebSocket connections
//	DELETE /api/connections/{id}           kick a connection
//
// Runs execute the exact same handlePrompt path as WebSocket prompts
// (@-refs, attachments, audit, per-turn persistence), so a REST client gets
// identical semantics — only the transport differs. Approval prompts block
// inside the agent loop exactly as they do on the socket; the REST approval
// bridge lets a management client answer them remotely through
// wsApprover.HandleResponse (same trust caching and friction as the UI).
//
// Auth: every endpoint sits behind the apiAuth wrapper (per-instance token +
// loopback Host + local-origin on mutations), i.e. operator-only. The agent
// itself can neither read nor answer these endpoints — its browser/http
// tools refuse loopback via the SSRF guard and it never holds the token.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/events"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/resource"
	"github.com/BackendStack21/odek/internal/session"
	golangws "golang.org/x/net/websocket"
)

// ── Runtime events ring ───────────────────────────────────────────────

// serveEventsCap bounds the in-memory odek.event/v1 ring. Events already
// carry SHA-256 arg hashes (never raw args) and pass redaction at emission,
// so retaining them is safe; the cap keeps a hostile run from growing the
// buffer without bound.
const serveEventsCap = 500

type eventsRing struct {
	mu     sync.Mutex
	events []events.Event
}

var serveEvents = &eventsRing{}

func (r *eventsRing) add(ev events.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	if len(r.events) > serveEventsCap {
		drop := len(r.events) - serveEventsCap
		copy(r.events, r.events[drop:])
		clear(r.events[serveEventsCap:])
		r.events = r.events[:serveEventsCap]
	}
}

// snapshot returns up to limit most-recent events, filtered by run_id /
// session_id when non-empty, oldest-first. With more matches than the
// limit, the window is the MOST RECENT matches (previously it walked
// oldest-first and stopped at the limit, serving stale events once the
// ring held more entries than the limit). A limit <= 0 returns all
// matching events, oldest-first.
func (r *eventsRing) snapshot(limit int, runID, sessionID string) []events.Event {
	r.mu.Lock()
	defer r.mu.Unlock()

	matches := r.events
	if runID != "" || sessionID != "" {
		matches = make([]events.Event, 0, len(r.events))
		for _, ev := range r.events {
			if runID != "" && ev.RunID != runID {
				continue
			}
			if sessionID != "" && ev.SessionID != sessionID {
				continue
			}
			matches = append(matches, ev)
		}
	}

	if limit > 0 && len(matches) > limit {
		matches = matches[len(matches)-limit:]
	}
	out := make([]events.Event, len(matches))
	copy(out, matches) // ring may keep appending; don't alias its slice
	return out
}

func (r *eventsRing) reset() {
	r.mu.Lock()
	r.events = nil
	r.mu.Unlock()
}

// handleEvents serves the recent runtime-event feed (GET /api/events).
func handleEvents() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// snapshot() treats limit<=0 as "return everything"; only absent or
		// unparseable params get the default. An explicit limit=0 must reach
		// snapshot so clients can request the untruncated feed.
		limit := 100
		if q := r.URL.Query().Get("limit"); q != "" {
			if v, err := strconv.Atoi(q); err == nil {
				limit = v
			}
		}
		if limit < 0 {
			limit = 0
		}
		if limit > serveEventsCap {
			limit = serveEventsCap
		}
		evs := serveEvents.snapshot(limit, r.URL.Query().Get("run_id"), r.URL.Query().Get("session_id"))
		if evs == nil {
			evs = []events.Event{}
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"events": evs, "count": len(evs)})
	}
}

// ── Server usage aggregates ────────────────────────────────────────────

// serveStats accumulates server-lifetime counters. handlePrompt is the
// single increment site so WebSocket prompts and REST runs are counted
// identically.
var serveStats struct {
	PromptsStarted   int64
	PromptsCompleted int64
	PromptsFailed    int64
	TokensIn         int64
	TokensOut        int64
	// CostMicroUSD is the cost of the tokens recorded through
	// recordServeTokens, priced per the model each turn actually used.
	// PricedTokensIn/Out count the tokens that cost covers; PricedAny
	// is 1 once any recorded turn ran on a model with configured prices.
	CostMicroUSD    int64
	PricedTokensIn  int64
	PricedTokensOut int64
	PricedAny       int64
	PlansCreated    int64
	PlansUpdated    int64
	PlansBlocked    int64
}

// recordPlanUsage folds plan lifecycle events into the lifetime usage
// counters. Counts and version stay on the event stream; this is the
// dashboard rollup only.
func recordPlanUsage(ev events.Event) {
	switch ev.Type {
	case events.TypePlanCreated:
		atomic.AddInt64(&serveStats.PlansCreated, 1)
	case events.TypePlanUpdated:
		atomic.AddInt64(&serveStats.PlansUpdated, 1)
	case events.TypePlanBlocked:
		atomic.AddInt64(&serveStats.PlansBlocked, 1)
	}
}

// handleUsage reports server-lifetime usage plus an estimated spend from the
// resolved per-million prices. Costs are absent (0, prices_configured=false)
// when the operator has not configured prices — clients must render that as
// "unavailable", not $0.
// recordServeTokens adds one turn's provider usage to the server counters and
// prices it with the model the turn ran on, so per-run and per-prompt model
// overrides use their own model_prices entry.
func recordServeTokens(limits budget.Limits, model string, in, out int) {
	atomic.AddInt64(&serveStats.TokensIn, int64(in))
	atomic.AddInt64(&serveStats.TokensOut, int64(out))
	inPrice, outPrice := limits.ResolvePrices(model)
	atomic.AddInt64(&serveStats.CostMicroUSD, int64(math.Round(float64(in)*inPrice+float64(out)*outPrice)))
	atomic.AddInt64(&serveStats.PricedTokensIn, int64(in))
	atomic.AddInt64(&serveStats.PricedTokensOut, int64(out))
	if inPrice > 0 || outPrice > 0 {
		atomic.StoreInt64(&serveStats.PricedAny, 1)
	}
}

// usageView reports the counters of this process.
func usageView(resolved config.ResolvedConfig) map[string]any {
	in := atomic.LoadInt64(&serveStats.TokensIn)
	out := atomic.LoadInt64(&serveStats.TokensOut)
	inPrice, outPrice := resolved.Limits.ResolvePrices(resolved.Model)
	// Tokens recorded per turn carry their own model's cost; any
	// remainder is priced at the configured model.
	restIn := in - atomic.LoadInt64(&serveStats.PricedTokensIn)
	restOut := out - atomic.LoadInt64(&serveStats.PricedTokensOut)
	if restIn < 0 {
		restIn = 0
	}
	if restOut < 0 {
		restOut = 0
	}
	cost := float64(atomic.LoadInt64(&serveStats.CostMicroUSD))/1e6 +
		float64(restIn)/1e6*inPrice + float64(restOut)/1e6*outPrice
	pricesConfigured := inPrice > 0 || outPrice > 0 || atomic.LoadInt64(&serveStats.PricedAny) == 1
	return map[string]any{
		"prompts_started":    atomic.LoadInt64(&serveStats.PromptsStarted),
		"prompts_completed":  atomic.LoadInt64(&serveStats.PromptsCompleted),
		"prompts_failed":     atomic.LoadInt64(&serveStats.PromptsFailed),
		"tokens_in":          in,
		"tokens_out":         out,
		"plans_created":      atomic.LoadInt64(&serveStats.PlansCreated),
		"plans_updated":      atomic.LoadInt64(&serveStats.PlansUpdated),
		"plans_blocked":      atomic.LoadInt64(&serveStats.PlansBlocked),
		"estimated_cost_usd": cost,
		"prices_configured":  pricesConfigured,
		"model":              resolved.Model,
		"ws_connections":     atomic.LoadInt64(&serveWSConnections),
		"runs_active":        activeRunCount(),
		"subagents":          subagentStatsSnapshot(),
	}
}

func handleUsage(resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, usageView(resolved))
	}
}

// ── WebSocket connection registry ─────────────────────────────────────

// wsConnInfo tracks one live WebSocket connection. The handleWS processor
// loop mutates the live fields under mu; snapshots serialize only the wire
// fields. RemoteAddr is the socket peer; session/model/busy reflect the
// connection's most recent state. No tokens are ever stored here.
type wsConnInfo struct {
	// Wire fields (serialized).
	ID          string    `json:"id"`
	RemoteAddr  string    `json:"remote_addr"`
	ConnectedAt time.Time `json:"connected_at"`
	Prompts     int64     `json:"prompts"`
	SessionID   string    `json:"session_id"`
	Model       string    `json:"model"`
	Busy        bool      `json:"busy"`

	// Live state (never serialized; unexported).
	mu        sync.Mutex
	conn      *golangws.Conn
	sink      func(map[string]any) // in-process client instead of conn; set before registering
	wakeSlot  *connWakeSlot        // guarded enqueue for wake-on-complete (nil until bound)
	wakeToken string               // secret stamp on slot-posted wake items
}

func (c *wsConnInfo) setLive(session string, busy bool) {
	c.mu.Lock()
	c.SessionID, c.Busy = session, busy
	c.mu.Unlock()
}

// currentSessionID returns the session the connection is bound to right now.
func (c *wsConnInfo) currentSessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.SessionID
}

// deliver sends a frame that did not originate in the connection's own turn.
func (c *wsConnInfo) deliver(frame map[string]any) {
	switch {
	case c.sink != nil:
		c.sink(frame)
	case c.conn != nil:
		writeWSJSON(c.conn, frame)
	}
}

func (c *wsConnInfo) setModel(model string) {
	c.mu.Lock()
	c.Model = model
	c.mu.Unlock()
}

// isBusy reports the connection's busy flag (wake dispatcher's per-session
// exclusion reads this — see cmd/odek/bg_wake.go).
func (c *wsConnInfo) isBusy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Busy
}

// bindWakeSlot installs the connection's wake-on-complete delivery slot and
// its secret token under the connection lock. The wake dispatcher reads both
// from timer goroutines via wakeTarget, so an unsynchronized write here would
// race with an in-flight wake for the freshly registered connection.
func (c *wsConnInfo) bindWakeSlot(slot *connWakeSlot, token string) {
	c.mu.Lock()
	c.wakeSlot, c.wakeToken = slot, token
	c.mu.Unlock()
}

// wakeTarget returns the connection's wake slot and token under the lock;
// either may be nil/empty before bindWakeSlot runs.
func (c *wsConnInfo) wakeTarget() (*connWakeSlot, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wakeSlot, c.wakeToken
}

// wsConnsForSession returns the live connections currently bound to a
// session (wake delivery + per-session busy checks).
func wsConnsForSession(sessionID string) []*wsConnInfo {
	wsConnRegistry.mu.RLock()
	defer wsConnRegistry.mu.RUnlock()
	out := make([]*wsConnInfo, 0, 1)
	for _, c := range wsConnRegistry.conns {
		c.mu.Lock()
		bound := c.SessionID == sessionID
		c.mu.Unlock()
		if bound {
			out = append(out, c)
		}
	}
	return out
}

// recordPrompt bumps the per-connection prompt counter under the lock.
func (c *wsConnInfo) recordPrompt() {
	c.mu.Lock()
	c.Prompts++
	c.mu.Unlock()
}

// wireCopy returns a serialization-safe copy. Built field-by-field rather
// than a struct copy — wsConnInfo embeds a sync.Mutex, and copying a locked
// (or even unlocked) lock by value is a vet error and a real bug source.
func (c *wsConnInfo) wireCopy() wsConnInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return wsConnInfo{
		ID:          c.ID,
		RemoteAddr:  c.RemoteAddr,
		ConnectedAt: c.ConnectedAt,
		Prompts:     c.Prompts,
		SessionID:   c.SessionID,
		Model:       c.Model,
		Busy:        c.Busy,
	}
}

// kick closes the underlying socket. That unblocks the handleWS reader; its
// defers (agent.Close, sandbox cleanup) then run, so a kick is a clean
// teardown, not a leak.
func (c *wsConnInfo) kick() {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		forceCloseWS(conn)
	}
}

// wsConnRegistry maps connection IDs to live connection info.
var wsConnRegistry struct {
	mu    sync.RWMutex
	conns map[string]*wsConnInfo
}

func init() { wsConnRegistry.conns = map[string]*wsConnInfo{} }

func wsConnRegister(info *wsConnInfo) {
	wsConnRegistry.mu.Lock()
	wsConnRegistry.conns[info.ID] = info
	wsConnRegistry.mu.Unlock()
}

func wsConnUnregister(id string) {
	wsConnRegistry.mu.Lock()
	delete(wsConnRegistry.conns, id)
	wsConnRegistry.mu.Unlock()
}

func wsConnList() []wsConnInfo {
	wsConnRegistry.mu.RLock()
	defer wsConnRegistry.mu.RUnlock()
	out := make([]wsConnInfo, 0, len(wsConnRegistry.conns))
	for _, c := range wsConnRegistry.conns {
		out = append(out, c.wireCopy())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ConnectedAt.Before(out[j].ConnectedAt) })
	return out
}

func wsConnKick(id string) bool {
	wsConnRegistry.mu.RLock()
	c, ok := wsConnRegistry.conns[id]
	wsConnRegistry.mu.RUnlock()
	if !ok {
		return false
	}
	c.kick()
	return true
}

func newWSConnID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Fail closed like session.GenerateAuthToken: on entropy failure a
		// zero ID would be predictable AND collide across connections
		// (kick/cancel would target the first match).
		panic("odek: crypto/rand unavailable for connection ID: " + err.Error())
	}
	return "conn-" + hex.EncodeToString(b)
}

// handleConnections implements GET /api/connections.
func handleConnections() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		conns := wsConnList()
		writeAPIJSON(w, http.StatusOK, map[string]any{"connections": conns, "count": len(conns)})
	}
}

// handleConnectionKick implements DELETE /api/connections/{id}.
func handleConnectionKick() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/connections/")
		if id == "" {
			http.Error(w, "missing connection id", http.StatusBadRequest)
			return
		}
		if !wsConnKick(id) {
			http.Error(w, "connection not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// ── Headless runs ─────────────────────────────────────────────────────

const (
	serveRunsCap           = 100 // total registry bound
	serveRunsCompletedKept = 20  // newest completed runs kept on eviction
	maxRunApprovalWait     = 10 * time.Minute
	serveRunEventsKept     = 200 // per-run event tail bound (count)
	// Byte bounds for the tail: each recorded value is clipped to
	// serveRunEventFieldMax and the whole tail stays under
	// serveRunEventsMaxBytes, so tool output cannot pin memory in finished runs.
	serveRunEventFieldMax  = 8 << 10
	serveRunEventsMaxBytes = 4 << 20
	// maxActiveServeRuns caps concurrently-running (or approval-waiting)
	// REST runs. The WS surface caps itself at maxWSConnections (each
	// connection spawns an agent — and a sandbox container); the REST run
	// path spawns the same per-run cost, so it gets the same bound. Without
	// it, a script looping POST /api/prompt could spawn unbounded agents,
	// MCP clients, and containers (2026-08 audit).
	maxActiveServeRuns = 20
)

// Sentinel errors mapped to HTTP statuses by handlePromptStart.
var (
	errInvalidSessionToken = errors.New("invalid session token")
	errSessionNotFound     = errors.New("session not found")
	errTooManyActiveRuns   = errors.New("too many active runs")
	errServeShuttingDown   = errors.New("server is shutting down")
)

// serveRun is one headless agent execution started via POST /api/prompt.
type serveRun struct {
	// Serialized state (via snapshot).
	Task         string    `json:"task,omitempty"`
	ID           string    `json:"id"`
	SessionID    string    `json:"session_id"`
	Model        string    `json:"model"`
	Status       string    `json:"status"` // running | waiting_approval | completed | failed | cancelled
	StartedAt    time.Time `json:"started_at"`
	EndedAt      time.Time `json:"ended_at,omitempty"`
	InputTokens  int64     `json:"input_tokens,omitempty"`
	OutputTokens int64     `json:"output_tokens,omitempty"`
	Result       string    `json:"result,omitempty"`
	Error        string    `json:"error,omitempty"`

	mu              sync.Mutex
	cond            *sync.Cond
	events          []map[string]any // bounded event tail (count and bytes)
	eventSizes      []int            // approximate retained bytes per tail event
	eventBytes      int              // sum of eventSizes
	pending         map[string]*approvalRequest
	approver        *wsApprover
	cancel          context.CancelFunc
	cleanup         func()
	resourcesActive bool // agent/MCP/sandbox cleanup is still in progress
}

// record is the run's event sink — the sendFn handed to newServeAgent and
// handlePrompt instead of a WebSocket. It captures approval requests for
// the REST bridge, accumulates the answer text, and keeps a bounded tail.
func (r *serveRun) record(v any) error {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch m["type"] {
	case "approval_request":
		// A late frame from a still-draining loop must not resurrect a
		// terminal (cancelled/completed/failed) run as waiting_approval.
		if req, ok := approvalRequestFromMap(m); ok && !runStatusTerminal(r.Status) {
			r.pending[req.ID] = req
			r.Status = "waiting_approval"
		}
	case "approval_ack", "approval_expired":
		// An expired approval is gone from the approver (the tool was
		// denied by timeout and the loop moved on); keeping it listed would
		// leave pollers answering a phantom request that now returns 404.
		if id, _ := m["id"].(string); id != "" {
			delete(r.pending, id)
		}
		if len(r.pending) == 0 && r.Status == "waiting_approval" {
			r.Status = "running"
		}
	case "token", "token_delta":
		// A still-draining loop must not grow a terminal run's result —
		// the snapshot served by GET /api/runs/{id} would change between
		// polls after the run already completed/failed.
		if c, _ := m["content"].(string); c != "" && !runStatusTerminal(r.Status) {
			r.Result += c
		}
	case "answer_superseded":
		// The text streamed since the last tool call was a draft the loop
		// is replacing; the result must hold only the revised answer.
		if !runStatusTerminal(r.Status) {
			r.Result = ""
		}
	case "tool_call":
		// Notes remain in the event timeline. A tool ends their text burst,
		// so the final result contains the eventual answer instead of every
		// assistant preamble concatenated with it.
		if !runStatusTerminal(r.Status) {
			r.Result = ""
		}
	case "error":
		// First error wins. NOT terminal-gated: the cancel path flips the
		// status to "cancelled" first and the unwinding loop's error event
		// arrives afterwards — dropping it would leave the run with a
		// terminal status but no explanation (and starve clients polling
		// for the unwind). Repeated late errors must not overwrite it.
		if msg, _ := m["message"].(string); msg != "" && r.Error == "" {
			r.Error = msg
		}
	case "done":
		// Numeric fields arrive as Go ints inside the event map (they are
		// only float64 after a JSON round trip) — accept both.
		r.InputTokens = numberOf(m["inputTokens"])
		r.OutputTokens = numberOf(m["outputTokens"])
	case "session":
		if id, _ := m["session_id"].(string); id != "" {
			r.SessionID = id
		}
		// The session event carries the session auth token for live WS
		// clients; recording it into the run's event tail would hand the
		// token to any instance-token holder via GET /api/runs/{id},
		// defeating the §24 cookie-only-vs-token-holder boundary
		// (2026-08 audit). Strip it from the recorded copy.
		delete(m, "auth_token")
	}
	m, size := clipRunEvent(m)
	r.events = append(r.events, m)
	r.eventSizes = append(r.eventSizes, size)
	r.eventBytes += size
	for len(r.events) > serveRunEventsKept || (r.eventBytes > serveRunEventsMaxBytes && len(r.events) > 1) {
		r.eventBytes -= r.eventSizes[0]
		r.events[0] = nil
		r.events = r.events[1:]
		r.eventSizes = r.eventSizes[1:]
	}
	r.cond.Broadcast()
	return nil
}

// clipRunEvent returns a copy of the event frame with oversized values
// shortened (head and tail kept around a truncation marker) and the
// approximate retained size of the copy. Nested values are measured by their
// JSON encoding and replaced by a marker when they exceed the field bound.
func clipRunEvent(m map[string]any) (map[string]any, int) {
	out := make(map[string]any, len(m))
	size := 0
	for k, v := range m {
		switch t := v.(type) {
		case string:
			t = clipRunEventString(t)
			out[k] = t
			size += len(k) + len(t)
		case nil, bool, int, int64, float64:
			out[k] = v
			size += len(k) + 8
		default:
			b, err := json.Marshal(v)
			if err != nil || len(b) > serveRunEventFieldMax {
				marker := fmt.Sprintf("[%d bytes omitted from run event tail]", len(b))
				if err != nil {
					marker = "[value omitted from run event tail]"
				}
				out[k] = marker
				size += len(k) + len(marker)
			} else {
				out[k] = v
				size += len(k) + len(b)
			}
		}
	}
	return out, size
}

func clipRunEventString(s string) string {
	if len(s) <= serveRunEventFieldMax {
		return s
	}
	half := serveRunEventFieldMax / 2
	// Move each cut to a rune boundary; invalid bytes elsewhere are kept.
	h, t := half, len(s)-half
	for h > 0 && !utf8.RuneStart(s[h]) {
		h--
	}
	for t < len(s) && !utf8.RuneStart(s[t]) {
		t++
	}
	head, tail := s[:h], s[t:]
	return fmt.Sprintf("%s\n[... %d bytes omitted ...]\n%s", head, len(s)-len(head)-len(tail), tail)
}

// numberOf extracts an int64 from a map value that may be int, int64, or
// float64 (depending on whether the map came from Go code or JSON).
func numberOf(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// approvalRequestFromMap rebuilds an approvalRequest from the generic event
// map (the wsApprover sends its typed struct through sendFn as a value, so
// the typed path is handled by the caller; this covers the map form).
func approvalRequestFromMap(m map[string]any) (*approvalRequest, bool) {
	id, _ := m["id"].(string)
	if id == "" {
		return nil, false
	}
	req := &approvalRequest{ID: id}
	req.Type, _ = m["type"].(string)
	req.Risk, _ = m["risk"].(string)
	req.Command, _ = m["command"].(string)
	req.Description, _ = m["description"].(string)
	if b, ok := m["is_operation"].(bool); ok {
		req.IsOperation = b
	}
	if b, ok := m["allow_trust"].(bool); ok {
		req.AllowTrust = b
	}
	if b, ok := m["friction"].(bool); ok {
		req.Friction = b
	}
	req.FrictionApprovals = int(numberOf(m["friction_approvals"]))
	return req, true
}

// recordApprovalRequest captures a typed approvalRequest (the form
// wsApprover actually sends).
func (r *serveRun) recordApprovalRequest(req approvalRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if runStatusTerminal(r.Status) {
		// finish() cleared r.pending; never repopulate it for a dead run.
		r.cond.Broadcast()
		return
	}
	cp := req
	r.pending[req.ID] = &cp
	if r.Status == "running" {
		r.Status = "waiting_approval"
	}
	r.cond.Broadcast()
}

// finish transitions the run to a terminal status (once) and wakes waiters.
func (r *serveRun) finish(status, errMsg string) {
	r.mu.Lock()
	if !runStatusTerminal(r.Status) {
		r.Status = status
		r.EndedAt = time.Now().UTC()
	}
	if errMsg != "" && r.Error == "" {
		r.Error = errMsg
	}
	r.pending = map[string]*approvalRequest{}
	r.cond.Broadcast()
	r.mu.Unlock()
}

func runStatusTerminal(s string) bool {
	return s == "completed" || s == "failed" || s == "cancelled"
}

// snapshot returns the serializable run state, optionally with the event
// tail and pending approvals expanded.
func (r *serveRun) snapshot(includeEvents bool) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]any{
		"id":            r.ID,
		"session_id":    r.SessionID,
		"model":         r.Model,
		"task":          r.Task,
		"status":        r.Status,
		"started_at":    r.StartedAt,
		"ended_at":      r.EndedAt,
		"input_tokens":  r.InputTokens,
		"output_tokens": r.OutputTokens,
		"result":        r.Result,
		"error":         r.Error,
	}
	pending := make([]map[string]any, 0, len(r.pending))
	for _, p := range r.pending {
		pending = append(pending, map[string]any{
			"id": p.ID, "risk": p.Risk, "command": p.Command,
			"description": p.Description, "allow_trust": p.AllowTrust,
			"friction": p.Friction, "friction_approvals": p.FrictionApprovals,
			"requires_confirmation": restApprovalFrictionEnabled,
		})
	}
	out["pending_approvals"] = pending
	if includeEvents {
		evs := make([]map[string]any, len(r.events))
		copy(evs, r.events)
		out["events"] = evs
	}
	return out
}

func (r *serveRun) isTerminal() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return runStatusTerminal(r.Status)
}

// releaseResources runs the run's teardown exactly at the lifecycle boundary
// where its agent and external resources cease to count against capacity.
// The nested defer clears the activity marker even if teardown panics; the
// caller's outer panic guard still records the run failure.
func (r *serveRun) releaseResources() {
	r.mu.Lock()
	cleanup := r.cleanup
	// Drop the references that keep the agent graph (and, through the
	// engine's persist callback, the run's whole in-memory session) alive:
	// a finished run stays in the registry for its snapshot, but only the
	// snapshot fields need to survive.
	r.cleanup = nil
	r.cancel = nil
	r.approver = nil
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.resourcesActive = false
		r.mu.Unlock()
	}()
	if cleanup != nil {
		cleanup()
	}
}

func newRunID() string {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		// Fail closed: predictable/colliding run IDs would let one run's
		// cancel/approval operations target another's.
		panic("odek: crypto/rand unavailable for run ID: " + err.Error())
	}
	return "run-" + hex.EncodeToString(b)
}

// ── Run registry ──────────────────────────────────────────────────────

var serveRuns struct {
	mu   sync.Mutex
	runs map[string]*serveRun
	// shuttingDown is set (under mu) by the shutdown sweep. From then on
	// admitServeRun refuses new runs, so the sweep sees every run that
	// will ever exist and serveRunsWG.Add never races the drain's Wait.
	shuttingDown bool
}

// serveRunsWG tracks headless run goroutines so shutdown can wait (bounded,
// see drainServeWork) for them instead of killing runs mid-flight at process
// exit — their deferred cleanup (agent.Close → docker rm -f) would never run.
var serveRunsWG sync.WaitGroup

// serveRunSem atomically bounds concurrent headless runs before newServeAgent
// allocates Docker containers or MCP subprocesses.
var serveRunSem = make(chan struct{}, maxActiveServeRuns)

func init() { serveRuns.runs = map[string]*serveRun{} }

// admitServeRun registers a run and tracks its goroutine in serveRunsWG,
// atomically with the shutdown check: once shutdown has begun the run is
// refused (errServeShuttingDown) and nothing is registered or tracked. On
// success the caller must start the run goroutine, which calls
// serveRunsWG.Done.
func admitServeRun(r *serveRun) error {
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	if serveRuns.shuttingDown {
		return errServeShuttingDown
	}
	registerRunLocked(r)
	serveRunsWG.Add(1)
	return nil
}

// serveRunsShuttingDown reports whether shutdown has stopped admitting runs.
func serveRunsShuttingDown() bool {
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	return serveRuns.shuttingDown
}

// openServeRunAdmission starts a server lifetime that admits runs.
func openServeRunAdmission() {
	serveRuns.mu.Lock()
	serveRuns.shuttingDown = false
	serveRuns.mu.Unlock()
}

// registerRun adds the run to the registry, evicting the oldest completed
// runs when over the cap. Running runs are never evicted.
func registerRun(r *serveRun) {
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	registerRunLocked(r)
}

// registerRunLocked is registerRun with serveRuns.mu already held.
func registerRunLocked(r *serveRun) {
	serveRuns.runs[r.ID] = r
	if len(serveRuns.runs) <= serveRunsCap {
		return
	}
	type aged struct {
		id string
		t  time.Time
	}
	var completed []aged
	for id, rr := range serveRuns.runs {
		rr.mu.Lock()
		st, end, activeResources := rr.Status, rr.EndedAt, rr.resourcesActive
		rr.mu.Unlock()
		if runStatusTerminal(st) && !activeResources {
			completed = append(completed, aged{id, end})
		}
	}
	sort.Slice(completed, func(i, j int) bool { return completed[i].t.Before(completed[j].t) })
	if len(completed) == 0 {
		// Nothing evictable: every run is still active. The active-run cap
		// bounds that population, so the registry cannot grow without
		// bound here (the old hard-cap clause no-oped in this case —
		// 2026-08 audit).
		return
	}
	// Evict as many of the oldest completed runs as needed to get back to
	// the cap, but keep the newest serveRunsCompletedKept when possible.
	evict := len(serveRuns.runs) - serveRunsCap
	if maxEvict := len(completed) - serveRunsCompletedKept; evict > maxEvict {
		evict = maxEvict
	}
	if evict < 1 {
		evict = 1 // hard cap wins — must shrink somehow
	}
	if evict > len(completed) {
		evict = len(completed)
	}
	for _, a := range completed[:evict] {
		delete(serveRuns.runs, a.id)
	}
}

func lookupRun(id string) *serveRun {
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	return serveRuns.runs[id]
}

// sessionHasActiveRun reports whether a non-terminal headless run is bound to
// the session.
func sessionHasActiveRun(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	for _, rr := range serveRuns.runs {
		rr.mu.Lock()
		match := rr.SessionID == sessionID && !runStatusTerminal(rr.Status)
		rr.mu.Unlock()
		if match {
			return true
		}
	}
	return false
}

func activeRunCount() int {
	serveRuns.mu.Lock()
	defer serveRuns.mu.Unlock()
	n := 0
	for _, rr := range serveRuns.runs {
		rr.mu.Lock()
		if rr.Status == "running" || rr.Status == "waiting_approval" || rr.resourcesActive {
			n++
		}
		rr.mu.Unlock()
	}
	return n
}

// listRunsWire returns run snapshots (no events) newest-first.
func listRunsWire(limit int) []map[string]any {
	serveRuns.mu.Lock()
	runs := make([]*serveRun, 0, len(serveRuns.runs))
	for _, rr := range serveRuns.runs {
		runs = append(runs, rr)
	}
	serveRuns.mu.Unlock()

	out := make([]map[string]any, 0, len(runs))
	for _, rr := range runs {
		out = append(out, rr.snapshot(false))
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i]["started_at"].(time.Time)
		b, _ := out[j]["started_at"].(time.Time)
		return a.After(b)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// cancelActiveServeRuns cancels every headless run that has not reached a
// terminal status (serve shutdown). Cancelling interrupts pending approvals
// and the run context, so the run goroutines unwind and their deferred
// cleanup (agent close, sandbox removal, MCP teardown) runs inside the
// shutdown drain instead of being cut off at process exit. Returns the
// number of runs cancelled.
func cancelActiveServeRuns() int {
	serveRuns.mu.Lock()
	serveRuns.shuttingDown = true // no run can be admitted after this sweep
	runs := make([]*serveRun, 0, len(serveRuns.runs))
	for _, rr := range serveRuns.runs {
		runs = append(runs, rr)
	}
	serveRuns.mu.Unlock()

	n := 0
	for _, rr := range runs {
		rr.mu.Lock()
		terminal := runStatusTerminal(rr.Status)
		rr.mu.Unlock()
		if terminal {
			continue
		}
		cancelRun(rr)
		n++
	}
	return n
}

// resetServeRuns clears the registry (tests).
func resetServeRuns() {
	serveRuns.mu.Lock()
	serveRuns.runs = map[string]*serveRun{}
	serveRuns.shuttingDown = false
	serveRuns.mu.Unlock()
}

// ── Run lifecycle ─────────────────────────────────────────────────────

// promptRequest is the body of POST /api/prompt.
type promptRequest struct {
	Limits                 *serveRunLimits   `json:"limits,omitempty"`
	RecoveryRevision       *uint64           `json:"recovery_revision,omitempty"`
	RecoveryGeneration     string            `json:"recovery_generation,omitempty"`
	Content                string            `json:"content"`
	SessionID              string            `json:"session_id"`
	AuthToken              string            `json:"auth_token"`
	ReferenceTokens        map[string]string `json:"reference_tokens"`
	Model                  string            `json:"model"`
	Thinking               string            `json:"thinking"`
	ApprovalTimeoutSeconds int               `json:"approval_timeout_seconds"`
	Attachments            []wsAttachment    `json:"attachments"`

	// clientIP is the caller's address as handlePromptStart saw it; never
	// decoded from the request body.
	clientIP string
}

// startServeRun launches a headless agent run. It mirrors the WebSocket
// prompt path exactly — same handlePrompt, same persistence, same approval
// gating — only the event sink differs.
func startServeRun(
	resolved config.ResolvedConfig,
	system string,
	store *session.Store,
	resources *resource.Registry,
	req promptRequest,
) (*serveRun, error) {
	if !hasPromptInput(req.Content, req.Attachments) {
		return nil, fmt.Errorf("content required or usable attachments required")
	}
	if len(req.Content) > maxPromptBytes {
		return nil, fmt.Errorf("prompt exceeds maximum size")
	}
	if req.Model != "" && (len(req.Model) > maxModelIDBytes || !modelIDPattern.MatchString(req.Model)) {
		return nil, fmt.Errorf("invalid model ID")
	}
	if _, err := req.Limits.resolve(resolved.Limits); err != nil {
		return nil, err
	}
	if _, _, err := resolveServeThinking(req.Thinking); err != nil {
		return nil, err
	}
	// Resource bound first: refuse before spawning an agent, MCP clients,
	// or a sandbox container. Count-then-register has a benign race — the
	// cap defends a local management surface against runaway scripts, not
	// a concurrent adversary holding the instance token.
	// Shutdown in progress: refuse before building anything. admitServeRun
	// re-checks under the registry lock for runs that get past this point.
	if serveRunsShuttingDown() {
		return nil, errServeShuttingDown
	}
	if activeRunCount() >= maxActiveServeRuns {
		return nil, fmt.Errorf("%w: cap is %d", errTooManyActiveRuns, maxActiveServeRuns)
	}
	select {
	case serveRunSem <- struct{}{}:
	default:
		return nil, fmt.Errorf("%w: cap is %d", errTooManyActiveRuns, maxActiveServeRuns)
	}
	var releaseSlotOnce sync.Once
	releaseSlot := func() {
		releaseSlotOnce.Do(func() {
			select {
			case <-serveRunSem:
			default:
			}
		})
	}
	// Session-token validation, same rule as every other session-scoped
	// endpoint (2026-08 audit: the AuthToken field was accepted but never
	// checked, so a cookie-only caller could resume and mutate any
	// session). A session_id that does not exist is refused. Legacy sessions without a stored token
	// are minted, but the minted token must be presented (strict).
	if req.SessionID != "" && store != nil {
		sess, err := store.Load(req.SessionID)
		switch {
		case err == nil && sess != nil:
			if !validateSessionTokenStrict(store, sess, req.AuthToken) {
				releaseSlot()
				return nil, errInvalidSessionToken
			}
		default:
			// Any unknown, invalid, corrupt, or unreadable session id is
			// refused before any agent/sandbox/MCP is built, through the same
			// throttled path as a bad token (no existence or error oracle).
			releaseSlot()
			return nil, errSessionNotFound
		}
	}

	run := &serveRun{
		ID:              newRunID(),
		Task:            shorten(redact.RedactSecrets(req.Content), 160),
		SessionID:       req.SessionID,
		Model:           resolved.Model,
		Status:          "running",
		StartedAt:       time.Now().UTC(),
		pending:         map[string]*approvalRequest{},
		resourcesActive: true,
	}
	run.cond = sync.NewCond(&run.mu)

	if req.Model != "" {
		resolved.Model = req.Model
		run.Model = req.Model
	}

	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	if req.clientIP != "" {
		ctx = context.WithValue(ctx, serveClientIPKey{}, req.clientIP)
	}

	var deltas wsDeltaCounters
	// One annotator backs BOTH frame paths of the run: the agent's live
	// callbacks (tool_call/tool_result/iteration frames below) and
	// handlePrompt's send — otherwise the recorded tail mixes tagged and
	// untagged frames for REST consumers (adversarial review finding,
	// 2026-09-03).
	var turnTag wsTurnAnnotator
	recordSend := turnTag.wrap(func(m map[string]any) { _ = run.record(m) })
	agent, bgRT, sandboxCleanup, mcpCleanup, guardCleanup, injectionGuard, approver, err := newServeAgent(resolved, system, run.ID, func(v any) error {
		// wsApprover sends its typed approvalRequest struct; everything
		// else arrives as map[string]any.
		if ar, ok := v.(approvalRequest); ok {
			run.recordApprovalRequest(ar)
			return nil
		}
		if m, ok := v.(map[string]any); ok {
			recordSend(m)
			return nil
		}
		return run.record(v)
	}, &deltas, false, func() string {
		run.mu.Lock()
		defer run.mu.Unlock()
		return run.SessionID
	})
	if err != nil {
		cancel()
		releaseSlot()
		return nil, fmt.Errorf("agent: %s", redact.RedactSecrets(err.Error()))
	}
	// Teardown for everything newServeAgent created. Defined before the
	// first post-construction failure path so an early return cannot leak
	// the sandbox container, MCP subprocesses, or the injection guard
	// (agent.Close alone does not destroy the sandbox).
	cleanup := func() {
		defer releaseSlot()
		if approver != nil {
			approver.Close()
		}
		agent.Close() //nolint:errcheck
		if guardCleanup != nil {
			guardCleanup() //nolint:errcheck
		}
		if sandboxCleanup != nil {
			sandboxCleanup() //nolint:errcheck
		}
		if mcpCleanup != nil {
			mcpCleanup()
		}
	}
	if err := applyServeThinking(agent, req.Thinking); err != nil {
		cancel()
		cleanup()
		return nil, err
	}

	// Headless runs may wait longer than the socket default for approvals.
	if req.ApprovalTimeoutSeconds > 0 {
		t := maxRunApprovalWait
		if req.ApprovalTimeoutSeconds < int(maxRunApprovalWait/time.Second) {
			t = time.Duration(req.ApprovalTimeoutSeconds) * time.Second
		}
		approver.SetApprovalTimeout(t)
	}
	run.mu.Lock()
	run.approver = approver
	run.cleanup = cleanup
	run.mu.Unlock()
	// Registration and goroutine tracking are one step under the registry
	// lock: a run that reaches this point after the shutdown sweep is
	// refused and its agent, sandbox and MCP servers are released here.
	if err := admitServeRun(run); err != nil {
		cancel()
		cleanup()
		return nil, err
	}

	msg := wsClientMsg{
		Limits: req.Limits, RecoveryRevision: req.RecoveryRevision, RecoveryGeneration: req.RecoveryGeneration,
		Type:            "prompt",
		Content:         req.Content,
		SessionID:       req.SessionID,
		AuthToken:       req.AuthToken,
		ReferenceTokens: req.ReferenceTokens,
		Model:           req.Model,
		Thinking:        req.Thinking,
		Attachments:     req.Attachments,
	}

	// Approval waits are ctx-blind (see cancelRun): POST /api/cancel on the
	// run's session goes through the prompt-cancel registry and would fire
	// only the context, leaving the loop blocked until the approval ceiling.
	// Compose the approver interrupt into what handlePrompt registers.
	// run.cancel stays plain — cancelRun interrupts the approver itself. The
	// run ends with its context, so Close (repeat-safe) rather than Cancel:
	// later prompts from the unwinding loop must not wait for an answer.
	cancelWithApproval := func() {
		cancel()
		if approver != nil {
			approver.Close()
		}
	}

	go func() {
		defer serveRunsWG.Done() // Add happened in admitServeRun
		// Teardown runs after the panic handler has recorded the failure, so
		// an approval answer arriving in between sees a terminal run.
		defer func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					diagnostics.Emit(events.Event{Type: "panic_recovered", Data: map[string]any{"component": "serve", "operation": "headless_run", "error_class": "panic"}})
					run.finish("failed", "run failed: internal error")
				}
			}()
			run.releaseResources()
		}()
		defer func() {
			if recovered := recover(); recovered != nil {
				diagnostics.Emit(events.Event{Type: "panic_recovered", Data: map[string]any{"component": "serve", "operation": "headless_run", "error_class": "panic"}})
				run.finish("failed", "run failed: internal error")
			}
		}()
		var sessionIn, sessionOut int
		ctx = context.WithValue(ctx, serveRunIDKey{}, run.ID)
		ctx = context.WithValue(ctx, serveApproverKey{}, approver)
		sess := handlePrompt(ctx, recordSend, store, resources, resolved, agent, injectionGuard, nil, msg, &sessionIn, &sessionOut, cancelWithApproval, &deltas, bgRT, &turnTag)
		run.mu.Lock()
		// Failed/cancelled turns send no done frame, but their provider
		// usage still belongs in the final run snapshot.
		run.InputTokens = int64(agent.TotalInputTokens())
		run.OutputTokens = int64(agent.TotalOutputTokens())
		if sess != nil {
			run.SessionID = sess.ID
		}
		errMsg := run.Error
		run.mu.Unlock()
		if ctx.Err() == context.Canceled {
			run.finish("cancelled", "")
		} else if errMsg != "" {
			run.finish("failed", errMsg)
		} else {
			run.finish("completed", "")
		}
	}()

	return run, nil
}

// decodeJSONBody decodes a JSON request body with a 2 MiB cap.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(v)
}

// handlePromptStart implements POST /api/prompt.
func handlePromptStart(st *serveState, store *session.Store, resources *resource.Registry, system string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req promptRequest
		if err := decodeJSONBody(w, r, &req); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		req.clientIP = clientIP(r, sessionScopedProxies)
		run, err := startServeRun(st.resolved, system, store, resources, req)
		if err != nil {
			switch {
			case errors.Is(err, errInvalidSessionToken):
				rejectSessionLookup(w, r, sessionScopedProxies, http.StatusUnauthorized, err.Error())
			case errors.Is(err, errSessionNotFound):
				rejectSessionLookup(w, r, sessionScopedProxies, http.StatusNotFound, err.Error())
			case errors.Is(err, errServeShuttingDown):
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			case errors.Is(err, errTooManyActiveRuns):
				w.Header().Set("Retry-After", "30")
				http.Error(w, err.Error(), http.StatusTooManyRequests)
			default:
				http.Error(w, redact.RedactSecrets(err.Error()), http.StatusBadRequest)
			}
			return
		}
		writeAPIJSON(w, http.StatusAccepted, map[string]any{
			"run_id":     run.ID,
			"session_id": req.SessionID,
			"status":     "running",
		})
	}
}

// handleRunList implements GET /api/runs.
func handleRunList() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		limit := parseIntDefault(r.URL.Query().Get("limit"), 50)
		writeAPIJSON(w, http.StatusOK, map[string]any{"runs": listRunsWire(limit), "active": activeRunCount()})
	}
}

// handleRunByID implements GET/DELETE /api/runs/{id} (DELETE = cancel).
func handleRunByID() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/runs/")
		if id == "" {
			http.Error(w, "missing run id", http.StatusBadRequest)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodDelete:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		run := lookupRun(id)
		if run == nil {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet {
			writeAPIJSON(w, http.StatusOK, run.snapshot(true))
			return
		}
		// DELETE = cancel, but a run that already reached a terminal state
		// must be left untouched and reported under its REAL status: the
		// hardcoded "cancelled" answer lied to clients about completed and
		// failed runs, and cancelRun → finish re-stamped EndedAt on them.
		idle := run.isTerminal()
		if !idle {
			cancelRun(run)
		}
		resp := map[string]any{"run_id": id, "status": run.snapshot(false)["status"]}
		if idle {
			resp["idle"] = true
		}
		writeAPIJSON(w, http.StatusOK, resp)
	}
}

// handleRunApprovalList implements GET /api/runs/{id}/approvals.
func handleRunApprovalList() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/runs/"), "/approvals")
		run := lookupRun(id)
		if run == nil {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		snap := run.snapshot(false)
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"run_id":            id,
			"pending_approvals": snap["pending_approvals"],
		})
	}
}

// handleRunApprovalAnswer implements POST /api/runs/{id}/approvals/{aid}.
// The answer is delivered through wsApprover.HandleResponse — the same path
// the WebSocket reader uses — so trust caching and friction behave
// identically for REST and socket clients.
// restApprovalFrictionEnabled mirrors dangerous.rest_approval_friction,
// set once at serve startup from the resolved config. Opt-in server-side
// friction for the REST approval bridge (typed confirm on approve/trust).
var restApprovalFrictionEnabled bool

func handleRunApprovalAnswer() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/runs/")
		parts := strings.Split(rest, "/")
		if len(parts) != 3 || parts[1] != "approvals" {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		runID, approvalID := parts[0], parts[2]
		run := lookupRun(runID)
		if run == nil {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		var body struct {
			Action  string `json:"action"`
			Confirm string `json:"confirm"`
		}
		if err := decodeJSONBody(w, r, &body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		switch body.Action {
		case "approve", "deny", "trust":
		default:
			http.Error(w, "action must be approve, deny, or trust", http.StatusBadRequest)
			return
		}
		// Opt-in server-side friction (dangerous.rest_approval_friction):
		// approve/trust must repeat the action in a `confirm` field — the
		// typed confirmation the TTY friction provides and the headless
		// bridge otherwise lacks. Deny stays single-field (friction guards
		// accidental approvals, not denials). Default off: auto-approving
		// clients keep the single-field contract.
		if restApprovalFrictionEnabled && body.Action != "deny" && body.Confirm != body.Action {
			http.Error(w, "confirm field must repeat the action (rest_approval_friction is enabled)", http.StatusConflict)
			return
		}
		effective, err := answerRunApproval(run, approvalID, body.Action)
		if err != nil {
			code := http.StatusNotFound
			if errors.Is(err, errRunHasNoApprover) {
				code = http.StatusConflict
			}
			http.Error(w, err.Error(), code)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"run_id": runID, "approval_id": approvalID, "action": effective})
	}
}

var (
	errApprovalGone     = errors.New("approval not found (it may have timed out)")
	errRunHasNoApprover = errors.New("run has no approver")
)

// answerRunApproval delivers the operator's answer to a headless run and
// returns the action that actually applied: the approver coerces "trust" to a
// one-shot approve for classes that never offer trust (and while friction is
// engaged).
func answerRunApproval(run *serveRun, approvalID, action string) (string, error) {
	run.mu.Lock()
	approver := run.approver
	terminal := runStatusTerminal(run.Status)
	effective := action
	if req := run.pending[approvalID]; action == "trust" && req != nil && !req.AllowTrust {
		effective = "approve"
	}
	run.mu.Unlock()
	if approver == nil {
		if terminal {
			// Teardown released the approver: the approval is gone.
			return "", errApprovalGone
		}
		return "", errRunHasNoApprover
	}
	if !approver.HandleResponse(approvalID, action) {
		return "", errApprovalGone
	}
	// Mirror the ack + pending-list update the socket path gets.
	_ = run.record(map[string]any{"type": "approval_ack", "id": approvalID, "action": effective})
	return effective, nil
}

// handleRunCancel implements POST /api/runs/{id}/cancel.
func handleRunCancel() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/runs/"), "/cancel")
		run := lookupRun(id)
		if run == nil {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		idle := run.isTerminal()
		if !idle {
			cancelRun(run)
		}
		resp := map[string]any{"run_id": id, "status": run.snapshot(false)["status"]}
		if idle {
			resp["idle"] = true
		}
		writeAPIJSON(w, http.StatusOK, resp)
	}
}

func cancelRun(run *serveRun) {
	run.mu.Lock()
	cancel := run.cancel
	approver := run.approver
	run.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Approval waits are ctx-blind (wsApprover selects only on response /
	// its own cancel channel / timeout), so cancelling the run context alone
	// leaves the loop blocked in PromptCommand until the approval ceiling
	// (up to maxRunApprovalWait). Interrupt the approver NOW instead of
	// waiting for the deferred cleanup, which only runs after handlePrompt
	// unblocks. Close (not Cancel) so a late prompt from the draining loop
	// fails at once instead of waiting out the approval timeout unseen:
	// a cancelled run never lists or answers another approval.
	if approver != nil {
		approver.Close()
	}
	run.finish("cancelled", "")
}

// serveRunIDKey ties the REST run registry to the agent invocation.
type serveRunIDKey struct{}
