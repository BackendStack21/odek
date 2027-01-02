package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/artifact"
	"github.com/BackendStack21/odek/internal/bgproc"
	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/diagnostics"
	"github.com/BackendStack21/odek/internal/events"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/llmclient"
	"github.com/BackendStack21/odek/internal/loop"
	"github.com/BackendStack21/odek/internal/memory"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/resource"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/skills"
	toolpkg "github.com/BackendStack21/odek/internal/tool"
	golangws "golang.org/x/net/websocket"
)

//go:embed ui
var uiFS embed.FS

// maxWSMessageBytes caps the size of an incoming WebSocket text message.
// This prevents a local client from exhausting server memory by sending a
// multi-gigabyte frame. It covers the largest documented prompt frame — a
// 1 MiB prompt plus 10 MiB of inline attachments — with headroom for JSON
// escaping; the Web UI checks the encoded frame against it before sending.
const maxWSMessageBytes = 16 * 1024 * 1024 // 16 MiB

// maxWSOversizedFrames is how many over-cap messages a connection may send
// before it is closed. Each one is answered with an error frame (the
// oversized payload is discarded without buffering it).
const maxWSOversizedFrames = 3

// maxWSQueuedBytes bounds the bytes of client messages waiting for a busy
// connection's prompt processor (the queue is also bounded in count). One
// full-size message can wait while another runs; beyond that a message is
// refused with a queue-full error frame. Per connection at most this much is
// queued, plus the message being processed and the one being read.
const maxWSQueuedBytes = maxWSMessageBytes

// maxPromptBytes caps the size of the user prompt accepted through the Web UI.
// Combined with the WebSocket frame cap, this prevents a local client from
// bloating the session file or exhausting the LLM context budget.
const maxPromptBytes = 1 * 1024 * 1024 // 1 MiB

// maxModelIDBytes caps the length of a model ID supplied by the Web UI.
const maxModelIDBytes = 128

// compactionDigestPrefix mirrors the unexported digestMsgPrefix in
// internal/loop/loop.go (kept as a literal here to avoid widening the
// loop package's API surface). Rolling-compaction digest system messages
// must survive the per-turn persist filter — dropping them would make a
// resumed serve session lose its compacted history.
const compactionDigestPrefix = "[Compacted earlier context:"

// planMessagePrefix mirrors the unexported planMsgPrefix in
// internal/loop/plan.go. Protected plan system messages must survive the
// per-turn persist filter just like digests — dropping them would make a
// resumed serve session lose its forward-state plan (docs/PLANNING.md).
const planMessagePrefix = "[Current plan:"

// filterPersistSnapshot selects which messages of a per-turn snapshot are
// persisted for a serve session. The session's own leading system message
// (head) is preserved; dynamically-injected system messages (skills,
// memory, episodes, trim warnings) are dropped so persisted snapshots
// don't accumulate internal injections or corrupt future turn-boundary
// calculations; compaction digest and protected plan system messages are
// kept so a resumed session retains its compacted history and its plan.
func filterPersistSnapshot(head, snapshot []session.Message) []session.Message {
	filtered := make([]session.Message, 0, len(snapshot))
	filtered = append(filtered, head...)
	for i, m := range snapshot {
		if i == 0 && len(head) > 0 {
			continue // replaced by the session's original head
		}
		if m.Role == "system" &&
			!strings.HasPrefix(m.Content, compactionDigestPrefix) &&
			!strings.HasPrefix(m.Content, planMessagePrefix) {
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered
}

// providerFailureSummary renders a short, safe failure classification for
// the persisted turn-abort note. The note stays in the session and is read
// back by the model on the next turn, so it never carries what the provider
// said: a failed model call is phrased by llmclient.SummarizeFailure as the
// provider, the HTTP status and the attempts made, and a failed call it
// cannot classify only as having failed. The provider's message reaches the
// live error frame and the run record instead. Any other error is truncated
// to a single line.
func providerFailureSummary(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if desc, ok := llmclient.SummarizeFailure(err); ok {
		return desc
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	msg := strings.TrimSpace(redact.RedactSecrets(err.Error()))
	if i := strings.IndexAny(msg, "\r\n"); i >= 0 {
		msg = msg[:i]
	}
	msg = danger.SanitizeInline(msg)
	if len(msg) > 160 {
		msg = msg[:160]
	}
	return strings.ToValidUTF8(msg, "")
}

// sendTurnFailure sends the error frame for a failed turn. A provider failure
// is phrased for a person (no "iteration N:" prefix, no "[retryable]" tag)
// and marked phrased, so clients show it as sent instead of rewriting it;
// anything else is sent redacted. The error itself still reaches the run
// record, events and logs unchanged.
func sendTurnFailure(send func(map[string]any), err error) {
	diagnostics.Warning("serve", "request_rejected", nil)
	frame := map[string]any{"type": "error", "message": redact.RedactSecrets(err.Error())}
	if desc, ok := llmclient.DescribeFailure(err); ok {
		frame["message"], frame["phrased"] = desc, true
	}
	send(frame)
}

// modelIDPattern restricts model IDs to printable ASCII characters commonly
// used by model providers (alphanumeric, punctuation, and path separators).
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:/@-]+$`)

// maxWSConnections caps the number of concurrent WebSocket clients. Once the
// limit is reached, further upgrade attempts are rejected with HTTP 503. This
// prevents a local attacker from spawning unlimited connections, each of which
// starts an agent with its own sandbox container and memory buffers.
const maxWSConnections = 20

// wsConnSem is the global connection limiter for /ws.
var wsConnSem = make(chan struct{}, maxWSConnections)

// wsUpgradeLimiter provides per-IP rate limiting for WebSocket upgrades, making
// it more expensive to rapidly churn connections and exhaust wsConnSem.
var wsUpgradeLimiter = newRateLimiter(30, time.Minute)

// promptCancels contains every active or queued prompt for a session. The
// session cancel endpoint explicitly cancels all of them; REST run cancellation
// remains scoped to its run ID.
var (
	promptCancelMu  sync.Mutex
	promptCancels   = map[string]map[int64]context.CancelFunc{}
	promptCancelGen int64
)

func registerPromptCancel(sessionID string, cancel context.CancelFunc) (unregister func()) {
	if sessionID == "" || cancel == nil {
		return func() {}
	}
	gen := atomic.AddInt64(&promptCancelGen, 1)
	promptCancelMu.Lock()
	if promptCancels[sessionID] == nil {
		promptCancels[sessionID] = map[int64]context.CancelFunc{}
	}
	promptCancels[sessionID][gen] = cancel
	promptCancelMu.Unlock()
	return func() {
		promptCancelMu.Lock()
		delete(promptCancels[sessionID], gen)
		if len(promptCancels[sessionID]) == 0 {
			delete(promptCancels, sessionID)
		}
		promptCancelMu.Unlock()
	}
}

func cancelPrompt(sessionID string) bool {
	promptCancelMu.Lock()
	var cancels []context.CancelFunc
	for _, cancel := range promptCancels[sessionID] {
		cancels = append(cancels, cancel)
	}
	promptCancelMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
	return len(cancels) != 0
}

// wsConns tracks every active WebSocket connection so serveOnListener can
// close them on shutdown, unblocking handleWS goroutines and allowing their
// defers (sandbox cleanup, agent.Close) to run before the process exits.
var wsConns sync.Map // map[*golangws.Conn]struct{}

// wsHandlers counts live handleWS goroutines; serveOnListener waits on it
// after closing all connections to ensure cleanup completes.
var wsHandlers liveCounter

// liveCounter counts live goroutines and lets a drain wait until none are
// left. Unlike sync.WaitGroup, add may run concurrently with wait: a
// connection accepted while (or after) a drain waits is ordered by the
// mutex, not left to the WaitGroup rule that an add from zero must happen
// before Wait.
type liveCounter struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed when n returns to zero
}

func (c *liveCounter) add() {
	c.mu.Lock()
	if c.n == 0 {
		c.idle = make(chan struct{})
	}
	c.n++
	c.mu.Unlock()
}

func (c *liveCounter) done() {
	c.mu.Lock()
	c.n--
	if c.n == 0 {
		close(c.idle)
	}
	c.mu.Unlock()
}

// wait blocks until no goroutine is counted.
func (c *liveCounter) wait() {
	c.mu.Lock()
	if c.n == 0 {
		c.mu.Unlock()
		return
	}
	idle := c.idle
	c.mu.Unlock()
	<-idle
}

// sessionLookupLimiter provides basic per-IP rate limiting for session detail
// lookups, raising the cost of brute-force enumeration of session IDs.
var sessionLookupLimiter = newRateLimiter(60, time.Minute)

// jobsLookupLimiter is the rejection budget of the polled /api/jobs
// endpoints, kept apart from sessionLookupLimiter: the WebUI polls every few
// seconds per tab, so a deleted or tokenless session in a few tabs would
// otherwise starve session detail and token-bootstrap lookups.
var jobsLookupLimiter = newRateLimiter(60, time.Minute)

// sessionScopedProxies are the trusted proxies used to key the lookup limiter
// for session-scoped endpoints whose handlers are not given the list
// (/api/cancel, jobs, artifacts, subagents). Set once at serve startup.
var sessionScopedProxies []string

// limitedLookupReject returns the status and message for a rejected session
// lookup (unknown id or bad token): the original pair while the caller's
// sessionLookupLimiter budget lasts, 429 once it is spent. Every
// session-scoped endpoint routes its 404/401 through it so none becomes an
// unthrottled enumeration oracle.
func limitedLookupReject(r *http.Request, trustedProxies []string, code int, msg string) (int, string) {
	if !sessionLookupLimiter.allow(clientIP(r, trustedProxies)) {
		return http.StatusTooManyRequests, "rate limit exceeded"
	}
	return code, msg
}

// serveClientIPKey carries the peer address of the WebSocket that issued a
// prompt, so handlePrompt's session/token rejections are charged to the same
// per-IP budget as the HTTP endpoints.
type serveClientIPKey struct{}

// wsLookupRejectMsg returns the message for a WebSocket session-id or token
// rejection: the original text while the peer's sessionLookupLimiter budget
// lasts, "rate limit exceeded" once it is spent. Without this the socket is an
// unthrottled not-found-vs-bad-token oracle next to the throttled HTTP routes.
func wsLookupRejectMsg(conn *golangws.Conn, msg string) string {
	if conn == nil {
		return msg
	}
	req := conn.Request()
	if req == nil {
		return msg
	}
	if !sessionLookupLimiter.allow(clientIP(req, sessionScopedProxies)) {
		return "rate limit exceeded"
	}
	return msg
}

// ctxLookupRejectMsg is wsLookupRejectMsg for code that only holds the prompt
// context; contexts without a client address (REST runs, tests) are unlimited.
func ctxLookupRejectMsg(ctx context.Context, msg string) string {
	ip, _ := ctx.Value(serveClientIPKey{}).(string)
	if ip == "" {
		return msg
	}
	if !sessionLookupLimiter.allow(ip) {
		return "rate limit exceeded"
	}
	return msg
}

// rejectSessionLookup writes a rejected session lookup through the limiter.
func rejectSessionLookup(w http.ResponseWriter, r *http.Request, trustedProxies []string, code int, msg string) {
	c, m := limitedLookupReject(r, trustedProxies, code, msg)
	http.Error(w, m, c)
}

// rateLimiter is a tiny per-key sliding-window rate limiter.
type rateLimiter struct {
	mu      sync.Mutex
	windows map[string][]time.Time
	max     int
	window  time.Duration
	lastGC  time.Time
	gcSize  int // map size right after the last sweep
	gcRuns  int // completed sweeps (test observable)
}

func newRateLimiter(max int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		windows: make(map[string][]time.Time),
		max:     max,
		window:  window,
	}
}

// allow returns true if the key has not exceeded max requests in the sliding
// window. It prunes stale entries on each call and drops idle keys so a
// broadly-bound serve cannot grow the map without bound.
func (rl *rateLimiter) allow(key string) bool {
	if rl == nil || rl.max <= 0 {
		return true
	}
	if key == "" {
		// No identifiable client (e.g. a request with no usable RemoteAddr):
		// do not track a shared "" bucket — its map entry would never be
		// evicted, and unidentified callers would exhaust each other's
		// budget. Skip limiting instead of inserting an empty key.
		return true
	}
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now().UTC()
	cutoff := now.Add(-rl.window)
	// Prune in place: the slice is owned by the map entry.
	times := rl.windows[key]
	n := 0
	for _, t := range times {
		if t.After(cutoff) {
			times[n] = t
			n++
		}
	}
	times = times[:n]
	if len(times) == 0 {
		delete(rl.windows, key)
	}
	if len(times) >= rl.max {
		if len(times) > 0 {
			rl.windows[key] = times
		}
		rl.gcLocked(now)
		return false
	}
	times = append(times, now)
	rl.windows[key] = times
	rl.gcLocked(now)
	return true
}

// gcLocked drops keys whose timestamps all fall outside the window.
// Throttled to once per window, or earlier only when the map has doubled
// since the last sweep (and holds at least 64 keys), so the full rescan is
// amortised O(1) per call even under a flood of distinct keys.
func (rl *rateLimiter) gcLocked(now time.Time) {
	if !rl.lastGC.IsZero() && now.Sub(rl.lastGC) < rl.window &&
		(len(rl.windows) < 64 || len(rl.windows) < 2*rl.gcSize) {
		return
	}
	rl.gcRuns++
	defer func() { rl.gcSize = len(rl.windows) }()
	rl.lastGC = now
	cutoff := now.Add(-rl.window)
	for k, ts := range rl.windows {
		n := 0
		for _, t := range ts {
			if t.After(cutoff) {
				ts[n] = t
				n++
			}
		}
		if n == 0 {
			delete(rl.windows, k)
		} else {
			rl.windows[k] = ts[:n]
		}
	}
}

// reset clears all tracked windows (useful in tests).
func (rl *rateLimiter) reset() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.windows = make(map[string][]time.Time)
}

// ── Serve Command ───────────────────────────────────────────────────────

// serveSandboxPolicy decides whether serve runs sandboxed, using the same
// intent rules as `run` (sandboxIntent): an explicit setting from any
// trusted layer wins, then ODEK_NO_SANDBOX=1, otherwise the default is on
// (forced reports that the default switched it on). An opt-out combined
// with ODEK_REQUIRE_SANDBOX=1 is an error, as for `run`.
func serveSandboxPolicy(resolved config.ResolvedConfig) (sandbox, forced bool, err error) {
	want, _ := sandboxIntent(resolved)
	if !want {
		if os.Getenv("ODEK_REQUIRE_SANDBOX") == "1" {
			// The operator's hard constraint outranks every opt-out.
			return false, false, fmt.Errorf("sandbox required (ODEK_REQUIRE_SANDBOX=1) but sandboxing is disabled by flag/config")
		}
		return false, false, nil
	}
	return true, !resolved.Sandbox, nil
}

func serveCmd(args []string) error {
	addr := "127.0.0.1:8080"
	openBrowser := false

	// Sandbox CLI flags (nil pointers = not set)
	var sandbox *bool
	var sandboxReadonly *bool
	var promptCaching *bool
	var compaction *bool
	var announceBudget *bool
	var planning *bool
	var stream *bool
	var sandboxNetworks []string
	var sandboxComposeProject string
	var sandboxImage, sandboxNetwork, sandboxMemory, sandboxCPUs, sandboxPidsLimit, sandboxUser string
	var toolsEnabled, toolsDisabled, trustedProxies []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			i++
			if i >= len(args) {
				return fmt.Errorf("--addr requires a value")
			}
			addr = args[i]
		case "--open":
			openBrowser = true
		case "--help", "-h":
			printServeHelp()
			return nil
		case "--sandbox":
			sandbox = boolPtr(true)
		case "--no-sandbox":
			// Explicit opt-out from the serve-mode default-on policy.
			sandbox = boolPtr(false)
		case "--sandbox-image":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-image requires a value")
			}
			sandboxImage = args[i]
		case "--sandbox-network":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-network requires a value")
			}
			sandboxNetwork = args[i]
		case "--sandbox-readonly":
			sandboxReadonly = boolPtr(true)
		case "--sandbox-memory":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-memory requires a value")
			}
			sandboxMemory = args[i]
		case "--sandbox-compose":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-compose requires a value")
			}
			sandboxComposeProject = args[i]
		case "--sandbox-networks":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-networks requires a value")
			}
			sandboxNetworks = config.SplitList(args[i])
		case "--sandbox-pids-limit":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-pids-limit requires a value")
			}
			sandboxPidsLimit = args[i]
		case "--sandbox-cpus":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-cpus requires a value")
			}
			sandboxCPUs = args[i]
		case "--sandbox-user":
			i++
			if i >= len(args) {
				return fmt.Errorf("--sandbox-user requires a value")
			}
			sandboxUser = args[i]
		case "--prompt-caching":
			promptCaching = boolPtr(true)
		case "--no-prompt-caching":
			promptCaching = boolPtr(false)
		case "--compaction":
			compaction = boolPtr(true)
		case "--no-compaction":
			compaction = boolPtr(false)
		case "--announce-budget":
			announceBudget = boolPtr(true)
		case "--no-announce-budget":
			announceBudget = boolPtr(false)
		case "--planning":
			planning = boolPtr(true)
		case "--no-planning":
			planning = boolPtr(false)
		case "--stream":
			stream = boolPtr(true)
		case "--no-stream":
			stream = boolPtr(false)
		case "--tool":
			i++
			if i >= len(args) {
				return fmt.Errorf("--tool requires a value")
			}
			toolsEnabled = append(toolsEnabled, args[i])
		case "--no-tool":
			i++
			if i >= len(args) {
				return fmt.Errorf("--no-tool requires a value")
			}
			toolsDisabled = append(toolsDisabled, args[i])
		case "--trusted-proxies":
			i++
			if i >= len(args) {
				return fmt.Errorf("--trusted-proxies requires a value")
			}
			trustedProxies = strings.Split(args[i], ",")
			for j := range trustedProxies {
				trustedProxies[j] = strings.TrimSpace(trustedProxies[j])
			}
		default:
			return fmt.Errorf("unknown flag %q for serve", args[i])
		}
	}

	resolved := config.LoadConfig(config.CLIFlags{
		Sandbox:               sandbox,
		PromptCaching:         promptCaching,
		Compaction:            compaction,
		AnnounceBudget:        announceBudget,
		Planning:              planning,
		Stream:                stream,
		SandboxImage:          sandboxImage,
		SandboxNetwork:        sandboxNetwork,
		SandboxReadonly:       sandboxReadonly,
		SandboxMemory:         sandboxMemory,
		SandboxCPUs:           sandboxCPUs,
		SandboxPidsLimit:      sandboxPidsLimit,
		SandboxNetworks:       sandboxNetworks,
		SandboxComposeProject: sandboxComposeProject,
		SandboxUser:           sandboxUser,
		ToolsEnabled:          toolsEnabled,
		ToolsDisabled:         toolsDisabled,
		TrustedProxies:        trustedProxies,
	})
	// Serve mode default-on for sandbox: the Web UI surface is the
	// largest blast radius (browser-driven tool calls, untrusted-page
	// fetches), and the user opted into a long-running process. The opt-outs
	// are the same as for `run`: --no-sandbox, ODEK_NO_SANDBOX=1, or
	// "sandbox": false in trusted config / ODEK_SANDBOX=false (a project
	// odek.json cannot disable it — the loader drops that). Without one,
	// force on. Unlike `run`, serve never degrades to unsandboxed when
	// Docker is missing: every agent construction hard-fails instead.
	sandboxOn, forced, err := serveSandboxPolicy(resolved)
	if err != nil {
		return err
	}
	if forced {
		fmt.Fprintln(os.Stderr, "odek serve: sandbox enabled by default (run with --no-sandbox to disable)")
	}
	resolved.Sandbox = sandboxOn
	if err := approveProjectSandbox(resolved, os.Stdin, os.Stdout); err != nil {
		return err
	}
	systemMessage := buildSystemPrompt(resolved)

	// Build sandbox config from resolved settings (serve)
	store, err := session.NewStore()
	if err != nil {
		return fmt.Errorf("session store: %w", err)
	}

	cwd, _ := os.Getwd()
	home, _ := os.UserHomeDir()

	resourceReg := resource.NewRegistry(
		resource.NewFileResolver(cwd),
		resource.NewSessionResolver(filepath.Join(home, ".odek", "sessions")),
	)

	// Per-instance CSRF token for browser-driven WebSocket connections. A
	// random token is issued at server start, injected into the served HTML,
	// (never as a cookie, which would reach every port of the host). The /ws
	// handshake requires the token via header or WebSocket subprotocol, so a page served by another localhost port cannot open
	// an agent-controlling WebSocket.
	wsToken, err := newServeToken()
	if err != nil {
		return fmt.Errorf("CSRF token: %w", err)
	}

	memoryDir := expandHome("~/.odek/memory")
	state := &serveState{startedAt: time.Now(), resolved: resolved}

	// ONE background-command manager for the whole serve process: agents
	// are per connection/run, but jobs must outlive them. Nil when the
	// feature is disabled. Sandbox routing is bound per agent.
	bgMgr := newServeBGManager(resolved)
	setServeBGManager(bgMgr)

	mux := newServeMux(serveMuxDeps{
		Store:         store,
		Resources:     resourceReg,
		Resolved:      resolved,
		SystemMessage: systemMessage,
		State:         state,
		WsToken:       wsToken,
		MemoryDir:     memoryDir,
		BGManager:     bgMgr,
	})

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	// Print the WebSocket token to the console only (Jupyter-style). It is
	// never served over plain HTTP, so a network attacker who can only make
	// `GET /` cannot retrieve it. Browser clients get it via the token URL;
	// non-browser clients can supply it as a header or subprotocol.
	// A wildcard bind (0.0.0.0, [::], ":port") is reached through loopback;
	// the Host/Origin checks accept only loopback names, so the printed URL
	// must name one.
	displayAddr := serveDisplayAddr(listener.Addr())
	tokenURL := "http://" + displayAddr + "/?token=" + wsToken
	fmt.Fprintf(os.Stderr, "odek serve ⚡  %s\n", tokenURL)
	fmt.Fprintf(os.Stderr, "  WebSocket: ws://%s/ws\n", displayAddr)
	fmt.Fprintf(os.Stderr, "  WS token:  %s\n", wsToken)
	fmt.Fprintf(os.Stderr, "  Type @ to reference files, drop or attach files inline.\n")

	if !isLoopbackAddr(listener.Addr()) {
		fmt.Fprintf(os.Stderr, "\n⚠️  WARNING: odek serve is bound to a non-loopback address.\n")
		fmt.Fprintf(os.Stderr, "   Anyone who can reach this port can control the agent once they have the token above.\n")
		fmt.Fprintf(os.Stderr, "   Use --addr 127.0.0.1:<port> (or a firewall) to restrict access.\n")
		if note := serveNonLoopbackHostNote(listener.Addr()); note != "" {
			fmt.Fprintf(os.Stderr, "   %s\n", note)
		}
		fmt.Fprintf(os.Stderr, "\n")
	}

	if openBrowser {
		openInBrowser(tokenURL)
	}

	// Start the storage-maintenance janitor (expired sessions, audit records,
	// plans, skill skips, log rotation) for the life of the server. The
	// context is cancelled when serveOnListener returns on shutdown.
	maintCtx, maintCancel := context.WithCancel(context.Background())
	defer maintCancel()
	startStorageMaintenance(maintCtx, resolved)
	workspace, _ := os.Getwd()
	startServeRetention(maintCtx, store, workspace, func() *bgproc.Manager { return bgMgr })

	return serveOnListener(listener, mux)
}

// serveMuxDeps carries everything newServeMux needs. serveCmd builds it
// from resolved config; tests build it directly to exercise the EXACT
// production mounting (same routes, same auth wrappers) — there is no
// second mux definition to drift out of sync.
type serveMuxDeps struct {
	Store         *session.Store
	Resources     *resource.Registry
	Resolved      config.ResolvedConfig
	SystemMessage string
	State         *serveState
	WsToken       string
	MemoryDir     string
	// BGManager is the process-scoped background-command manager shared by
	// all agents of this serve instance (nil = feature disabled). Injected
	// so tests can mount the exact production routes with their own manager.
	BGManager *bgproc.Manager
}

// newServeMux builds the odek serve HTTP mux: static UI + WebSocket + the
// full REST management surface, with the per-instance token, loopback Host,
// and local-origin wrappers applied to every /api route.
func newServeMux(d serveMuxDeps) *http.ServeMux {
	resolved := d.Resolved
	store := d.Store
	resourceReg := d.Resources
	wsToken := d.WsToken
	state := d.State
	memoryDir := d.MemoryDir
	systemMessage := d.SystemMessage
	mux := http.NewServeMux()
	mux.HandleFunc("/", handleStatic(wsToken))
	// serveWSUpgrades closes the handshake-window slot leak: if
	// x/net/websocket fails the upgrade after our Handshake callback (which
	// acquires wsConnSem) returned nil, the Handler — and with it
	// handleWS's release defer — never runs, and the wrapper releases.
	mux.Handle("/ws", serveWSUpgrades(serveWSReal,
		func(cfg *golangws.Config, req *http.Request) error {
			return wsHandshakeWithLimits(cfg, req, wsToken, resolved.TrustedProxies)
		},
		func(conn *golangws.Conn) {
			handleWS(store, resourceReg, resolved, systemMessage, state, conn)
		},
	))
	// All API endpoints require the per-instance CSRF token, a loopback Host,
	// and (for state-changing methods) a local Origin. This blocks DNS-rebinding
	// and cross-site reads of sessions/resources/models.
	apiAuth := func(h http.Handler) http.Handler {
		return requireServeToken(wsToken)(requireLocalHost(requireLocalOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// API responses are dynamic and authenticated — never cacheable.
			// Without this, a browser's heuristic caching can hand a client
			// a stale list right after a mutation (e.g. delete → refresh).
			w.Header().Set("Cache-Control", "no-store")
			h.ServeHTTP(w, r)
		}))))
	}
	workspace, _ := os.Getwd()
	wireServeSessionCleanup(store, func() *bgproc.Manager { return d.BGManager }, workspace)
	mux.Handle("/api/uploads", apiAuth(handleBrowserUpload(store, resolved, workspace)))
	mux.Handle("/api/artifacts", apiAuth(handleBrowserArtifacts(store, &browserArtifacts)))
	mux.Handle("/api/artifacts/", apiAuth(handleBrowserArtifacts(store, &browserArtifacts)))
	mux.Handle("/api/capabilities", apiAuth(http.HandlerFunc(handleCapabilities)))
	mux.Handle("/api/schedules", apiAuth(handleSchedules(expandHome("~/.odek"))))
	mux.Handle("/api/schedules/", apiAuth(handleSchedules(expandHome("~/.odek"))))
	mux.Handle("/api/maintenance", apiAuth(handleMaintenance(expandHome("~/.odek"), resolved)))
	mux.Handle("/api/resources", apiAuth(handleResourceSearch(resourceReg)))
	mux.Handle("/api/sessions", apiAuth(handleSessionListPaged(store)))
	sessionScopedProxies = resolved.TrustedProxies
	mux.Handle("/api/sessions/", apiAuth(handleSessionByID(store, resolved.TrustedProxies, wsToken)))
	mux.Handle("/api/models", apiAuth(handleModelList(resolved.Model, newServeModelLister(resolved), resolved.Provider)))
	mux.Handle("/api/workspace", apiAuth(handleWorkspace(resolved)))
	mux.Handle("/api/schedules/preview", apiAuth(http.HandlerFunc(handleSchedulePreview)))
	mux.Handle("/api/limits", apiAuth(handleLimits(resolved.Model, resolved.Limits)))
	mux.Handle("/api/cancel", apiAuth(handleCancel(store)))
	mux.Handle("/api/health", apiAuth(handleHealth(state)))
	mux.Handle("/api/memory", apiAuth(handleMemoryGet(memoryDir, resolved.Memory)))
	mux.Handle("/api/memory/facts", apiAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			handleMemoryFactsAdd(memoryDir, resolved.Memory, resolved.Guard)(w, r)
		case http.MethodDelete:
			handleMemoryFactsRemove(memoryDir, resolved.Memory)(w, r)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})))
	mux.Handle("/api/memory/episodes/promote", apiAuth(handleMemoryEpisodePromote(memoryDir)))
	mux.Handle("/api/memory/episodes/discard", apiAuth(handleMemoryEpisodeDiscard(memoryDir)))
	mux.Handle("/api/skills", apiAuth(handleSkills(resolved.Skills)))
	mux.Handle("/api/skills/promote", apiAuth(handleSkillPromote()))
	mux.Handle("/api/tools", apiAuth(handleTools(resolved)))
	mux.Handle("/api/config", apiAuth(handleConfigView(resolved)))
	mux.Handle("/api/mcp", apiAuth(handleMCPServers(resolved)))

	// Headless runs — same handlePrompt path as WebSocket prompts, with a
	// REST approval bridge. See serve_runs.go.
	restApprovalFrictionEnabled = resolved.Dangerous.RESTApprovalFrictionEnabled()
	mux.Handle("/api/prompt", apiAuth(handlePromptStart(state, store, resourceReg, systemMessage)))
	mux.Handle("/api/runs", apiAuth(handleRunList()))
	mux.Handle("/api/runs/", apiAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/api/runs/")
		switch {
		case strings.HasSuffix(rest, "/approvals") && r.Method == http.MethodGet:
			handleRunApprovalList()(w, r)
		case strings.Contains(rest, "/approvals/"):
			handleRunApprovalAnswer()(w, r)
		case strings.HasSuffix(rest, "/cancel"):
			handleRunCancel()(w, r)
		default:
			handleRunByID()(w, r)
		}
	})))

	// Background jobs — list/output/stop for the session's background
	// commands (the bg_* tool family). Same apiAuth chain as every /api
	// route; the session scope comes from session_id + X-Session-Token,
	// like /api/cancel. See serve_jobs.go.
	mux.Handle("/api/jobs", apiAuth(handleJobsList(store, d.BGManager)))
	mux.Handle("/api/jobs/", apiAuth(handleJobByID(store, d.BGManager)))

	// Observability + lifecycle.
	mux.Handle("/api/events", apiAuth(handleEvents()))
	mux.Handle("/api/subagents", apiAuth(handleSubagentRegistry(store, wsToken)))
	mux.Handle("/api/usage", apiAuth(handleUsage(resolved)))
	mux.Handle("/api/connections", apiAuth(handleConnections()))
	mux.Handle("/api/connections/", apiAuth(handleConnectionKick()))
	mux.Handle("/api/memory/consolidate", apiAuth(handleMemoryConsolidate(memoryDir, resolved)))
	mux.Handle("/api/shutdown", apiAuth(handleShutdown()))
	return mux
}

// printServeHelp prints the serve command help text.
func printServeHelp() {
	fmt.Println(`Usage: odek serve [flags]

Start the odek web UI server.

Flags:
  --addr 127.0.0.1:8080    Listen address (default 127.0.0.1:8080)
  --open                   Open browser automatically
  --sandbox                Enable Docker sandbox (default on for serve mode)
  --no-sandbox             Disable the default sandbox (requires explicit opt-out)
  --sandbox-image image    Docker image (default: pinned alpine or Dockerfile.odek)
  --sandbox-network net    Docker network mode (default: none)
  --sandbox-readonly       Mount working directory read-only
  --sandbox-memory limit   Container memory limit (e.g. 512m, 2g)
  --sandbox-cpus limit     Container CPU limit (e.g. 0.5, 2, 4)
  --sandbox-pids-limit n   Container process limit (default: 4096)
  --sandbox-networks l     Attach existing Docker networks (comma-separated)
  --sandbox-compose p      Attach the networks of a running Compose project
  --sandbox-user user      Container user (e.g. 1000:1000)
  --prompt-caching         Enable prompt caching (default: on)
  --no-prompt-caching      Disable prompt caching
  --compaction             Enable rolling compaction (default: on)
  --no-compaction          Disable rolling compaction
  --announce-budget        Enable parent budget-awareness hints (default: on)
  --no-announce-budget     Disable parent budget-awareness hints
  --planning               Enable built-in planning tool (default: on)
  --no-planning            Disable built-in planning tool
  --stream                 Stream LLM responses live to the Web UI (default: on)
  --no-stream              Disable streaming (overrides config/env/default)
  --tool name              Enable a tool for the LLM (repeatable)
  --no-tool name           Disable a tool for the LLM (repeatable)
  --trusted-proxies list   Comma-separated IPs/CIDRs whose X-Forwarded-For headers are trusted
  --help, -h               Show this help`)
}

// serveShutdownCh lets POST /api/shutdown trigger the same graceful drain
// as SIGINT/SIGTERM. Closed at most once.
var (
	serveShutdownOnce sync.Once
	serveShutdownCh   = make(chan struct{})
)

// requestServeShutdown starts the graceful shutdown sequence (stop
// accepting, close WebSockets, drain containers).
func requestServeShutdown() {
	serveShutdownOnce.Do(func() { close(serveShutdownCh) })
}

// serveOnListener serves the odek Web UI on a pre-created listener.
// newServeHTTPServer builds the serve HTTP server. Extracted so tests can
// pin the unauthenticated-connection hardening (audit 2026-08): without a
// header deadline, any local (or remote, on a non-loopback --addr) client
// can hold thousands of half-open connections forever — the rate limiter
// and CSRF token only apply after the request line arrives. Body reads
// stay unbounded so long agent runs and uploads are unaffected (only the
// pre-request header phase and idle keep-alives are timed).
func newServeHTTPServer(mux *http.ServeMux) *http.Server {
	return &http.Server{
		Handler:           diagnosticHTTPHandler(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// Extracted for testing — allows E2E tests to pass a listener on a known port.
// Handles SIGINT/SIGTERM for graceful shutdown: stops accepting new connections
// and gives in-flight requests up to 5 seconds to finish.
func serveOnListener(listener net.Listener, mux *http.ServeMux) error {
	srv := newServeHTTPServer(mux)
	openServeRunAdmission()
	diagnostics.Emit(events.Event{Type: "service_started", Data: map[string]any{"component": "serve"}})
	defer diagnostics.Emit(events.Event{Type: "service_stopped", Data: map[string]any{"component": "serve"}})

	// Catch Ctrl-C and SIGTERM.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(quit)

	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
			serveErr <- err
		}
	}()

	var servingError error
	select {
	case servingError = <-serveErr:
		diagnostics.Report("serve", "listener", "", servingError)
		fmt.Fprintf(os.Stderr, "odek serve: listener failed: %v; shutting down...\n", servingError)
	case sig := <-quit:
		fmt.Fprintf(os.Stderr, "\nodek serve: %s received, shutting down...\n", sig)
	case <-serveShutdownCh:
		fmt.Fprintln(os.Stderr, "\nodek serve: shutdown requested via API, shutting down...")
	}

	// Phase 1: stop accepting new connections.
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer httpCancel()
	if err := srv.Shutdown(httpCtx); err != nil {
		diagnostics.Report("serve", "shutdown", "", err)
		fmt.Fprintf(os.Stderr, "odek serve: http shutdown: %v\n", err)
	}

	// Phase 2: close active WebSocket connections so their handleWS goroutines
	// unblock from Receive(), run their defers (agent.Close → docker rm -f),
	// and leave wsHandlers.
	//
	// http.Server.Shutdown does not forcibly close WebSocket connections because
	// they are long-lived and never become "idle". Without this step, the
	// process would exit while sandbox containers are still running.
	wsConns.Range(func(key, _ any) bool {
		forceCloseWS(key.(*golangws.Conn))
		return true
	})

	// Phase 2.25: cancel in-flight headless REST runs. Nothing else ends
	// them: a run blocked on an approval or a long model call would outlive
	// the drain below and exit without its sandbox/MCP cleanup. The sweep
	// also closes admission: a POST /api/prompt still building its agent
	// (the HTTP shutdown above may time out on it) is refused at
	// registration and releases what it acquired.
	if n := cancelActiveServeRuns(); n > 0 {
		fmt.Fprintf(os.Stderr, "odek serve: cancelled %d headless run(s)\n", n)
	}

	// Phase 2.5: kill every background job across all sessions — the
	// process-exit contract (no detach). Done before the drain so the job
	// reapers finish inside the drain window.
	if killedBG := shutdownServeBG(); len(killedBG) > 0 {
		fmt.Fprintf(os.Stderr, "odek serve: killed %d background job(s)\n", len(killedBG))
	}

	// Phase 3: wait for all handleWS goroutines and headless REST-run
	// goroutines to finish (up to 10s). Each handleWS goroutine runs defer
	// agent.Close() which calls docker rm -f; run goroutines do the same
	// via their cleanup func.
	if drainServeWork(10 * time.Second) {
		fmt.Fprintln(os.Stderr, "odek serve: all connections closed cleanly")
	} else {
		fmt.Fprintln(os.Stderr, "odek serve: drain timeout — some containers may still be running")
	}

	retrySandboxCleanup()
	fmt.Fprintln(os.Stderr, "odek serve: stopped")
	return servingError
}

// drainServeWork waits (bounded) for all live WebSocket handler goroutines
// and headless REST-run goroutines to finish. It reports whether the drain
// completed within the timeout. Headless runs are tracked in serveRunsWG —
// without that, a blocking run (approval wait, long agent turn) outlives
// listener shutdown and dies at process exit with its cleanup defers never
// running. Extracted for testing.
func drainServeWork(timeout time.Duration) bool {
	drained := make(chan struct{})
	go func() {
		wsHandlers.wait()
		serveRunsWG.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ── Agent Builder ──────────────────────────────────────────────────────

// wsDeltaCounters tracks streamed-fragment activity for the prompt currently
// executing on a WebSocket connection. The final call's per-kind delivery
// state controls its bulk resend; run counters retain partial-output state
// when a run fails before a final callback. Reset at prompt start.
type wsDeltaCounters struct {
	mu             sync.Mutex
	reasoning      int
	content        int
	finalSeen      bool
	finalReasoning bool
	finalContent   bool

	// cur is the answer text streamed since the last call boundary or
	// superseded draft; last is the text of the final call. They let
	// handlePrompt send a client the part of the stored answer that was
	// appended after streaming (runtime notices). Bounded: past
	// deltaTextLimit the text is dropped and the diff falls back to a
	// replacement.
	cur               []byte
	last              string
	curOver, lastOver bool
}

// deltaTextLimit bounds the streamed answer text kept per call.
const deltaTextLimit = 8 << 20

func (c *wsDeltaCounters) reset() {
	c.mu.Lock()
	c.reasoning, c.content = 0, 0
	c.finalSeen, c.finalReasoning, c.finalContent = false, false, false
	c.cur, c.last, c.curOver, c.lastOver = nil, "", false, false
	c.mu.Unlock()
}

func (c *wsDeltaCounters) addReasoning() {
	c.mu.Lock()
	c.reasoning++
	c.mu.Unlock()
}

// addContentText counts one streamed answer fragment and keeps its text.
func (c *wsDeltaCounters) addContentText(text string) {
	c.mu.Lock()
	c.content++
	if !c.curOver {
		if len(c.cur)+len(text) > deltaTextLimit {
			c.cur, c.curOver = nil, true
		} else {
			c.cur = append(c.cur, text...)
		}
	}
	c.mu.Unlock()
}

// endCall closes the text of the model call that just finished.
func (c *wsDeltaCounters) endCall() {
	c.mu.Lock()
	c.last, c.lastOver = string(c.cur), c.curOver
	c.cur, c.curOver = nil, false
	c.mu.Unlock()
}

// supersede drops the streamed draft the loop is replacing.
func (c *wsDeltaCounters) supersede() {
	c.mu.Lock()
	c.cur, c.curOver = nil, false
	c.mu.Unlock()
}

// finalText returns the answer text the client streamed for the final call;
// ok is false when it was not retained.
func (c *wsDeltaCounters) finalText() (text string, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finalSeen {
		return c.last, !c.lastOver
	}
	return string(c.cur), !c.curOver
}

// finalAnswerRemainder returns what a client that streamed streamed must still
// receive to end the turn showing stored (the persisted final answer). A
// leading verification-failed marker is not delivered as text (clients read
// done.verified). replace is set when stored does not extend the streamed
// text, so the client must drop its copy and take the whole answer.
func finalAnswerRemainder(streamed string, streamedOK bool, stored string) (rest string, replace bool) {
	stored = strings.TrimPrefix(stored, loop.VerifyFailedMarker+"\n\n")
	if !streamedOK {
		return stored, true
	}
	if rest, ok := strings.CutPrefix(stored, streamed); ok {
		return rest, false
	}
	if trimmed := strings.TrimRight(streamed, " \t\r\n"); trimmed != streamed {
		if rest, ok := strings.CutPrefix(stored, trimmed); ok {
			return rest, false
		}
	}
	return stored, true
}

// sendAnswerContent brings a client's view of the turn's answer in line with
// the persisted text. Every exit that leaves a stored answer calls it before
// its terminal frame. streamedContent is the number of content fragments the
// final call delivered live: none means the whole answer goes out as one
// token frame; otherwise only what the client lacks is sent (text the runtime
// appended after streaming), after a supersede when the stored text does not
// extend what was streamed.
func sendAnswerContent(send func(map[string]any), deltas *wsDeltaCounters, stored string, streamedContent int) {
	if stored == "" {
		return
	}
	if streamedContent == 0 {
		send(map[string]any{"type": "token", "content": stored})
		return
	}
	if deltas == nil {
		return
	}
	streamed, ok := deltas.finalText()
	rest, replace := finalAnswerRemainder(streamed, ok, stored)
	if replace {
		send(map[string]any{"type": "answer_superseded", "reason": "reconciled"})
	}
	if rest != "" {
		send(map[string]any{"type": "token", "content": rest})
	}
}

// turnFinalAnswer returns the turn's last tool-less, non-superseded assistant
// text from msgs.
func turnFinalAnswer(msgs []session.Message, turnID string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "assistant" && m.TurnID == turnID && len(m.ToolCalls) == 0 && !m.Superseded && m.Content != "" {
			return m.Content
		}
	}
	return ""
}

// finalSnapshot uses the final call's delivery state, so deltas from a
// prior tool iteration cannot suppress a buffered final answer.
func (c *wsDeltaCounters) finalSnapshot() (reasoning, content int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.finalSeen {
		return c.reasoning, c.content // interrupted run: retain partial-output suppression
	}
	if c.finalReasoning {
		reasoning = 1
	}
	if c.finalContent {
		content = 1
	}
	return
}

func (c *wsDeltaCounters) markFinal(info loop.IterationInfo) {
	c.mu.Lock()
	c.finalSeen = true
	c.finalReasoning, c.finalContent = info.StreamedReasoning, info.StreamedContent
	c.mu.Unlock()
}

// serveIterationProgress delivers buffered reasoning and assistant notes
// before tools start. Streamed bodies have already arrived in timeline order.
func serveIterationProgress(sendFn func(any) error, info loop.IterationInfo) {
	if !info.IsPreTool {
		return
	}
	if info.ReasoningContent != "" && !info.StreamedReasoning {
		sendFn(map[string]any{"type": "thinking", "content": info.ReasoningContent})
	}
	if info.Content != "" && !info.StreamedContent {
		sendFn(map[string]any{"type": "token", "content": info.Content})
	}
}

func newServeAgent(resolved config.ResolvedConfig, system string, runKey string, sendFn func(v any) error, deltas *wsDeltaCounters, principalClarify bool, subagentOwner func() string) (*odek.Agent, *bgRuntime, func() error, func(), func() error, guard.Guard, *wsApprover, error) {
	sm := newSkillManagerFromResolved(resolved)

	// Create WebSocket approver for dangerous operations approval
	approver := newWSApprover(sendFn)
	resolved.Dangerous.Approver = approver

	// Background commands: bind this agent to the process-scoped manager
	// (nil when the feature is disabled — the bg_* tools then stay absent
	// from the registry). The runtime's session is bound per prompt by
	// handlePrompt, once the stable store session id is known.
	bgRT := newServeBGRuntime(serveBG.Load(), backgroundSettingsFrom(resolved).Notify)
	tools := builtinTools(resolved.Dangerous, sm, approver, resolved.MaxConcurrency, resolved.APIKey, toolConfigFromResolved(resolved), nil, bgRT)

	// Every resource acquired below is released by fail when a later
	// construction step errors: the callers only receive nil cleanups on
	// error, so anything left running here would leak (MCP subprocesses,
	// the sandbox container, the guard sidecar connection).
	var (
		mcpCleanup     func()
		sandboxCleanup func() error
		guardCleanup   func() error
	)
	fail := func(err error) (*odek.Agent, *bgRuntime, func() error, func(), func() error, guard.Guard, *wsApprover, error) {
		if guardCleanup != nil {
			_ = guardCleanup()
		}
		if sandboxCleanup != nil {
			_ = sandboxCleanup()
		}
		if mcpCleanup != nil {
			mcpCleanup()
		}
		return nil, nil, nil, nil, nil, nil, approver, err
	}

	// MCP server tools
	if len(resolved.MCPServers) > 0 {
		cl, err := loadMCPTools(resolved, &tools)
		if err != nil {
			return fail(fmt.Errorf("mcp: %w", err))
		}
		mcpCleanup = cl
	}

	// Apply tool filtering based on configuration (after MCP tools are loaded
	// so disabled/enabled lists can reference MCP tool names too).
	tools = filterBuiltinTools(tools, resolved.Tools, nil)
	if principalClarify {
		tools = append(tools, toolpkg.NewClarifyTool(approver.PromptClarify))
	}

	// Find the delegateTasksTool to wire up sub-agent log streaming
	var subagentTool *delegateTasksTool
	for _, t := range tools {
		if dt, ok := t.(*delegateTasksTool); ok {
			subagentTool = dt
			break
		}
	}
	if subagentTool != nil {
		subagentTool.OnSubagentLog = newSubagentTelemetryRelayOwned(sendFn, runKey, subagentOwner)
		subagentTool.OnSubagentDone = newSubagentDoneRelayOwned(sendFn, runKey, subagentOwner)
	}
	var cardNote string
	if resolved.Sandbox {
		cfg := sandboxConfigFromResolved(resolved)
		var sbContainerName string
		var sandboxErr error
		sbContainerName, sandboxCleanup, sandboxErr = setupSandbox(tools, cfg)
		if sandboxErr != nil {
			sandboxCleanup = nil
			return fail(&sandboxSetupError{sandboxErr})
		}
		system = withSandboxEnvironment(system, sbContainerName)
		cardNote = sandboxCardNoteFor(sbContainerName)
		if bgRT != nil {
			bgRT.SetContainer(sbContainerName)
			bgRT.serveSandbox = &serveSandboxLease{container: sbContainerName, cleanup: sandboxCleanup}
			sandboxCleanup = bgRT.serveSandbox.close
		}
	} else {
		warnSandboxDisabled()
	}

	// Runtime context. In sandbox mode it omits the host's hostname/CWD —
	// those values belong to the host machine, not the container the agent
	// actually runs commands in. The agent can discover its own environment
	// by running `hostname` or `pwd` inside the sandbox.
	runtimeCtx := surfaceRuntimeContext(resolved.Sandbox)

	// Build the shared prompt-injection guard for this connection.
	injectionGuard, err := guard.New(&resolved.Guard)
	if err != nil {
		return fail(fmt.Errorf("guard: %w", err))
	}
	guardCleanup = func() error {
		if injectionGuard != nil {
			return injectionGuard.Close()
		}
		return nil
	}
	if injectionGuard != nil {
		SetToolOutputGuard(injectionGuard, resolved.Guard)
	}

	// built is bound once odek.New returns; the answer-event handler only
	// fires during runs, which start after that.
	var built *odek.Agent
	serveCfg := odek.Config{
		Model:            resolved.Model,
		BaseURL:          resolved.BaseURL,
		APIKey:           resolved.APIKey,
		MaxIterations:    resolved.MaxIter,
		MaxToolParallel:  resolved.MaxToolParallel,
		SystemMessage:    system,
		ApprovalCardNote: cardNote,
		UntrustedWrapper: wrapEngineContext,
		RuntimeContext:   runtimeCtx,
		NoProjectFile:    resolved.NoAgents,
		Thinking:         resolved.Thinking,
		InteractionMode:  resolved.InteractionMode,
		// Prompt caching follows the CLI default-on (docs/CACHING.md).
		// Disable with --no-prompt-caching / ODEK_PROMPT_CACHING=false /
		// config "prompt_caching": false. Library odek.New stays opt-in.
		PromptCaching:  resolved.PromptCaching,
		Compaction:     resolved.Compaction,
		Verify:         verifyEngineCfg(resolved),
		VerifyModel:    resolved.Verify.Model,
		AnnounceBudget: &resolved.AnnounceBudget,
		// Live streaming: forward SSE fragments to the browser as
		// thinking_delta / token_delta events (docs/STREAMING.md). Default
		// on; disable with --no-stream / ODEK_STREAM=false / config "stream": false.
		Stream:       resolved.Stream,
		DeltaHandler: serveDeltaHandler(sendFn, deltas),
		Tools:        tools,
		ToolFilter:   odek.ToolFilterConfig{Enabled: resolved.Tools.Enabled, Disabled: resolved.Tools.Disabled},
		// SandboxCleanup is intentionally NOT passed here. In serve mode,
		// cleanup is the caller's responsibility (handleWS defers it).
		// Passing it here would cause agent.Close() to call docker rm -f,
		// and the explicit defer sandboxCleanup() in handleWS to call it
		// again — a harmless but confusing double-call.
		Renderer:        nil, // silent — we stream via WebSocket
		Skills:          &resolved.Skills,
		SkillManager:    sm,
		MemoryConfig:    resolved.Memory,
		MemoryDir:       expandHome("~/.odek/memory"),
		Approver:        approver,
		DangerousConfig: &resolved.Dangerous,
		Guard:           injectionGuard,
		GuardConfig:     resolved.Guard,
		// Runtime event stream (odek.event/v1) — feeds /api/events. The
		// emitter is panic-isolated upstream; args are hashed + redacted
		// before they reach this handler, so the ring holds no raw data.
		EventHandler: func(ev events.Event) {
			recordPlanUsage(ev)
			serveEvents.add(ev)
			if ev.Type == events.TypeIterationCompleted || ev.Type == events.TypeBudgetExceeded {
				frame := map[string]any{"type": "runtime_event", "event": ev}
				if ev.TurnID != "" {
					frame["turn_id"] = ev.TurnID
				}
				sendFn(frame)
			}
		},
		// Final-answer lifecycle, delivered synchronously so it stays in
		// order with token_delta frames and lands before done (the event
		// stream above is asynchronous).
		AnswerEventHandler: serveAnswerEventHandler(sendFn, func() string {
			if built == nil {
				return ""
			}
			return built.RunID()
		}, deltas),
		ToolDetailHandler: func(event loop.ToolDetailEvent) {
			sendFn(map[string]any{"type": event.Type, "name": event.Name, "data": event.Data, "call_id": event.CallID, "outcome": event.Outcome})
		},
		SkillEventHandler: func(event skills.SkillEvent) {
			sendFn(map[string]any{
				"type":       "skill_event",
				"event":      event.Type,
				"skill_name": event.SkillName,
				"skills":     event.Skills,
				"heuristic":  event.Heuristic,
			})
		},
		MemoryEventHandler: func(event memory.MemoryEvent) {
			sendFn(map[string]any{
				"type":       "memory_event",
				"event":      event.Type,
				"target":     event.Target,
				"session_id": event.SessionID,
				"content":    event.Content,
				"count":      event.Count,
				"new_count":  event.NewCount,
				"untrusted":  event.Untrusted,
			})
		},
		AgentSignalHandler: func(event loop.SignalEvent) {
			sendFn(map[string]any{
				"type":   "agent_signal",
				"event":  event.Type,
				"detail": event.Detail,
				"tool":   event.Tool,
				"count":  event.Count,
			})
		},
		// Deliver pre-tool reasoning and assistant notes before tool events,
		// suppressing only bodies already streamed by this iteration.
		IterationCallback: func(info loop.IterationInfo) {
			serveIterationProgress(sendFn, info)
			if deltas != nil {
				deltas.endCall()
				if info.HasFinalAnswer {
					deltas.markFinal(info)
				}
			}
			// Live usage: parent window for the ctx gauge, plus this-call
			// speed fields. Providers that omit usage still emit a frame
			// when the think step was timed so clients can render tok/s;
			// windowTokens is omitted (not zeroed) so the gauge holds.
			if frame, ok := usageFrame(info); ok {
				sendFn(frame)
			}
		},
	}
	applyResolvedProvider(&serveCfg, resolved)
	serveCfg.RuntimeLogSurface = surfaceLogName()
	agent, err := odek.New(serveCfg)
	built = agent
	if err != nil {
		// Container, MCP servers and guard were started but agent
		// construction failed — release them so nothing outlives this call.
		return fail(err)
	}

	// Background-job completion notices are drained at iteration start
	// (unless background.notify == "off", which leaves the provider nil).
	if bgRT != nil && bgRT.provider != nil {
		agent.SetBackgroundNoticeProvider(bgRT.provider)
	}

	return agent, bgRT, sandboxCleanup, mcpCleanup, guardCleanup, injectionGuard, approver, nil
}

// serveAnswerEventHandler forwards final-answer lifecycle events to a
// WebSocket connection as frames (see answerEventFrame).
func serveAnswerEventHandler(sendFn func(v any) error, runID func() string, deltas *wsDeltaCounters) func(loop.AnswerEvent) {
	return func(event loop.AnswerEvent) {
		if deltas != nil && event.Type == "answer_superseded" && event.Streamed {
			deltas.supersede()
		}
		if frame, ok := answerEventFrame(event, runID()); ok {
			sendFn(frame)
		}
	}
}

// answerEventFrame renders a final-answer lifecycle event as a WebSocket
// frame. answer_superseded goes out only for a draft that was streamed live
// (a buffered draft never reached the client, and the post-run bulk send
// skips it). Verification events become runtime_event frames shaped like
// odek.event/v1; verifier prose is never part of an AnswerEvent.
func answerEventFrame(ev loop.AnswerEvent, runID string) (map[string]any, bool) {
	switch ev.Type {
	case "answer_superseded":
		if !ev.Streamed {
			return nil, false
		}
		return map[string]any{"type": "answer_superseded", "reason": ev.Reason, "cycle": ev.Cycle}, true
	case events.TypeVerificationStarted, events.TypeVerificationCompleted:
		out := events.Event{Schema: events.Schema, Type: ev.Type, RunID: runID, Timestamp: time.Now().UTC()}
		if ev.Type == events.TypeVerificationCompleted {
			out.Data = map[string]any{"verdict": ev.Verdict, "cycles_used": ev.CyclesUsed}
			if ev.SkippedReason != "" {
				out.Data["skipped_reason"] = ev.SkippedReason
			}
		}
		return map[string]any{"type": "runtime_event", "event": out}, true
	}
	return nil, false
}

// serveDeltaHandler builds the loop DeltaHandler for a serve connection:
// usageFrame builds a protocol-v2 usage event from an iteration callback.
// The frame is emitted when the parent window is known or the think step
// was timed / produced completion tokens — so providers that omit usage
// (Ollama, vLLM) still ship live tok/s. windowTokens is omitted when 0
// so clients that treat absence as "hold" do not zero the ctx gauge.
func usageFrame(info loop.IterationInfo) (map[string]any, bool) {
	if info.WindowTokens <= 0 && info.CallDurationMs <= 0 && info.CallOutputTokens <= 0 {
		return nil, false
	}
	frame := map[string]any{
		"type":         "usage",
		"outputTokens": info.OutputTokens,
	}
	if info.InputTokens > 0 {
		frame["inputTokens"] = info.InputTokens
	}
	if info.WindowTokens > 0 {
		frame["windowTokens"] = info.WindowTokens
	}
	if info.MaxContextTokens > 0 {
		frame["maxContextTokens"] = info.MaxContextTokens
	}
	info.CallMetricsSnapshot().AppendWSFrame(frame)
	return frame, true
}

// serveDeltaHandler builds the loop DeltaHandler for a serve connection:
// reasoning fragments go out as thinking_delta, answer fragments as
// token_delta. Counted in deltas so handlePrompt can suppress the post-run
// bulk re-send. Tool-argument fragments are already suppressed by the engine.
func serveDeltaHandler(sendFn func(v any) error, deltas *wsDeltaCounters) func(llmclient.Delta) error {
	if deltas == nil {
		return nil
	}
	return func(d llmclient.Delta) error {
		switch d.Kind {
		case llmclient.DeltaReasoning:
			deltas.addReasoning()
			sendFn(map[string]any{"type": "thinking_delta", "content": d.Text})
		case llmclient.DeltaContent:
			deltas.addContentText(d.Text)
			sendFn(map[string]any{"type": "token_delta", "content": d.Text})
		}
		return nil
	}
}

// learnSignalFrame renders one provider learn event as the agent_signal
// frame sent to WebSocket clients.
func learnSignalFrame(ev llmclient.LearnEvent) map[string]any {
	return map[string]any{
		"type":     "agent_signal",
		"event":    "provider_learn_fallback",
		"detail":   llmclient.LearnDetail(ev),
		"kind":     string(ev.Kind),
		"provider": ev.Provider,
	}
}

// serveStateStartedAt returns the tracked start time, or the process start
// as a fallback when no serveState was wired (tests pass nil).
func serveStateStartedAt(st *serveState) time.Time {
	if st == nil {
		return processStart
	}
	return st.startedAt
}

// processStart is stamped at init for uptime reporting when no serveState
// is available.
var processStart = time.Now()

// wsServerSnapshot is the immutable per-connection slice of the resolved
// configuration used by the socket-reader goroutine. The processor loop may
// mutate resolved.Model on a per-prompt model switch while the reader
// answers ping heartbeats; reading the live struct from both goroutines is
// a data race. The snapshot is taken once, before the reader starts, and is
// never written afterwards.
type wsServerSnapshot struct {
	model   string
	sandbox bool
	stream  bool
}

// snapshotServerConfig copies the reader-visible config fields out of the
// mutable resolved config.
func snapshotServerConfig(resolved config.ResolvedConfig) wsServerSnapshot {
	return wsServerSnapshot{
		model:   resolved.Model,
		sandbox: resolved.Sandbox,
		stream:  resolved.Stream,
	}
}

// wsServerInfoEvent is the compact server snapshot carried by server_info
// (sent on connect) and pong (heartbeat replies). It is built from the
// immutable wsServerSnapshot, never from the live resolved config.
func wsServerInfoEvent(startedAt time.Time, snap wsServerSnapshot) map[string]any {
	return map[string]any{
		"capabilities":   workspaceCapabilities(),
		"version":        version,
		"model":          snap.model,
		"sandbox":        snap.sandbox,
		"stream":         snap.stream,
		"uptime_seconds": int64(time.Since(startedAt).Seconds()),
		"ws_connections": atomic.LoadInt64(&serveWSConnections),
	}
}

// ── WebSocket Types ────────────────────────────────────────────────────

type wsAttachment struct {
	UploadID string `json:"upload_id,omitempty"`
	Name     string `json:"name"`
	Content  string `json:"content"`
}

// An attachment contributes input only when handlePrompt can consume its
// upload ID or its named text content. Empty placeholders are not a task.
func hasPromptInput(content string, attachments []wsAttachment) bool {
	if strings.TrimSpace(content) != "" {
		return true
	}
	for _, att := range attachments {
		if att.UploadID != "" || (att.Name != "" && att.Content != "") {
			return true
		}
	}
	return false
}

type wsClientMsg struct {
	Type               string            `json:"type"`
	Content            string            `json:"content"`
	SessionID          string            `json:"session_id"`
	AuthToken          string            `json:"auth_token,omitempty"`
	ReferenceTokens    map[string]string `json:"reference_tokens,omitempty"`
	Model              string            `json:"model,omitempty"`
	Thinking           string            `json:"thinking,omitempty"` // disabled|low|medium|high; omit/"" = inherit
	Attachments        []wsAttachment    `json:"attachments,omitempty"`
	Limits             *serveRunLimits   `json:"limits,omitempty"`
	RecoveryRevision   *uint64           `json:"recovery_revision,omitempty"`
	RecoveryGeneration string            `json:"recovery_generation,omitempty"`
	TaskID             string            `json:"task_id,omitempty"` // subagent_cancel target
	// SystemInitiated marks server-initiated turns (wake-on-complete).
	// handlePrompt trusts it ONLY on Type=="bg_wake" items — the prompt
	// path sanitizes both fields below, so a client cannot forge system
	// provenance by sending the flag on a normal prompt.
	SystemInitiated bool `json:"system_initiated,omitempty"`
	// WakeToken authenticates bg_wake items: a per-connection random
	// secret the socket reader never forwards and the client never sees.
	WakeToken string `json:"wake_token,omitempty"`
}

// ── Turn identity (turn_started wire frame) ───────────────────────────

// newTurnID returns a fresh turn identifier ("t_" + 128-bit random hex).
// Clients upsert streaming-card state by this id, so a collision would
// merge two distinct turns; entropy failure panics like newWakeToken —
// an empty id would silently break card reconciliation.
func newTurnID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("odek: crypto/rand unavailable for turn id: " + err.Error())
	}
	return "t_" + hex.EncodeToString(b)
}

// turnTaggedFrames lists the frame types that carry turn_id while a turn
// is active (R3). Lifecycle and sub-agent frames stay untouched so old
// clients see byte-identical shapes for them.
var turnTaggedFrames = map[string]bool{
	"thinking":          true,
	"token":             true,
	"tool_call":         true,
	"tool_result":       true,
	"runtime_event":     true,
	"answer_superseded": true,
	"artifact":          true,
	"done":              true,
	"error":             true,
}

// wsTurnAnnotator tags outbound frames with the active turn id (R3) so a
// client that attached mid-turn can attribute strays after a reconnect.
// One per connection: begin/end bracket each turn on the processor
// goroutine; wrap is shared with every emitter, including the agent's
// live tool-event and delta callbacks. Frames sent outside a turn and
// frame types outside turnTaggedFrames pass through unmodified.
type wsTurnAnnotator struct {
	mu     sync.Mutex
	turnID string
}

func (a *wsTurnAnnotator) begin(id string) {
	a.mu.Lock()
	a.turnID = id
	a.mu.Unlock()
}

func (a *wsTurnAnnotator) end() {
	a.mu.Lock()
	a.turnID = ""
	a.mu.Unlock()
}

func (a *wsTurnAnnotator) annotate(m map[string]any) {
	if existing, ok := m["turn_id"].(string); ok && existing != "" {
		return
	}
	a.mu.Lock()
	id := a.turnID
	a.mu.Unlock()
	if typ, ok := m["type"].(string); ok && id != "" && turnTaggedFrames[typ] {
		m["turn_id"] = id
	}
}

func (a *wsTurnAnnotator) wrap(send func(map[string]any)) func(map[string]any) {
	return func(m map[string]any) {
		a.annotate(m)
		send(m)
	}
}

// ── WebSocket Handler ──────────────────────────────────────────────────

func handleWS(store *session.Store, resources *resource.Registry, resolved config.ResolvedConfig, system string, state *serveState, conn *golangws.Conn) {
	// Release the connection slot acquired by wsHandshakeWithLimits. Wrapped in
	// sync.Once so normal disconnect can release the slot before end-of-session
	// memory extraction, while defers still cover panics and early exits.
	var releaseSlotOnce sync.Once
	releaseWSSlot := func() {
		releaseSlotOnce.Do(func() {
			select {
			case <-wsConnSem:
			default:
			}
		})
	}
	defer releaseWSSlot()
	// Track the live connection for /api/health and pong info payloads.
	atomic.AddInt64(&serveWSConnections, 1)
	defer atomic.AddInt64(&serveWSConnections, -1)

	// Register for graceful-shutdown tracking before anything else.
	// serveOnListener closes all tracked connections on SIGINT/SIGTERM,
	// which unblocks the Receive loop below and lets defers run.
	wsHandlers.add()
	wsConns.Store(conn, struct{}{})
	defer func() {
		wsConns.Delete(conn)
		wsHandlers.done()
	}()
	defer conn.Close()
	defer releaseConnWriter(conn) // drop the per-connection write state

	// Connection registry for /api/connections — live management state
	// (session, busy, prompts). Unregistered on every exit path.
	// The HTTP peer address (e.g. "127.0.0.1:54321"). Preferred over
	// Conn.RemoteAddr(), whose Addr.String() panics when the handshake
	// config carries no Origin URL (in-process test handlers).
	remote := ""
	if req := conn.Request(); req != nil {
		remote = req.RemoteAddr
	}
	connInfo := &wsConnInfo{
		ID:          newWSConnID(),
		Model:       resolved.Model,
		RemoteAddr:  remote,
		ConnectedAt: time.Now().UTC(),
		conn:        conn,
	}
	wsConnRegister(connInfo)
	defer wsConnUnregister(connInfo.ID)

	// Cap incoming message size to prevent a local client from exhausting
	// server memory with a single huge frame.
	conn.MaxPayloadBytes = maxWSMessageBytes

	// Per-connection streamed-fragment counters (see wsDeltaCounters).
	var deltas wsDeltaCounters

	// Create ONE agent per WebSocket connection — provides buffer
	// continuity across turns within the same session.
	// turnTag tags streamed frames with the active turn id (R3); the same
	// annotated sender backs the agent's live callbacks (newServeAgent)
	// and the processor-loop wsSend below, so every frame of a turn is
	// attributed to it.
	turnTag := &wsTurnAnnotator{}
	wsSend := turnTag.wrap(func(m map[string]any) {
		if m["type"] == "session" {
			if sid, _ := m["session_id"].(string); sid != "" {
				// New conversations acquire an ID inside handlePrompt.
				// Bind it before tools can finish and dispatch a wake.
				connInfo.setLive(sid, true)
			}
		}
		writeWSJSON(conn, m)
	})
	agent, bgRT, sandboxCleanup, mcpCleanup, guardCleanup, injectionGuard, approver, err := newServeAgent(resolved, system, connInfo.ID, func(v any) error {
		if m, ok := v.(map[string]any); ok {
			if m["type"] == "session" {
				if sid, _ := m["session_id"].(string); sid != "" {
					connInfo.setLive(sid, true)
				}
			}
			turnTag.annotate(m)
			return writeWSJSONErr(conn, m)
		}
		return writeWSJSONErr(conn, v)
	}, &deltas, true, connInfo.currentSessionID)
	if err != nil {
		writeWSError(conn, fmt.Sprintf("agent: %s", redact.RedactSecrets(err.Error())))
		return
	}

	// Provider learn-once fallbacks (SDK v0.7.0) surface as agent_signal
	// frames on this connection. Without this, a provider silently
	// downgrading to buffered mode (no live reasoning/tokens) is
	// indistinguishable from one that never streamed. Registered after the
	// agent exists (construction makes no LLM calls, so nothing can fire
	// earlier) and unregistered when the connection handler exits; dispatch
	// is synchronous on the request goroutine and wsSend only serializes a
	// small map.
	unregisterLearnSink := llmclient.RegisterLearnSink(func(ev llmclient.LearnEvent) {
		wsSend(learnSignalFrame(ev))
	})
	defer unregisterLearnSink()

	// Immutable snapshot for the socket-reader goroutine: the pong
	// heartbeat below runs on the reader while the processor loop may write
	// resolved.Model (per-prompt model switch) — reading the live struct
	// from both goroutines is a data race.
	snap := snapshotServerConfig(resolved)

	// Server hello: let the client learn version/model/sandbox/stream state
	// without sending a prompt first.
	if state != nil {
		info := wsServerInfoEvent(state.startedAt, snap)
		info["type"] = "server_info"
		writeWSJSON(conn, info)
	}

	// Server-initiated keepalive so reverse proxies / NATs with 30–60s idle
	// timeouts do not drop the socket while a thinking model is silent.
	// Client pings (20s) cover the odek UI and bodek; this covers every
	// other WebSocket client and half-open links (a timed-out write tears
	// the conn down). Interval 0 disables the ticker (tests).
	keepStop := make(chan struct{})
	defer close(keepStop)
	startWSKeepalive(conn, keepStop)
	defer agent.Close()
	if guardCleanup != nil {
		defer guardCleanup()
	}
	if approver != nil {
		defer approver.Close() // release any pending approval on disconnect; nobody can answer a later one
	}
	// sandboxCleanup is the primary cleanup path for the Docker container.
	// newServeAgent does NOT pass SandboxCleanup to odek.New (to avoid a
	// double docker rm -f), so agent.Close() does not destroy the container —
	// this cleanup is the sole owner. Wrap sandbox and MCP teardown in
	// sync.Once so normal disconnect releases containers and child processes
	// before synchronous end-of-session memory extraction runs.
	var cleanupExtOnce sync.Once
	cleanupExternalResources := func() {
		cleanupExtOnce.Do(func() {
			if mcpCleanup != nil {
				mcpCleanup()
			}
			if sandboxCleanup != nil {
				sandboxCleanup()
			}
		})
	}
	defer cleanupExternalResources()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	// Connection-scoped context, cancelled the moment the socket reader exits
	// (disconnect or shutdown). Prompts run under this context, so a prompt
	// in flight when the client disconnects is aborted promptly, and any
	// prompts already buffered in promptCh run against a cancelled context
	// instead of making real LLM calls whose output streams to a dead socket.
	connCtx, connCancel := context.WithCancel(ctx)
	defer connCancel()
	if req := conn.Request(); req != nil {
		connCtx = context.WithValue(connCtx, serveClientIPKey{}, clientIP(req, sessionScopedProxies))
	}

	// Dedicated socket reader.
	//
	// The agent loop (handlePrompt → RunWithMessages) runs synchronously in the
	// processor loop below and BLOCKS whenever a tool needs approval — the
	// wsApprover waits for the browser's approval_response. If the same
	// goroutine both ran the agent and read the socket, it could never read
	// that response: every approval would dead-block until the 60s timeout and
	// be denied, making the Web UI's safety prompt unusable.
	//
	// So a separate goroutine owns the socket. It handles approval responses
	// INLINE (delivering them to the blocked PromptCommand via HandleResponse)
	// and forwards every other message to promptCh for serial processing. The
	// forward is non-blocking: the reader must never stall, or a full queue
	// would re-introduce the deadlock by stopping approval delivery. A buffered
	// queue absorbs the request/reply UI's normal pacing; an overflow only
	// happens under a client flooding prompts, which is reported and dropped.
	promptCh := make(chan []byte, 8)
	// Wake-on-complete delivery slot: the dispatcher posts bg_wake items
	// here from timer goroutines; the slot's lock guarantees no post lands
	// after the channel close below (see cmd/odek/bg_wake.go). The
	// secret wake token makes wire-injected bg_wake items invalid. Both
	// fields are installed under the connection lock — the dispatcher
	// reads them concurrently (bindWakeSlot/wakeTarget pair).
	wakeToken := newWakeToken()
	// queuedBytes sums the messages in promptCh: added before each enqueue
	// (reader and wake slot), released when the processor dequeues one.
	var queuedBytes atomic.Int64
	wakeSlot := newConnWakeSlot(promptCh, wakeToken)
	wakeSlot.queued = &queuedBytes
	connInfo.bindWakeSlot(wakeSlot, wakeToken)
	go func() {
		defer func() {
			// slot.close() closes promptCh under the slot's lock (the
			// teardown pair): a concurrent slot.post either lands before
			// the close (buffered, non-blocking) or observes closed and
			// drops — never a send on a closed channel, and never a double
			// close. Do NOT close(promptCh) here as well.
			connInfo.wakeSlot.close()
		}()
		oversized := 0
		for {
			var data []byte
			err := golangws.Message.Receive(conn, &data)
			if errors.Is(err, golangws.ErrFrameTooLarge) && oversized < maxWSOversizedFrames-1 {
				// The library skips the rest of the frame on the next
				// Receive, so the socket stays usable: tell the client why
				// its message was dropped instead of tearing it down.
				oversized++
				writeWSError(conn, fmt.Sprintf("message too large: a WebSocket message may be at most %d MiB", maxWSMessageBytes>>20))
				continue
			}
			if err != nil {
				// Socket gone: cancel in-flight/queued prompt work and release
				// any pending approval so a blocked handlePrompt returns now
				// instead of waiting out the 60s timeout.
				connCancel()
				if approver != nil {
					approver.Close()
				}
				return
			}

			var msgType struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(data, &msgType); err != nil {
				continue
			}

			// Application-level heartbeat. Handled inline in the reader so it
			// is answered even while a prompt occupies the processor loop.
			if msgType.Type == "ping" {
				pong := wsServerInfoEvent(serveStateStartedAt(state), snap)
				// The connection's model changes per prompt; the connect-time
				// snapshot would report a stale one.
				pong["model"] = connInfo.wireCopy().Model
				pong["type"] = "pong"
				pong["t"] = time.Now().UnixMilli()
				writeWSJSON(conn, pong)
				continue
			}

			if msgType.Type == "permissions_get" || msgType.Type == "permissions_revoke" {
				if msgType.Type == "permissions_revoke" {
					approver.RevokeTrust()
				}
				writeWSJSON(conn, map[string]any{"type": "permissions", "classes": approver.TrustClasses(), "scope": "this browser connection"})
				continue
			}

			// Cancel the running prompt over the WebSocket itself (same
			// session-scoped auth as POST /api/cancel — a cancel may only
			// target a session whose token the caller holds).
			if msgType.Type == "cancel" {
				var msg wsClientMsg
				if err := json.Unmarshal(data, &msg); err == nil {
					handleWSCancel(store, conn, msg)
				}
				continue
			}

			// Stop ONE running sub-agent (WebUI card stop button). Handled
			// inline like "cancel": the prompt processor is busy inside
			// delegate_tasks while the target sub-agent runs.
			if msgType.Type == "subagent_cancel" {
				var msg wsClientMsg
				if err := json.Unmarshal(data, &msg); err == nil {
					handleWSSubagentCancel(store, conn, msg)
				}
				continue
			}

			// Approval responses are handled here, off the processor goroutine,
			// so a prompt blocked awaiting approval can be unblocked. This is
			// the crux of the deadlock fix.
			if msgType.Type == "approval_response" {
				var resp approvalResponse
				if err := json.Unmarshal(data, &resp); err == nil {
					approver.HandleResponse(resp.ID, resp.Action)
				}
				continue
			}

			if msgType.Type == "clarify_response" {
				var resp clarifyResponse
				if err := json.Unmarshal(data, &resp); err == nil {
					if resp.Action == "skip" {
						approver.HandleClarifySkip(resp.ID)
					} else {
						approver.HandleClarifyResponse(resp.ID, resp.Answer)
					}
				}
				continue
			}

			size := int64(len(data))
			if queuedBytes.Add(size) > maxWSQueuedBytes {
				queuedBytes.Add(-size)
				if msgType.Type == "session_new" {
					writeWSSessionNewRejected(conn)
					continue
				}
				writeWSError(conn, fmt.Sprintf("busy: %s dropped (queue full: waiting messages exceed %d MiB)", msgType.Type, maxWSQueuedBytes>>20))
				continue
			}
			select {
			case promptCh <- data:
			default:
				queuedBytes.Add(-size)
				// Processor is busy and the queue is full — only reachable by a
				// client sending prompts faster than they can run. Always NACK:
				// silently dropping session_switch / cancel leaves the UI
				// believing a state change happened.
				switch msgType.Type {
				case "prompt":
					writeWSError(conn, "busy: a prompt is already running")
				case "session_new":
					writeWSSessionNewRejected(conn)
				default:
					writeWSError(conn, "busy: "+msgType.Type+" dropped (queue full)")
				}
			}
		}
	}()

	// Track the current session and model across WebSocket messages
	conv := &conversation{store: store, agent: agent, info: connInfo}
	currentModel := resolved.Model // start with configured model

	for data := range promptCh {
		queuedBytes.Add(-int64(len(data)))
		// Peek at the message type without full unmarshal
		var msgType struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &msgType); err != nil {
			continue
		}

		// Session switch without sending a prompt: loads the session into
		// this connection's agent (buffer restore) and emits the standard
		// session event so the client's state converges immediately.
		if msgType.Type == "session_switch" {
			var msg wsClientMsg
			if err := json.Unmarshal(data, &msg); err == nil && msg.SessionID != "" {
				sess, err := store.Load(msg.SessionID)
				if err != nil {
					writeWSError(conn, wsLookupRejectMsg(conn, "session not found"))
					continue
				}
				if !validateSessionTokenStrict(store, sess, msg.AuthToken) {
					writeWSError(conn, wsLookupRejectMsg(conn, "invalid session token"))
					continue
				}
				conv.attach(sess)
				connInfo.setLive(sess.ID, false)
				// Background jobs started from here on belong to the newly
				// attached session (same binding rule as handlePrompt).
				bindBGRuntime(bgRT, sess.ID)
				writeWSJSON(conn, map[string]any{"type": "session", "session_id": sess.ID, "auth_token": sess.AuthToken, "model": resolved.Model, "sandbox": resolved.Sandbox})
			}
			continue
		}

		// The Web UI's "New session" control: forget the attached session
		// so nothing of it carries into the next conversation.
		if msgType.Type == "session_new" {
			conv.detach()
			// Acknowledged in queue order: every frame of the session just
			// left (e.g. a wake turn queued earlier) was sent before this.
			writeWSJSON(conn, map[string]any{"type": "session_new_ok"})
			continue
		}

		// Handle skill prompt responses (Save/Skip from skill suggestions)
		if msgType.Type == "skill_prompt_response" {
			var resp struct {
				Action    string `json:"action"` // "save" or "skip"
				SkillName string `json:"skill_name"`
			}
			if err := json.Unmarshal(data, &resp); err == nil && resp.SkillName != "" {
				if resp.Action == "save" && agent.SkillManager() != nil {
					userDir := expandHome("~/.odek/skills")
					os.MkdirAll(userDir, 0755)
					// We don't have the full suggestion stored — the save needs to
					// happen immediately when suggested. For now, we acknowledge.
					writeWSJSON(conn, map[string]any{
						"type":       "skill_event",
						"event":      "saved",
						"skill_name": resp.SkillName,
					})
				}
			}
			continue
		}

		// Wake-on-complete (cmd/odek/bg_wake.go): a synthetic system-initiated
		// turn for a session whose background job finished while idle. It is
		// enqueued by the dispatcher into this connection's prompt queue and
		// runs HERE, on the processor goroutine, so every handlePrompt call
		// stays serialized (same budgets, approvals, usage as any prompt).
		if msgType.Type == "bg_wake" {
			var wake wsClientMsg
			if err := json.Unmarshal(data, &wake); err != nil || wake.SessionID == "" {
				continue
			}
			// Spend-control gate: the socket reader forwards
			// every non-inline client message into promptCh, so a client
			// could inject bg_wake items and bypass max_wakes_per_hour.
			// Only items stamped by the connection's slot carry the secret
			// wake token — constant-time compared, never sent to the client.
			if !validWakeToken(wake.WakeToken, connInfo.wakeToken) {
				continue
			}
			// The dispatcher resolved the session→connection binding at fire
			// time, but only this processor goroutine changes bindings (the
			// session_switch case below runs here too). A mid-flight switch
			// must not redirect a turn to a foreign session: drop and let
			// the payload path cover it on the next turn for that session.
			if conv.sess == nil || conv.sess.ID != wake.SessionID {
				continue
			}
			wakeMsg := wsClientMsg{
				Type:            "bg_wake",
				Content:         bgWakePreamble,
				SessionID:       wake.SessionID,
				SystemInitiated: true,
			}
			promptCtx, promptCancel := context.WithCancel(connCtx)
			promptCancelWithApproval := func() {
				promptCancel()
				if approver != nil {
					approver.Cancel()
				}
			}
			connInfo.setLive(wake.SessionID, true)
			func() {
				// Panic-safe Busy pairing: a panic unwinding
				// through handlePrompt must not latch Busy=true forever.
				defer connInfo.setLive(wake.SessionID, false)
				conv.ran(handlePrompt(context.WithValue(promptCtx, serveApproverKey{}, approver), wsSend, store, resources, resolved, agent, injectionGuard, conv.sess, wakeMsg, &conv.inputTokens, &conv.outputTokens, promptCancelWithApproval, &deltas, bgRT, turnTag))
			}()
			promptCancel()
			continue
		}

		// Only process prompt messages
		if msgType.Type != "prompt" {
			continue
		}

		var msg wsClientMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			writeWSError(conn, "invalid JSON")
			continue
		}
		// Client prompts are never system-initiated: the flag
		// and token are server-side provenance; strip them unconditionally.
		msg.SystemInitiated = false
		msg.WakeToken = ""

		if !hasPromptInput(msg.Content, msg.Attachments) {
			writeWSError(conn, "prompt content or attachments required")
			continue
		}

		// Handle runtime model switching. Validate first (audit 2026-08):
		// applying the switch before handlePrompt's length/charset check
		// left a rejected model ID active on the agent, silently reused by
		// the next prompt sent without a model field.
		if msg.Model != "" && msg.Model != currentModel {
			if len(msg.Model) > maxModelIDBytes || !modelIDPattern.MatchString(msg.Model) {
				writeWSJSON(conn, map[string]any{"type": "error", "message": "invalid model ID"})
				continue
			}
		}

		// Validate thinking, prompt size, limits, and recovery fields before
		// mutating conv.sess so a rejected prompt cannot detach/switch the
		// connection's active session.
		if _, _, err := resolveServeThinking(msg.Thinking); err != nil {
			writeWSJSON(conn, map[string]any{"type": "error", "message": err.Error()})
			continue
		}
		if len(msg.Content) > maxPromptBytes {
			writeWSJSON(conn, map[string]any{"type": "error", "message": "prompt exceeds maximum size"})
			continue
		}
		if _, err := msg.Limits.resolve(resolved.Limits); err != nil {
			writeWSJSON(conn, map[string]any{"type": "error", "message": err.Error()})
			continue
		}
		if (msg.RecoveryRevision == nil) != (msg.RecoveryGeneration == "") || (msg.RecoveryRevision != nil && msg.SessionID == "" && conv.sess == nil) {
			writeWSJSON(conn, map[string]any{"type": "error", "message": "recovery requires a session, revision and generation"})
			continue
		}

		// A prompt without a session_id starts a new conversation, even on a
		// connection that already ran turns for another session.
		if msg.SessionID == "" && conv.sess != nil {
			conv.detach()
		}

		// Handle session switch mid-connection (new conversation)
		if msg.SessionID != "" && (conv.sess == nil || conv.sess.ID != msg.SessionID) {
			sess, err := store.Load(msg.SessionID)
			if err != nil {
				writeWSError(conn, wsLookupRejectMsg(conn, "session not found"))
				continue
			}
			if !validateSessionTokenStrict(store, sess, msg.AuthToken) {
				writeWSError(conn, wsLookupRejectMsg(conn, "invalid session token"))
				continue
			}
			conv.attach(sess)
		}

		// The model and thinking switches take effect only once handlePrompt
		// has accepted the prompt (size, limits, session, execution lock and
		// recovery checks passed), so a rejected prompt cannot change the
		// connection's model for later prompts.
		acceptSwitch := func() {
			if msg.Model != "" && msg.Model != currentModel {
				currentModel = msg.Model
				resolved.Model = msg.Model
				// Model discovery may block. Keep the attached session busy
				// so background completion cannot enqueue an extra wake.
				live := connInfo.wireCopy()
				connInfo.setLive(live.SessionID, true)
				defer connInfo.setLive(live.SessionID, live.Busy)
				agent.SwitchModel(msg.Model)
				connInfo.setModel(msg.Model)
			}
			_ = applyServeThinking(agent, msg.Thinking)
		}

		// Run prompt — passes the persistent agent for buffer continuity
		// Create a cancelable context for this prompt (so POST /api/cancel can abort it).
		// Derived from connCtx so a disconnect also aborts the running prompt.
		promptCtx, promptCancel := context.WithCancel(connCtx)
		if approver != nil {
			approver.SetTurnContext(promptCtx)
		}
		// Compose the approver interrupt into the cancel func registered by
		// handlePrompt so EVERY cancel path (WS cancel message, POST /api/cancel)
		// breaks pending approvals immediately; SetTurnContext also ensures late
		// prompts from an unwinding cancelled turn fail fast without blocking.
		promptCancelWithApproval := func() {
			promptCancel()
			if approver != nil {
				approver.Cancel()
			}
		}

		effectiveSessionID := msg.SessionID
		if effectiveSessionID == "" && conv.sess != nil {
			effectiveSessionID = conv.sess.ID
		}
		connInfo.setLive(effectiveSessionID, true)
		func() {
			// Panic-safe Busy pairing and turn-context cleanup.
			defer func() {
				if approver != nil {
					approver.SetTurnContext(nil)
				}
				sid := effectiveSessionID
				if conv.sess != nil {
					sid = conv.sess.ID
				}
				connInfo.setLive(sid, false)
			}()
			conv.ran(handlePrompt(context.WithValue(context.WithValue(promptCtx, serveApproverKey{}, approver), serveAcceptSwitchKey{}, acceptSwitch), wsSend, store, resources, resolved, agent, injectionGuard, conv.sess, msg, &conv.inputTokens, &conv.outputTokens, promptCancelWithApproval, &deltas, bgRT, turnTag))
		}()
		connInfo.recordPrompt()
		sid := ""
		if conv.sess != nil {
			sid = conv.sess.ID
		}
		connInfo.setLive(sid, false)

		// Cancel the prompt context once the run is complete.
		promptCancel()
	}

	// WebSocket disconnected — release sandbox containers, MCP child processes,
	// and the WS connection slot BEFORE running synchronous end-of-session
	// memory extraction so disconnect/shutdown cannot leak containers or pin
	// WS slots behind slow remote LLM calls.
	cleanupExternalResources()
	releaseWSSlot()
	if serveRunsShuttingDown() {
		// Still persist any unsaved taint state during shutdown, but skip
		// blocking remote LLM memory extraction so drainServeWork completes.
		if conv.sess != nil && conv.sess.ID != "" {
			leaveSessionTaint(store, agent, conv.sess.ID)
		}
		return
	}
	conv.leave("")
}

// leaveSessionTaint hands the untrusted-span record a connection's engine
// holds to the session the connection is leaving, then empties the record,
// so the next session's runs are seeded from that session's own file only
// and nothing of the previous session reaches it. The record normally
// reached the left session's file with its last save; anything still
// missing (a save that failed, a turn that panicked) is merged in first. If
// that cannot be written the record stays on the engine: carrying it into
// the next session fails closed, dropping it would lose spans for the
// session left. A session that no longer exists has nothing to keep.
func leaveSessionTaint(store *session.Store, agent *odek.Agent, sessionID string) {
	if err := store.AddTaintState(sessionID, agent.TaintState(nil)); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "odek: warning: keeping session %s's untrusted-span record on this connection: %v\n", sessionID, err)
		return
	}
	agent.ResetTaintSpans()
}

// endWSSessionMemoryFn is endWSSessionMemory; tests swap it to observe which
// sessions a connection ends.
var endWSSessionMemoryFn = endWSSessionMemory

// endWSSessionMemory runs the end-of-session memory step (episode and fact
// extraction, gated on turns and the session's provenance taint) for a
// session the WebSocket connection is leaving.
func endWSSessionMemory(mm *memory.MemoryManager, sess *session.Session) {
	if mm == nil || sess == nil {
		return
	}
	msgStrs := makeSessionMessageStrings(sess)
	prov := memory.DeriveSessionProvenance(sess)
	mm.OnSessionEndWithProvenance(sess.ID, sess.Turns, msgStrs, prov)
}

// handleWSCancel processes a WebSocket cancel message. Auth mirrors
// POST /api/cancel: the caller must present the target session's auth token,
// which prevents one connection from cancelling another connection's prompt.
// The registered cancel entry carries the approver interrupt alongside the
// context cancel (approval waits are ctx-blind — see handleWS), so this
// also breaks a pending approval wait instead of leaving the loop blocked
// until the 60s approval timeout.
func handleWSCancel(store *session.Store, conn *golangws.Conn, msg wsClientMsg) {
	if msg.SessionID == "" {
		writeWSRefusal(conn, "cancel", "cancel: missing session_id", "")
		return
	}
	sess, err := store.Load(msg.SessionID)
	if err != nil {
		writeWSRefusal(conn, "cancel", wsLookupRejectMsg(conn, "cancel: session not found"), "")
		return
	}
	if !validateSessionTokenStrict(store, sess, msg.AuthToken) {
		writeWSRefusal(conn, "cancel", wsLookupRejectMsg(conn, "cancel: invalid session token"), "")
		return
	}
	if cancelPrompt(msg.SessionID) {
		writeWSJSON(conn, map[string]any{"type": "cancelled", "session_id": msg.SessionID, "requested": true})
	} else {
		writeWSJSON(conn, map[string]any{"type": "cancelled", "session_id": msg.SessionID, "idle": true})
	}
}

// handleWSSubagentCancel processes a WebSocket subagent_cancel message:
// stop ONE running sub-agent by task id (WebUI card stop button). Session
// auth mirrors handleWSCancel — the caller must present the session's
// auth token. Accepted=false is a normal race (the task finished before
// the stop arrived), not an error.
func handleWSSubagentCancel(store *session.Store, conn *golangws.Conn, msg wsClientMsg) {
	refuse := func(text string) { writeWSRefusal(conn, "subagent_cancel", text, msg.TaskID) }
	if msg.SessionID == "" {
		refuse("subagent_cancel: missing session_id")
		return
	}
	if msg.TaskID == "" {
		refuse("subagent_cancel: missing task_id")
		return
	}
	sess, err := store.Load(msg.SessionID)
	if err != nil {
		refuse(wsLookupRejectMsg(conn, "subagent_cancel: session not found"))
		return
	}
	if !validateSessionTokenStrict(store, sess, msg.AuthToken) {
		refuse(wsLookupRejectMsg(conn, "subagent_cancel: invalid session token"))
		return
	}
	// The token proves access to msg.SessionID only; the task must have been
	// spawned by a run of that same session. A foreign or unknown id is
	// reported exactly like a task that already finished.
	accepted := subagentTaskOwnedBySession(msg.TaskID, msg.SessionID) && cancelSubagentTask(msg.TaskID)
	writeWSJSON(conn, map[string]any{
		"type":       "subagent_cancelled",
		"session_id": msg.SessionID,
		"task_id":    msg.TaskID,
		"accepted":   accepted,
	})
}

// ── Prompt Handler ─────────────────────────────────────────────────────

// handlePrompt processes a single user prompt within a WebSocket connection.
// Uses the persistent agent (for buffer continuity) and manages session state.
// Returns the updated session (may be a new session for first prompts).
func handlePrompt(
	ctx context.Context,
	send func(map[string]any),
	store *session.Store,
	resources *resource.Registry,
	resolved config.ResolvedConfig,
	agent *odek.Agent,
	g guard.Guard,
	currSess *session.Session,
	msg wsClientMsg,
	sessionInputTokens, sessionOutputTokens *int,
	promptCancel context.CancelFunc,
	deltas *wsDeltaCounters,
	bg *bgRuntime,
	turn *wsTurnAnnotator,
) (result *session.Session) {
	var sess *session.Session
	var releaseExecution func()
	turnID := newTurnID()
	approver, _ := ctx.Value(serveApproverKey{}).(*wsApprover)
	collectDecisions := func() {
		if sess != nil && approver != nil {
			sess.Decisions = append(sess.Decisions, approver.drainDecisions(turnID)...)
		}
	}
	// A reused connection may switch sessions. Do not stamp setup events with
	// its previous conversation or an unvalidated client-provided identifier.
	agent.SetEventSessionID("")
	if msg.SessionID == "" && currSess != nil {
		agent.SetEventSessionID(currSess.ID)
	}
	runID, _ := ctx.Value(serveRunIDKey{}).(string)
	agent.BeginRun(runID, turnID)
	requestCtx := ctx
	errTurnIncomplete := errors.New("serve turn did not complete")
	outcomeErr := errTurnIncomplete
	promptCounted, promptCompleted := false, false
	originalSend := send
	send = func(frame map[string]any) {
		frame["run_id"] = agent.RunID()
		switch frame["type"] {
		case "done":
			outcomeErr = nil
		case "error":
			// A failure path that recorded its typed error before sending
			// the frame keeps it for the run record; the frame's text stands
			// in only when no error was recorded.
			if message, ok := frame["message"].(string); ok && (outcomeErr == nil || outcomeErr == errTurnIncomplete) {
				outcomeErr = errors.New(message)
			}
		}
		originalSend(frame)
	}
	turnBegan := false
	// This is the shared REST, WebSocket, and wake execution boundary. A
	// failed turn must not unwind a daemon goroutine and terminate the host.
	defer func() {
		if recovered := recover(); recovered != nil {
			sid := ""
			if sess != nil {
				sid = sess.ID
			}
			diagnostics.Emit(events.Event{Type: "panic_recovered", SessionID: sid, TurnID: turnID, Data: map[string]any{"component": "serve", "operation": "turn", "error_class": "panic"}})
			if sess != nil {
				collectDecisions()
				markRunTaint(agent, sess)
				sess.Messages = append(sess.Messages, session.Message{Role: "assistant", Name: session.TurnAbortNoteName, TurnID: turnID, Content: "[Turn aborted: internal error. Completed checkpoints were preserved.]"})
				_ = store.SaveNoIndex(sess)
				result = sess
			} else {
				result = currSess
			}
			outcomeErr = errors.New("turn failed: internal error")
			sendError(send, "turn failed: internal error")
		}
		if turnBegan && turn != nil {
			turn.end()
		}
		if outcomeErr != nil && requestCtx.Err() != nil {
			outcomeErr = requestCtx.Err()
		}
		// Every started prompt that did not complete counts as failed,
		// whichever validation, execution or panic path ended it.
		if promptCounted && !promptCompleted && outcomeErr != nil {
			atomic.AddInt64(&serveStats.PromptsFailed, 1)
		}
		agent.FinishRun(outcomeErr)
		status := "completed"
		if outcomeErr != nil {
			status = "failed"
			if requestCtx.Err() != nil {
				status = "cancelled"
			}
		}
		sid := ""
		if result != nil {
			sid = result.ID
		} else if sess != nil {
			sid = sess.ID
		}
		if releaseExecution != nil {
			releaseExecution()
			releaseExecution = nil
		}
		originalSend(map[string]any{"type": "turn_settled", "turn_id": turnID, "session_id": sid, "status": status, "run_id": agent.RunID()})
	}()
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	prompt := msg.Content
	sessionID := msg.SessionID
	if sessionID == "" && currSess != nil {
		sessionID = currSess.ID
	}

	if (msg.RecoveryRevision == nil) != (msg.RecoveryGeneration == "") || (msg.RecoveryRevision != nil && sessionID == "") {
		sendError(send, "recovery requires a session, revision and generation")
		return currSess
	}

	// Register before session I/O and execution waiting. Session cancellation
	// includes queued prompts, so cancelled work cannot dispatch later.
	if sessionID != "" && promptCancel != nil {
		defer registerPromptCancel(sessionID, promptCancel)()
	}

	// Server-side cap on prompt size (finding #69). A client can already send
	// up to the WebSocket frame cap; reject anything above a reasonable prompt
	// limit before storing it in the session or forwarding it to the LLM.
	if !hasPromptInput(prompt, msg.Attachments) {
		sendError(send, "prompt content or attachments required")
		return currSess
	}
	if len(prompt) > maxPromptBytes {
		sendError(send, "prompt exceeds maximum size")
		return currSess
	}

	// Server-side validation of model IDs from the UI (finding #81). Model IDs
	// are passed through to the LLM client and logged; cap length and reject
	// control / unusual characters to prevent oversized payloads or injection.
	if msg.Model != "" {
		if len(msg.Model) > maxModelIDBytes || !modelIDPattern.MatchString(msg.Model) {
			sendError(send, "invalid model ID")
			return currSess
		}
	}

	effectiveLimits, limitErr := msg.Limits.resolve(resolved.Limits)
	if limitErr != nil {
		sendError(send, limitErr.Error())
		return currSess
	}
	agent.SetExecutionLimits(effectiveLimits)
	defer agent.SetExecutionLimits(resolved.Limits)

	originalPrompt := prompt
	atomic.AddInt64(&serveStats.PromptsStarted, 1)
	promptCounted = true

	// Acquire ownership before loading execution history: REST, WebSocket,
	// and background wakes all pass through this boundary.
	var err error
	if sessionID != "" {
		// Reject unknown and unauthenticated sessions before taking the
		// execution lock: acquiring it creates a lock file, so an unknown id
		// must never reach it. The checks repeat under the lock below.
		pre, preErr := store.Load(sessionID)
		if preErr != nil {
			sendError(send, ctxLookupRejectMsg(ctx, "session not found"))
			return currSess
		}
		preToken := msg.AuthToken
		if preToken == "" && currSess != nil && currSess.ID == pre.ID {
			preToken = currSess.AuthToken
		}
		if !wakeInitiated(msg) && !validateSessionTokenStrict(store, pre, preToken) {
			sendError(send, ctxLookupRejectMsg(ctx, "invalid session token"))
			return currSess
		}
		release, lockErr := store.AcquireExecution(ctx, sessionID)
		if lockErr != nil {
			sendError(send, lockErr.Error())
			return currSess
		}
		releaseExecution = release
		sess, err = store.Load(sessionID)
		if err != nil {
			sendError(send, ctxLookupRejectMsg(ctx, "session not found"))
			return currSess
		}
		token := msg.AuthToken
		if token == "" && currSess != nil && currSess.ID == sess.ID {
			token = currSess.AuthToken
		}
		if !wakeInitiated(msg) && !validateSessionTokenStrict(store, sess, token) {
			sendError(send, ctxLookupRejectMsg(ctx, "invalid session token"))
			return currSess
		}
		if msg.RecoveryRevision != nil && (sess.Revision != *msg.RecoveryRevision || sess.Generation != msg.RecoveryGeneration) {
			sendError(send, "Saved progress changed. Refresh recovery before continuing.")
			return currSess
		}
		// Other transports may have completed a turn while this run waited.
		if mm := agent.Memory(); mm != nil {
			mm.ClearBuffer()
			mm.RestoreBuffer(sess.Buffer)
		}
		*sessionInputTokens = int(sess.InputTokens)
		*sessionOutputTokens = int(sess.OutputTokens)
	}

	// Run agent. Audit recorder wired around the loop so every
	// wrapUntrusted call (including @-refs and attachments below) is logged
	// to this session's audit log under <sessions>/audit/.
	auditStore := session.NewAuditStore(store.Dir()).RequireSessionFile()
	var auditSessID string
	var auditTurn int
	if sess != nil {
		auditSessID = sess.ID
		auditTurn = sess.Turns + 1
	} else if currSess != nil {
		auditSessID = currSess.ID
		auditTurn = currSess.Turns + 1
	}
	// A brand-new conversation has no id until store.Create runs below, after
	// @-references and attachments were wrapped. Ingests seen before then are
	// held and flushed once the id is bound, so the first turn is audited too.
	// Writes for a session deleted mid-turn are dropped.
	audit := &serveAuditBinder{store: auditStore, id: auditSessID, turn: auditTurn}
	// Scope the ingest recorder to this prompt's context so concurrent
	// sessions cannot overwrite each other's audit attribution.
	ctx = loop.WithIngestRecorder(ctx, audit.ingest)
	ctx = loop.WithTaintEscalationRecorder(ctx, audit.escalation)

	// Resolve @ references (now recorded if a session is active)
	refs := resource.ParseRefs(prompt)
	resolvedRefs := make(map[string]string)
	attemptedRefs := make(map[string]struct{})
	resolvedBytes := 0
	for _, ref := range refs {
		if _, seen := attemptedRefs[ref.Raw]; seen {
			if content, ok := resolvedRefs[ref.Raw]; ok {
				resolvedBytes += 2*len(ref.Raw) + len(content) + 25
				if resolvedBytes > resource.MaxExpandedPromptBytes {
					sendError(send, "expanded prompt exceeds maximum size")
					return currSess
				}
			}
			continue
		}
		attemptedRefs[ref.Raw] = struct{}{}
		if strings.HasPrefix(ref.Path, "sess:") {
			refID := strings.TrimPrefix(ref.Path, "sess:")
			refSess, loadErr := store.Load(refID)
			if loadErr != nil {
				sendError(send, ctxLookupRejectMsg(ctx, "referenced session not found"))
				return currSess
			}
			token := msg.ReferenceTokens[refID]
			if token == "" && refID == sessionID {
				token = msg.AuthToken
			}
			if !validateSessionTokenStrict(store, refSess, token) {
				sendError(send, ctxLookupRejectMsg(ctx, "invalid token for referenced session"))
				return currSess
			}
		}
		content, err := resources.Load(ctx, ref.Raw)
		if err != nil {
			continue
		}
		wrapped := wrapUntrusted(ctx, "resource:"+ref.Raw, content)
		if _, exists := resolvedRefs[ref.Raw]; !exists {
			resolvedBytes += len(wrapped)
		}
		if resolvedBytes > resource.MaxExpandedPromptBytes {
			sendError(send, "expanded prompt exceeds maximum size")
			return currSess
		}
		resolvedRefs[ref.Raw] = wrapped
	}
	enrichedPrompt, err := resource.ReplaceRefsBounded(prompt, resolvedRefs, resource.MaxExpandedPromptBytes)
	if err != nil {
		sendError(send, err.Error())
		return currSess
	}

	// Web UI file attachments cross the browser trust boundary. Wrap each one
	// with the same nonce'd untrusted boundary used for tool output before
	// injecting them into the prompt, so a malicious attachment cannot be
	// mistaken for system instructions.
	if len(msg.Attachments) > 0 {
		const maxAttachmentBytes = 5 * 1024 * 1024
		var total int
		var wrapped []string
		for _, att := range msg.Attachments {
			if att.UploadID != "" {
				upload, releaseUpload, ok := acquireBrowserUpload(att.UploadID, sessionID)
				if !ok {
					sendError(send, "attachment unavailable or belongs to another session")
					return currSess
				}
				defer releaseUpload()
				total += upload.size
				if total > maxTotalAttachmentBytes {
					sendError(send, "total attachment size exceeds 10 MB")
					return currSess
				}
				uploadPath := upload.path
				if resolved.Sandbox && upload.workspace != "" {
					if rel, err := filepath.Rel(upload.workspace, upload.path); err == nil && !strings.HasPrefix(rel, "..") {
						uploadPath = filepath.ToSlash(rel)
					}
				}
				wrapped = append(wrapped, wrapUntrusted(ctx, "attachment:"+upload.name, "User-uploaded file: "+upload.name+"\nLocal path: "+uploadPath))
				continue
			}
			if att.Name == "" || att.Content == "" {
				continue
			}
			if len(att.Content) > maxAttachmentBytes {
				sendError(send, "attachment too large: "+att.Name)
				return currSess
			}
			total += len(att.Content)
			if total > maxTotalAttachmentBytes {
				sendError(send, "total attachment size exceeds 10 MB")
				return currSess
			}
			header := "--- " + att.Name + " ---\n"
			wrapped = append(wrapped, wrapUntrusted(ctx, "attachment:"+att.Name, header+att.Content))
		}
		if len(wrapped) > 0 {
			if enrichedPrompt != "" {
				enrichedPrompt = strings.Join(wrapped, "\n\n") + "\n\n" + enrichedPrompt
			} else {
				enrichedPrompt = strings.Join(wrapped, "\n\n")
			}
		}
	}
	if len(enrichedPrompt) > resource.MaxExpandedPromptBytes {
		sendError(send, "expanded prompt exceeds maximum size")
		return currSess
	}

	// The prompt is accepted: apply the connection's pending model/thinking
	// switch now and use the new model for the session record and frames.
	if accept, _ := ctx.Value(serveAcceptSwitchKey{}).(func()); accept != nil {
		accept()
		if msg.Model != "" {
			resolved.Model = msg.Model
		}
	}

	// Build message history with an identity that survives compaction.
	var messages []session.Message
	// System-initiated wake turns carry a Name marker ("bg-wake") so the
	// loop's user-input hooks skip them exactly like drained bg-notice
	// messages, and so the transcript exposes their provenance. The gate is
	// Type-based (wakeInitiated): a client prompt that forges the flag on
	// Type "prompt" can never claim system provenance.
	userName := ""
	if wakeInitiated(msg) {
		userName = "bg-wake"
	}

	if sess != nil {
		messages = sess.GetMessages()
		messages = append(messages, session.Message{Role: "user", Content: enrichedPrompt, PrincipalPrompt: &originalPrompt, Name: userName, TurnID: turnID})
	} else {
		// Persist an empty system slot. RunWithMessages restores the
		// current engine prompt at run time so session files never store
		// identity, home paths, or the security pillar (and so a stale
		// stored prompt cannot override the runtime one).
		messages = []session.Message{
			{Role: "system", Content: ""},
			{Role: "user", Content: enrichedPrompt, PrincipalPrompt: &originalPrompt, Name: userName, TurnID: turnID},
		}

		// Persist new session
		newSess, err := store.Create(
			[]session.Message{{Role: "system", Content: ""}},
			resolved.Model,
			sessionTitle(prompt),
		)
		if err != nil {
			sendError(send, "failed to create session: "+err.Error())
			return currSess
		}
		sess = newSess
		release, err := store.AcquireExecution(ctx, sess.ID)
		if err != nil {
			sendError(send, err.Error())
			return sess
		}
		releaseExecution = release
		sess.Sandbox = resolved.Sandbox
		sess.Provider = resolved.Provider
		auditSessID, auditTurn = sess.ID, sess.Turns+1
		audit.bind(auditSessID, auditTurn)
	}

	cwd, _ := os.Getwd()
	if agent.Memory() != nil && sess != nil {
		agent.Memory().SetSessionContext(sess.ID, cwd)
	}
	// Stamp the session onto subsequent odek.event/v1 events so /api/events
	// can filter by session.
	if sess != nil {
		agent.SetEventSessionID(sess.ID)
		// File delegate_tasks artifacts under this session so the store's
		// OnDelete cascade owns their lifecycle (rebound every prompt: a
		// connection can session_switch between turns).
		agent.SetToolSessionID(sess.ID)
		// Bind background jobs to the stable store session id so they
		// outlive this turn, survive across runs in the same session, and
		// stay visible to /api/jobs under this session's token.
		bindBGRuntime(bg, sess.ID)
	}

	// Send session info
	sid := ""
	authToken := ""
	if sess != nil {
		sid = sess.ID
		authToken = sess.AuthToken
	}
	// Register the cancel function for this session so the HTTP endpoint can
	// abort this specific prompt. Needed even though handlePrompt registers
	// msg.SessionID at the top: a newly-created session only gets its ID
	// here. The generation-guarded unregister only removes OUR registration
	// — a concurrent newer prompt on the same session keeps its own cancel
	// func when we finish first.
	if sid != "" && sid != sessionID && promptCancel != nil {
		defer registerPromptCancel(sid, promptCancel)()
	}
	sessFrame := map[string]any{"type": "session", "session_id": sid, "auth_token": authToken, "model": resolved.Model, "sandbox": resolved.Sandbox}
	if wakeInitiated(msg) {
		sessFrame["system_initiated"] = true // absent on operator turns
	}
	send(sessFrame)

	// turn_started (protocol R1): every turn — wake and operator alike —
	// announces itself immediately after the session frame and before the
	// first streamed frame, so a client that misses the session frame
	// (socket raced a reconnect) can still open the streaming card. The
	// initiated label is computed by the wakeInitiated type gate; client
	// input cannot influence it (R5). The session frame keeps its legacy
	// system_initiated stamp for old clients.
	send(map[string]any{
		"type":       "turn_started",
		"turn_id":    turnID,
		"session_id": sid,
		"initiated":  turnInitiatedLabel(msg),
		"model":      resolved.Model,
	})
	if turn != nil {
		turn.begin(turnID)
		turnBegan = true // outer defer calls turn.end() after any panic-recovery sendError
	}

	// Append user input to buffer (AppendBuffer summarizes raw text).
	if mm := agent.Memory(); mm != nil {
		mm.AppendBuffer("user", prompt)
	}

	// Reset the streamed-fragment counters for this run; they decide below
	// whether the post-run bulk re-send can be skipped.
	if deltas != nil {
		deltas.reset()
	}

	// Persist per-turn progress so an interrupted run can be resumed from
	// the last completed step instead of losing the whole in-progress turn.
	// Mirror the store path below: dynamically-injected system messages
	// (skills, memory, episodes) are filtered out so persisted snapshots
	// don't accumulate internal injections or corrupt future turn-boundary
	// calculations. The session's own leading system message and rolling-
	// compaction digest system messages are preserved (see
	// filterPersistSnapshot).
	var persistErr error
	if sess != nil {
		var head []session.Message
		if len(sess.Messages) > 0 && sess.Messages[0].Role == "system" {
			head = sess.Messages[:1]
		}
		agent.SetMessagesPersistCallback(func(snapshot []session.Message) {
			if persistErr != nil {
				return
			}
			collectDecisions()
			sess.Messages = dropDanglingToolCalls(filterPersistSnapshot(head, snapshot))
			markRunTaint(agent, sess)
			if err := store.SaveNoIndex(sess); err != nil {
				persistErr = fmt.Errorf("failed to persist session: %w", err)
				cancelRun()
			}
		})
	}

	// Persist the user turn BEFORE the run (dead-prompt fix). The per-step
	// persist callback above only fires after a completed step, so a provider
	// failure on the very first LLM call (rate-limit saturation, auth error,
	// outage) would return the session unchanged and the prompt would vanish
	// — observed repeatedly on 2026-08-29. SaveNoIndex skips the remote
	// vector index; a successful turn re-indexes on the final save below.
	if sess != nil {
		sess.Messages = append(sess.Messages, session.Message{Role: "user", Content: enrichedPrompt, PrincipalPrompt: &originalPrompt, Name: userName, TurnID: turnID})
		if err := store.SaveNoIndex(sess); err != nil {
			sendError(send, "failed to persist prompt: "+err.Error())
			return sess
		}
	}

	start := time.Now()
	if sid != "" {
		ctx = withReadLedger(ctx, sid)
	} else if auditSessID != "" {
		ctx = withReadLedger(ctx, auditSessID)
	}
	previewAllowance := &previewBudget{remaining: previewCacheLimit}
	ctx = artifact.WithObserver(ctx, func(ref artifact.Ref, roots []string) {
		if sid == "" {
			return
		}
		if item, err := browserArtifacts.captureBudget(sid, ref, roots, previewAllowance); err == nil {
			item.TurnID = turnID
			browserArtifacts.Lock()
			if cached, ok := browserArtifacts.entries[item.ID]; ok {
				cached.TurnID = turnID
				browserArtifacts.entries[item.ID] = cached
			}
			browserArtifacts.Unlock()
			send(map[string]any{"type": "artifact", "artifact": item})
		}
	})
	ctx = withSessionTaint(ctx, sess)
	_, allMessages, err := agent.RunWithMessages(ctx, messages)
	collectDecisions()
	if persistErr != nil {
		err = persistErr
	}
	latency := time.Since(start)
	// Provider usage is incurred even when the turn is truncated, cancelled,
	// or exceeds its budget. Record it before either outcome returns.
	contextTokens := agent.TotalInputTokens()
	outputTokens := agent.TotalOutputTokens()
	*sessionInputTokens += contextTokens
	*sessionOutputTokens += outputTokens
	recordServeTokens(resolved.Limits, resolved.Model, contextTokens, outputTokens)
	if sess != nil {
		sess.InputTokens += int64(contextTokens)
		sess.OutputTokens += int64(outputTokens)
	}
	if auditSessID != "" {
		recordTurnAudit(auditStore, auditSessID, auditTurn, originalPrompt, session.TurnMessages(allMessages, turnID))
	}
	streamedReasoning, streamedContent := 0, 0
	if deltas != nil {
		streamedReasoning, streamedContent = deltas.finalSnapshot()
	}

	if err != nil {
		outcomeErr = err
		if sess == nil {
			sendTurnFailure(send, err)
			return currSess
		}
		// Soft-fail: close the turn with an assistant-visible note so the
		// transcript never ends on a dangling tool result and the next turn
		// sees coherent context. The user prompt is already persisted above;
		// returning sess (not currSess) also keeps the caller's run record
		// and in-memory session pointer in sync with the persisted state.
		sendAnswerContent(send, deltas, turnFinalAnswer(sess.Messages, turnID), streamedContent)
		note := fmt.Sprintf("[Turn aborted: %s. The prompt above was preserved — send another message to retry or continue.]", providerFailureSummary(err))
		sess.Messages = append(sess.Messages, session.Message{Role: "assistant", Name: session.TurnAbortNoteName, TurnID: turnID, Content: note})
		markRunTaint(agent, sess)
		if err := store.SaveNoIndex(sess); err != nil {
			fmt.Fprintf(os.Stderr, "odek: warning: failed to persist session: %v\n", err)
		}
		sendTurnFailure(send, err)
		return sess
	}

	// Turn identity is independent of context offsets, history compaction,
	// and duplicate user text across turns.
	newMsgs := session.TurnMessages(allMessages, turnID)

	// Stream the final assistant response.
	//
	// WHAT IS STREAMED AND WHAT IS NOT
	//
	// Tool events (tool_call / tool_result) already fired live during
	// RunWithMessages via ToolEventHandler — skip them here.
	//
	// Assistant messages with ToolCalls are intermediate "think + act"
	// turns. Their Content (e.g. "Let me check that file…") was streamed
	// live as token_delta / token timeline rows; re-sending it here would
	// duplicate those partials after the tools. Skip their Content.
	//
	// The final assistant message (no ToolCalls) carries:
	//   • ReasoningContent — provider-reported reasoning/summary for this turn.
	//     The IterationCallback does NOT send reasoning for the final-answer
	//     turn (its callback fires with IsPreTool=false). We send it here as a "thinking"
	//     event so the UI can display it in a collapsible block.
	//   • Content — the actual response text. Send as "token" events.
	for _, msg := range newMsgs {
		if msg.Role != "assistant" {
			continue
		}
		isFinalAnswer := len(msg.ToolCalls) == 0

		if msg.Superseded {
			// A draft replaced by a re-ask. When it streamed live the
			// client already has it, followed by answer_superseded; when
			// it did not, the client never saw it and only the
			// replacement is sent.
			continue
		}
		if !isFinalAnswer {
			// Intermediate turn — tool_call/tool_result events already streamed.
			// Skip Content to avoid duplicating the narrative after tool blocks.
			continue
		}

		// Final answer: send reasoning as a thinking event first (if present),
		// then stream the response text. Both bulk sends are skipped when the
		// client already received this final call's fragments live (token_delta /
		// thinking_delta) — re-sending would duplicate the whole answer. A
		// provider that rejected SSE leaves the counters at zero and takes
		// this bulk path unchanged.
		if msg.ReasoningContent != "" && streamedReasoning == 0 {
			send(map[string]any{"type": "thinking", "content": msg.ReasoningContent})
		}
		sendAnswerContent(send, deltas, msg.Content, streamedContent)
	}

	// Buffer the turn's answer: the last assistant reply, never a draft the
	// loop superseded.
	if mm := agent.Memory(); mm != nil {
		if answer, ok := turnAnswer(newMsgs); ok {
			mm.AppendBuffer("agent", answer)
		}
	}

	cacheCreate := agent.TotalCacheCreationTokens()
	cacheRead := agent.TotalCacheReadTokens()
	cached := agent.TotalCachedTokens()

	// Save session — persist buffer and update the vector index.
	// The message history was already persisted per-turn by the persist
	// callback above (which filters dynamically-injected system messages —
	// skills, memory, episodes — so they are not stored in the session and
	// don't corrupt future turn boundaries on subsequent turns).
	if sess != nil {
		if mm := agent.Memory(); mm != nil {
			sess.Buffer = mm.GetBuffer()
		}
		markRunTaint(agent, sess)
		if err := store.Save(sess); err != nil {
			outcomeErr = err
			sendError(send, "failed to save completed turn: "+err.Error())
			return sess
		}
	}
	atomic.AddInt64(&serveStats.PromptsCompleted, 1)
	promptCompleted = true

	// done is sent only AFTER the final save: clients refresh their session
	// list the moment they see done, and a save-after-send race would hand
	// them stale state (usage, turns, updated_at).
	send(func() map[string]any {
		m := map[string]any{
			"type":    "done",
			"latency": latency.Seconds(),
			// windowTokens: the final PARENT conversation window (same meaning
			// as the last usage frame) — child LLM rounds and side-call
			// summaries never affect it. inputTokens (renamed from
			// contextTokens) stays the run-cumulative input across ALL calls
			// incl. charged sub-agent spend — a billing number, not a gauge.
			"windowTokens":         agent.LastPromptTokens(),
			"inputTokens":          contextTokens,
			"outputTokens":         outputTokens,
			"cacheCreationTokens":  cacheCreate,
			"cacheReadTokens":      cacheRead,
			"cachedTokens":         cached,
			"sessionContextTokens": *sessionInputTokens,
			"sessionOutputTokens":  *sessionOutputTokens,
		}
		if mc := agent.MaxContextTokens(); mc > 0 {
			m["maxContextTokens"] = mc // omitted when the model limit is unknown
		}
		agent.LastCallMetrics().AppendWSFrame(m)
		if ms := agent.TotalLLMDurationMs(); ms > 0 {
			m["llmDurationMs"] = ms
		}
		if v := agent.VerifyOutcome(); v != "" {
			m["verified"] = v // omitted when verification did not run
		}
		return m
	}())

	// Return the refreshed snapshot for future turns and OnSessionEnd.
	if sess != nil {
		return sess
	}
	return currSess
}

// turnAnswer returns the turn's answer text: the last assistant message
// with content that was not superseded by a re-ask.
func turnAnswer(msgs []session.Message) (string, bool) {
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "assistant" && m.Content != "" && !m.Superseded {
			return m.Content, true
		}
	}
	return "", false
}

// ── WS Helpers ─────────────────────────────────────────────────────────

// checkLocalOrigin rejects WebSocket upgrades from non-local origins so a
// page open elsewhere in the user's browser cannot drive the agent or
// approve dangerous tool calls. The policy allows the exact request
// host:port on localhost / 127.0.0.1 / [::1] and an empty Origin (curl,
// native clients).
//
// Note: this check is now defense-in-depth. The primary CSRF protection is
// the per-instance wsToken validated by validateServeToken.
func checkLocalOrigin(_ *golangws.Config, req *http.Request) error {
	return exactLocalOrigin(req.Header.Get("Origin"), req.Host)
}

// exactLocalOrigin accepts an empty Origin (non-browser clients) or a
// loopback Origin whose host:port matches the request Host. Hostname-only
// matching is not enough: cookies are host-scoped across ports.
func exactLocalOrigin(origin, reqHost string) error {
	if origin == "" {
		return nil // non-browser clients (curl, ws CLI) — no Origin to forge
	}
	u, err := url.Parse(origin)
	if err != nil {
		return fmt.Errorf("invalid Origin %q", origin)
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("origin %q not allowed (unsupported scheme)", origin)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid Origin %q", origin)
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" && host != "::1" {
		return fmt.Errorf("origin %q not allowed (only localhost is accepted)", origin)
	}
	if !originHostMatchesRequest(u, reqHost) {
		return fmt.Errorf("origin %q does not match Host %q", origin, reqHost)
	}
	return nil
}

func originHostMatchesRequest(u *url.URL, reqHost string) bool {
	if u == nil || reqHost == "" {
		return false
	}
	defaultPort := "80"
	if strings.EqualFold(u.Scheme, "https") {
		defaultPort = "443"
	}
	originHost := u.Host
	if u.Port() == "" {
		originHost = net.JoinHostPort(u.Hostname(), defaultPort)
	}
	req := reqHost
	if _, _, err := net.SplitHostPort(req); err != nil {
		req = net.JoinHostPort(strings.Trim(req, "[]"), defaultPort)
	}
	return originHost == req
}

const (
	wsTokenCookieName     = "odek_ws_token"
	wsTokenHeaderName     = "X-Odek-Ws-Token"
	wsTokenProtocolPrefix = "odek."
)

// newServeToken generates a 256-bit random token used to authenticate
// browser WebSocket upgrades. The token is issued once per server process.
func newServeToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// validateServeToken verifies that the browser has the per-instance CSRF
// token. It accepts the token via:
//   - an X-Odek-Ws-Token header (for non-browser clients), or
//   - a WebSocket subprotocol of the form "odek.<token>" (for clients that
//     can set Sec-WebSocket-Protocol).
func validateServeToken(cfg *golangws.Config, req *http.Request, token string) error {
	if token == "" {
		return fmt.Errorf("server token not configured")
	}

	// Explicit header (non-browser clients).
	if h := req.Header.Get(wsTokenHeaderName); h != "" {
		if subtle.ConstantTimeCompare([]byte(h), []byte(token)) == 1 {
			return nil
		}
	}

	// WebSocket subprotocol.
	for _, p := range cfg.Protocol {
		if strings.HasPrefix(p, wsTokenProtocolPrefix) {
			got := strings.TrimPrefix(p, wsTokenProtocolPrefix)
			if subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1 {
				return nil
			}
		}
	}

	return fmt.Errorf("missing or invalid server token")
}

// wsHandshakeWithLimits validates the CSRF token and checks the origin, then
// applies a per-IP upgrade rate limit and acquires the global
// concurrent-connection semaphore. The semaphore is acquired before the
// WebSocket handshake completes and released when the handler exits.
func wsHandshakeWithLimits(cfg *golangws.Config, req *http.Request, token string, trustedProxies []string) error {
	if err := validateServeToken(cfg, req, token); err != nil {
		return err
	}
	if err := checkLocalOrigin(nil, req); err != nil {
		return err
	}
	if !wsUpgradeLimiter.allow(clientIP(req, trustedProxies)) {
		return fmt.Errorf("WebSocket upgrade rate limit exceeded")
	}
	select {
	case wsConnSem <- struct{}{}:
		return nil
	default:
		return fmt.Errorf("too many concurrent WebSocket connections")
	}
}

// serveWSReal is the production library driver: it runs x/net/websocket's
// server with the given guarded callbacks. It is passed to serveWSUpgrades
// as the serve parameter (tests substitute a stub that mimics the library's
// contract, including the post-handshake failure path).
func serveWSReal(handshake func(*golangws.Config, *http.Request) error, handler func(*golangws.Conn), w http.ResponseWriter, req *http.Request) {
	(&golangws.Server{Handshake: handshake, Handler: handler}).ServeHTTP(w, req)
}

// serveWSUpgrades wraps the /ws endpoint with slot-leak protection for the
// handshake window. wsHandshakeWithLimits acquires wsConnSem inside the
// library's Handshake callback, but x/net/websocket can still fail the
// upgrade AFTER that callback returns (newServerConn → AcceptHandshake
// write error): serveWebSocket then returns without ever calling the
// Handler, and the slot — normally released by handleWS's first defer —
// would leak. maxWSConnections such failures permanently wedge /ws.
//
// The wrapper observes both sides on the single request goroutine and
// releases exactly when the handshake acquired a slot but the Handler
// never ran. When the Handler ran, handleWS owns the release.
func serveWSUpgrades(
	serve func(handshake func(*golangws.Config, *http.Request) error, handler func(*golangws.Conn), w http.ResponseWriter, req *http.Request),
	handshake func(*golangws.Config, *http.Request) error,
	handler func(*golangws.Conn),
) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		var acquired, handled bool
		guardedHandshake := func(cfg *golangws.Config, req *http.Request) error {
			err := handshake(cfg, req)
			acquired = err == nil
			return err
		}
		guardedHandler := func(conn *golangws.Conn) {
			handled = true
			handler(conn)
		}
		defer func() {
			if acquired && !handled {
				select {
				case <-wsConnSem:
				default:
				}
			}
		}()
		serve(guardedHandshake, guardedHandler, w, req)
	}
}

// requireLocalOrigin rejects cross-origin state-changing requests to the REST
// API. It is the HTTP counterpart to checkLocalOrigin.
func requireLocalOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStateChangingMethod(r.Method) {
			if err := exactLocalOrigin(r.Header.Get("Origin"), r.Host); err != nil {
				http.Error(w, "Origin not allowed", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("Vary", "Origin")
		next.ServeHTTP(w, r)
	})
}

func isStateChangingMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// requireLocalHost rejects requests whose Host header does not name a
// loopback interface. This closes DNS-rebinding attacks that point an external
// domain at 127.0.0.1 and then drive the local API from a malicious web page.
func requireLocalHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
			// Bracketed IPv6 literal without a port.
			host = host[1 : len(host)-1]
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "Host not allowed", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// validateServeTokenHTTP verifies the per-instance CSRF token on an HTTP
// request. It accepts the X-Odek-Ws-Token header like the WebSocket
// handshake, but not the WebSocket subprotocol.
func validateServeTokenHTTP(req *http.Request, token string) error {
	if token == "" {
		return fmt.Errorf("server token not configured")
	}

	// Explicit header (non-browser clients).
	if h := req.Header.Get(wsTokenHeaderName); h != "" {
		if subtle.ConstantTimeCompare([]byte(h), []byte(token)) == 1 {
			return nil
		}
	}

	return fmt.Errorf("missing or invalid server token")
}

// requireServeToken requires the per-instance CSRF token on every request.
// This blocks DNS-rebinding and cross-site driven reads of API endpoints that
// were previously unauthenticated on GET.
func requireServeToken(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := validateServeTokenHTTP(r, token); err != nil {
				http.Error(w, "Forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// presentsInstanceTokenHeader reports whether the request carries the
// per-instance CSRF token in the X-Odek-Ws-Token header. Header presentation
// is a KNOWLEDGE proof — a
// cross-origin (e.g. DNS-rebinding) page can neither read the token value
// nor set the header (the custom header triggers a CORS preflight, which
// odek does not answer). It therefore distinguishes legitimate front-ends
// (the WebUI, bodek, curl with the token URL) from a rebinding page that
// cannot supply it.
func presentsInstanceTokenHeader(r *http.Request, wsToken string) bool {
	if wsToken == "" {
		return false
	}
	h := r.Header.Get(wsTokenHeaderName)
	return h != "" && subtle.ConstantTimeCompare([]byte(h), []byte(wsToken)) == 1
}

// sessionTokenFromRequest returns the session auth token from the
// X-Session-Token header or the session_token cookie, in that order.
func sessionTokenFromRequest(r *http.Request) string {
	if t := r.Header.Get("X-Session-Token"); t != "" {
		return t
	}
	if c, err := r.Cookie("session_token"); err == nil && c.Value != "" {
		return c.Value
	}
	return ""
}

// validateSessionToken checks the provided token against the session. If the
// session has no token (legacy session created before this defense), a token is
// generated and the session is persisted. The returned string is the effective
// token (empty only when validation failed). The bool indicates success.
func validateSessionToken(store *session.Store, sess *session.Session, token string) (string, bool) {
	if sess == nil {
		return "", false
	}
	if sess.AuthToken == "" {
		if token != "" {
			// A wrong token against a legacy session is a failed match, not
			// a bootstrap: fail closed and leave the file untouched.
			return "", false
		}
		// Minting is a metadata-only update, so it cannot conflict with (or
		// break) a turn running on the session. A token minted concurrently
		// by another request is kept, not replaced.
		minted := session.GenerateAuthToken()
		saved, err := store.UpdateMeta(sess.ID, func(s *session.Session) {
			if s.AuthToken == "" {
				s.AuthToken = minted
			}
		})
		if err != nil {
			// If we cannot persist the token, still allow this request but do not
			// leak a transient token to the client.
			return "", true
		}
		sess.AuthToken = saved.AuthToken
		return sess.AuthToken, true
	}
	// Constant-time comparison so an attacker cannot recover the token byte by
	// byte via response-timing differences.
	if subtle.ConstantTimeCompare([]byte(token), []byte(sess.AuthToken)) == 1 {
		return sess.AuthToken, true
	}
	return "", false
}

// validateSessionTokenStrict is validateSessionToken for MUTATION paths
// (delete, rename/pin, cancel, job control): a legacy session with no
// stored token is minted, but the freshly minted token must actually be
// PRESENTED. The lenient variant's mint-and-pass let an instance-cookie-
// only holder act on pre-token-defense sessions (2026-09 posture review).
// Read paths keep the deliberate GET bootstrap, which RETURNS
// the minted token to the client.
func validateSessionTokenStrict(store *session.Store, sess *session.Session, token string) bool {
	if sess == nil {
		return false
	}
	if sess.AuthToken == "" {
		// A freshly minted token is random and unguessable, so a client
		// cannot present it before learning it: the strict path cannot
		// bootstrap at all. Deny the mutation without minting or writing —
		// the read-path GET bootstrap is what mints the token and returns
		// it to the client; strict calls match it afterwards.
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(sess.AuthToken)) == 1
}

// wsWriteTimeout bounds a single WebSocket frame write. A client that
// stops reading while its run streams (SIGSTOP'd process, or a token
// holder with --stream enabled) fills its TCP receive window and blocks
// Send forever; the write previously held the process-wide mutex while
// doing so, freezing every connection's writes — approval prompts and
// pongs included — until the wedged client drained (2026-08 audit). A
// var so tests can shrink it. Atomic access: tests retune it while live
// WS goroutines (including in-flight ones from earlier tests) read it
// concurrently — a plain read/write here is a data race (caught by CI).
var wsWriteTimeout atomic.Int64

var wsKeepaliveInterval atomic.Int64

func init() {
	wsWriteTimeout.Store(int64(30 * time.Second))
	wsKeepaliveInterval.Store(int64(20 * time.Second))
}

// startWSKeepalive pushes a lightweight application frame on interval so
// idle proxies do not close a socket that is waiting on a slow LLM. stop
// ends the ticker; a non-positive interval is a no-op.
func startWSKeepalive(conn *golangws.Conn, stop <-chan struct{}) {
	d := time.Duration(wsKeepaliveInterval.Load())
	if d <= 0 || conn == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(d)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				writeWSJSON(conn, map[string]any{
					"type": "keepalive",
					"t":    time.Now().UnixMilli(),
				})
			}
		}
	}()
}

// wsConnWriters gives each connection its own write lock.
// golang.org/x/net/websocket is not safe for concurrent Sends, and frames
// are written from several goroutines (agent loop callbacks, subagent
// logs, approvals, socket reader); unsynchronized writes interleave into
// torn JSON. Serialization is per connection — a slow client must not
// stall writes to other clients, which the old process-wide mutex did.
var wsConnWriters sync.Map // *golangws.Conn → *connWriteState

// wsQueueCap bounds the per-connection frame queue; wsDeltaMergeMax bounds
// the content of one coalesced delta frame.
const (
	wsQueueCap      = 256
	wsDeltaMergeMax = 64 << 10
)

// wsQueued is one frame awaiting the connection's writer. Non-delta frames
// are pre-encoded and carry a done channel their sender waits on; delta
// frames are encoded at write time so queued neighbours can be merged.
type wsQueued struct {
	payload string
	delta   string // "token_delta" / "thinking_delta", empty otherwise
	content string
	done    chan struct{}
	err     error
}

type connWriteState struct {
	mu           sync.Mutex
	dead         bool // write timed out: fast-fail all later sends on this conn
	queue        []*wsQueued
	running      bool          // writer goroutine active (possibly parked in Send)
	sendingSince time.Time     // zero unless a Send is in flight
	space        chan struct{} // closed and replaced whenever the writer pops
}

func connWriter(conn *golangws.Conn) *connWriteState {
	if v, ok := wsConnWriters.Load(conn); ok {
		return v.(*connWriteState)
	}
	w := &connWriteState{space: make(chan struct{})}
	actual, _ := wsConnWriters.LoadOrStore(conn, w)
	return actual.(*connWriteState)
}

// releaseConnWriter latches a closed connection's write state dead. The
// entry itself must stay: a parked Message.Send goroutine from a timed-out
// write may still be blocked inside the conn; deleting the entry lets the
// next connWriter create fresh live state and issue a concurrent Send on a
// *golangws.Conn that is not concurrency-safe — interleaved torn frames.
// To keep long-lived serve processes from growing without bound, a sweep
// kicks in past wsWriterStatesCap: dead entries not currently held by a
// parked sender (mutex acquirable) are dropped. A dropped conn pointer can
// only reappear via a writeWSJSON on the already-closed conn, which mints
// fresh state whose Send fails immediately on the closed socket — harmless.
const wsWriterStatesCap = 4096

func releaseConnWriter(conn *golangws.Conn) {
	if v, ok := wsConnWriters.Load(conn); ok {
		w := v.(*connWriteState)
		w.mu.Lock()
		w.markDeadLocked()
		w.mu.Unlock()
	}
	sweepConnWriters()
}

func sweepConnWriters() {
	n := 0
	wsConnWriters.Range(func(_, _ any) bool { n++; return n <= wsWriterStatesCap+1 })
	if n <= wsWriterStatesCap {
		return
	}
	wsConnWriters.Range(func(k, v any) bool {
		w := v.(*connWriteState)
		if w.mu.TryLock() {
			// A dead state whose writer is still parked in Send must stay:
			// dropping it would let a fresh state issue a concurrent Send.
			if w.dead && !w.running {
				wsConnWriters.Delete(k)
			}
			w.mu.Unlock()
		}
		return true
	})
}

// forceCloseWS expires both read and write deadlines before closing conn so
// a parked Message.Send holding x/net/websocket's internal wio mutex unblocks
// immediately instead of deadlocking inside WriteClose.
func forceCloseWS(conn *golangws.Conn) {
	if conn == nil {
		return
	}
	_ = conn.SetDeadline(time.Now())
	go func() { _ = conn.Close() }()
}

func writeWSJSON(conn *golangws.Conn, data any) {
	_ = writeWSJSONErr(conn, data)
}

func writeWSJSONErr(conn *golangws.Conn, data any) error {
	f := &wsQueued{}
	if typ, content, ok := wsDeltaFrame(data); ok {
		f.delta, f.content = typ, content
	} else {
		payload, err := json.Marshal(data)
		if err != nil {
			return err
		}
		f.payload = string(payload)
		f.done = make(chan struct{})
	}
	w := connWriter(conn)
	timeout := time.Duration(wsWriteTimeout.Load())
	if !w.enqueue(conn, f, timeout) {
		if f.done != nil {
			return fmt.Errorf("websocket write failed: connection closed or stalled")
		}
		return nil
	}
	if f.done == nil {
		return nil
	}
	// Non-delta frames keep the synchronous contract: return once written,
	// or abandon the write after the timeout.
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-f.done:
		return f.err
	case <-timer.C:
		w.timeout(conn)
		return fmt.Errorf("websocket write timed out after %s", timeout)
	}
}

// wsDeltaFrame recognises the high-rate streaming frames
// ({"type":"token_delta"|"thinking_delta","content":string} and nothing
// else), which may be coalesced under backpressure.
func wsDeltaFrame(data any) (typ, content string, ok bool) {
	m, isMap := data.(map[string]any)
	if !isMap || len(m) != 2 {
		return "", "", false
	}
	typ, _ = m["type"].(string)
	content, cok := m["content"].(string)
	if !cok || (typ != "token_delta" && typ != "thinking_delta") {
		return "", "", false
	}
	return typ, content, true
}

// enqueue appends f to the connection's bounded queue. It returns false when
// the frame was not appended (dead connection, merged into a queued delta, or
// not queued within the write timeout). A full queue first tries to merge a
// delta into an unsent delta of the same type at the tail; only otherwise
// does the producer wait for room.
func (w *connWriteState) enqueue(conn *golangws.Conn, f *wsQueued, timeout time.Duration) bool {
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	w.mu.Lock()
	for {
		if w.dead {
			w.mu.Unlock()
			return false
		}
		if !w.sendingSince.IsZero() && time.Since(w.sendingSince) > timeout {
			w.stuckLocked(conn)
			w.mu.Unlock()
			return false
		}
		if len(w.queue) < wsQueueCap {
			break
		}
		if f.delta != "" {
			if tail := w.queue[len(w.queue)-1]; tail.delta == f.delta && len(tail.content)+len(f.content) <= wsDeltaMergeMax {
				tail.content += f.content
				w.mu.Unlock()
				return false
			}
		}
		space := w.space
		w.mu.Unlock()
		if timer == nil {
			timer = time.NewTimer(timeout)
		}
		select {
		case <-space:
			// The writer made progress: a slow but reading client is not
			// dead, so the deadline measures stalls, not queue depth.
			timer.Reset(timeout)
			w.mu.Lock()
		case <-timer.C:
			w.timeout(conn)
			return false
		}
	}
	w.queue = append(w.queue, f)
	if !w.running {
		w.running = true
		go w.run(conn)
	}
	w.mu.Unlock()
	return true
}

// timeout abandons a connection whose client stopped reading: it is latched
// dead (later sends fast-fail) and torn down best-effort. The Close is
// asynchronous because x/net/websocket's Close writes a close frame through
// the same internal write lock a stuck sender holds — a synchronous call
// would deadlock the watchdog. If the client never drains, the parked sender
// and Close goroutines leak — bounded by maxWSConnections and cleaned up
// when the socket eventually errors out.
func (w *connWriteState) timeout(conn *golangws.Conn) {
	w.mu.Lock()
	w.stuckLocked(conn)
	w.mu.Unlock()
}

func (w *connWriteState) stuckLocked(conn *golangws.Conn) {
	if w.markDeadLocked() {
		forceCloseWS(conn)
	}
}

// markDeadLocked latches the connection dead, releasing every queued writer.
// It reports whether this call made the transition.
func (w *connWriteState) markDeadLocked() bool {
	if w.dead {
		return false
	}
	w.dead = true
	for _, q := range w.queue {
		if q.done != nil {
			q.err = fmt.Errorf("websocket connection closed")
			close(q.done)
		}
	}
	w.queue = nil
	w.broadcastSpaceLocked()
	return true
}

func (w *connWriteState) broadcastSpaceLocked() {
	if w.space != nil {
		close(w.space)
	}
	w.space = make(chan struct{})
}

// run is the single writer for a connection: it drains the queue in order
// and exits when the queue is empty or the connection is dead, so an idle
// connection holds no goroutine.
func (w *connWriteState) run(conn *golangws.Conn) {
	for {
		w.mu.Lock()
		if w.dead || len(w.queue) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		f := w.queue[0]
		w.queue[0] = nil
		w.queue = w.queue[1:]
		w.broadcastSpaceLocked()
		w.sendingSince = time.Now()
		payload := f.payload
		if f.delta != "" {
			b, _ := json.Marshal(map[string]any{"type": f.delta, "content": f.content})
			payload = string(b)
		}
		w.mu.Unlock()

		timeout := time.Duration(wsWriteTimeout.Load())
		if timeout > 0 {
			_ = conn.SetWriteDeadline(time.Now().Add(timeout))
		}
		sendErr := golangws.Message.Send(conn, payload)

		w.mu.Lock()
		w.sendingSince = time.Time{}
		if sendErr != nil {
			w.stuckLocked(conn)
		}
		w.mu.Unlock()
		if f.done != nil {
			f.err = sendErr
			close(f.done)
		}
	}
}

func writeWSError(conn *golangws.Conn, msg string) {
	writeWSJSON(conn, map[string]string{"type": "error", "message": msg})
}

// writeWSRefusal answers a control message the server will not apply (a
// cancel or subagent_cancel with a missing or unknown session, a wrong token
// or no task) with an error frame whose refused field names that message
// type. A refused subagent_cancel passes the task it named as taskID, so the
// client can take back that card's stop; "" adds no task_id. A refusal
// belongs to no turn: the run it targeted, if any, goes on, and the client
// can offer the stop again.
func writeWSRefusal(conn *golangws.Conn, msgType, msg, taskID string) {
	frame := map[string]string{"type": "error", "message": msg, "refused": msgType}
	if taskID != "" {
		frame["task_id"] = taskID
	}
	writeWSJSON(conn, frame)
}

// writeWSSessionNewRejected refuses a session_new the connection could not
// queue. The connection stays attached to its current session; the typed frame
// lets the client stop waiting for session_new_ok and retry.
func writeWSSessionNewRejected(conn *golangws.Conn) {
	writeWSJSON(conn, map[string]string{"type": "session_new_rejected", "message": "busy: session_new dropped (queue full)"})
}

// applyServeThinking applies a per-prompt thinking override. Empty/omitted
// means inherit — the agent's current (startup / last explicit) level stays.
// Unknown values are rejected so a typo cannot silently wipe the default.
func applyServeThinking(agent *odek.Agent, raw string) error {
	canon, apply, err := resolveServeThinking(raw)
	if err != nil {
		return err
	}
	if apply {
		agent.SwitchThinking(canon)
	}
	return nil
}

func resolveServeThinking(raw string) (canonical string, apply bool, err error) {
	if strings.TrimSpace(raw) == "" {
		return "", false, nil
	}
	canon, ok := config.NormalizeThinking(raw)
	if !ok {
		return "", false, fmt.Errorf("invalid thinking %q: want disabled, low, medium, or high", raw)
	}
	return canon, true, nil
}

// sendError emits an error event through a generic send sink (used by the
// headless run path, which has no socket).
// maxSubagentRelayDataBytes caps the data field of a subagent_log WS
// message after redaction. Child tool results are routinely larger (and
// model-controlled); the UI needs a status line, not the payload.
const maxSubagentRelayDataBytes = 8 << 10 // 8 KiB

// newSubagentLogRelay converts raw sub-agent NDJSON lines into redacted,
// size-capped, task-correlated WS messages (sub-agent telemetry step 0:
// child stdout is model-controlled content — it must never reach a browser
// unredacted; loop.go tool_result data is raw tool output).
func newSubagentLogRelay(send func(v any) error) func(taskIdx int, taskID string, line string) {
	return func(taskIdx int, taskID string, line string) {
		var event struct {
			Type   string `json:"type"`
			Name   string `json:"name,omitempty"`
			Data   string `json:"data,omitempty"`
			TaskID string `json:"task_id,omitempty"`
			Status string `json:"status,omitempty"`
			Step   any    `json:"step,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			return // malformed/partial line from a killed child — drop
		}
		data := redact.RedactSecrets(event.Data)
		if len(data) > maxSubagentRelayDataBytes {
			const truncSuffix = " …[truncated]"
			cut := maxSubagentRelayDataBytes - len(truncSuffix)
			if cut < 0 {
				cut = 0
			}
			data = data[:cut] + truncSuffix
		}
		if taskID == "" {
			taskID = event.TaskID
		}
		msg := map[string]any{
			"type":     "subagent_log",
			"task_idx": taskIdx,
			"task_id":  taskID,
			"event":    event.Type,
		}
		if event.Name != "" {
			msg["name"] = event.Name
		}
		if data != "" {
			msg["data"] = data
		}
		if event.Status != "" {
			msg["status"] = event.Status
		}
		if event.Step != nil {
			msg["step"] = event.Step
		}
		_ = send(msg)
	}
}

func sendError(send func(map[string]any), msg string) {
	diagnostics.Warning("serve", "request_rejected", nil)
	send(map[string]any{"type": "error", "message": msg})
}

// ── API Handlers ───────────────────────────────────────────────────────

func handleResourceSearch(reg *resource.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 10
		}
		// Registry.Search also enforces a global maximum; this explicit cap
		// keeps the HTTP handler's contract obvious and prevents huge JSON
		// responses even if a caller bypasses the UI.
		const maxResourceLimit = 100
		if limit > maxResourceLimit {
			limit = maxResourceLimit
		}

		results, err := reg.Search(r.Context(), q, limit)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if results == nil {
			results = []resource.Resource{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(results)
	}
}

// sessionDetailView returns the copy of sess that GET and POST
// /api/sessions/{id} send to the client. It leaves out all of the
// untrusted-span gate state: taint_spans, taint_overflow (about 175 KB of
// base64 once a span was dropped), taint_background and taint_coverage. The
// runtime reseeds the gate from the session file, and no client reads any of
// them. The stored session is never modified, and the session file and the
// JSON export (the raw record) keep every field.
func sessionDetailView(sess *session.Session) *session.Session {
	view := *sess
	view.SetTaintState(session.TaintState{})
	return &view
}

// maxSessionTitleRunes bounds a title: it is carried by index.json and every
// session listing row, like the titles new sessions get.
const maxSessionTitleRunes = 200

func handleSessionByID(store *session.Store, trustedProxies []string, wsToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/recovery") {
			handleRecovery(store, trustedProxies)(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/sessions/")
		// /api/sessions/{id}/export — transcript download (md|json). Shares
		// the GET auth path below (rate limit + session token).
		// /export is a GET-only surface: the suffix is stripped for GET
		// requests only, mirroring the /plan guard below. Stripping it for
		// every method let DELETE /api/sessions/{id}/export fall through to
		// the base-session delete (destroying the session through a
		// read-only route) and POST .../export rename it.
		exportFormat := ""
		if r.Method == http.MethodGet && strings.HasSuffix(id, "/export") {
			id = strings.TrimSuffix(id, "/export")
			exportFormat = r.URL.Query().Get("format")
		}
		// /api/sessions/{id}/plan — read-only structured plan view. The
		// suffix is stripped for GET only: a non-GET request must not fall
		// through to the base-session handlers (POST would otherwise rename
		// the session through the plan URL). The plan surface is strictly
		// read-only.
		planView := false
		if r.Method == http.MethodGet && strings.HasSuffix(id, "/plan") {
			id = strings.TrimSuffix(id, "/plan")
			planView = true
		}
		if id == "" {
			http.Error(w, "missing session id", http.StatusBadRequest)
			return
		}

		switch r.Method {
		case http.MethodGet:
			// Rate-limit session detail lookups per IP to slow brute-force
			// enumeration of the 128-bit ID space. The limiter only gates
			// *rejected* requests: a caller presenting a valid per-session
			// token is the legitimate owner (the WebUI Now panel polls
			// these endpoints every 1-3s and would otherwise exhaust the
			// budget alone). Rejects - unknown id or bad token - still
			// burn budget.
			rejectWithLimit := func(code int, msg string) {
				if !sessionLookupLimiter.allow(clientIP(r, trustedProxies)) {
					http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
					return
				}
				http.Error(w, msg, code)
			}
			sess, err := store.Load(id)
			if err != nil {
				rejectWithLimit(http.StatusNotFound, "session not found")
				return
			}
			token := sessionTokenFromRequest(r)
			effectiveToken, ok := validateSessionToken(store, sess, token)
			if !ok && presentsInstanceTokenHeader(r, wsToken) {
				// Bootstrap the session token for callers that prove
				// knowledge of the per-instance CSRF token via the
				// X-Odek-Ws-Token header. Without this, sessions created by
				// one front-end (e.g. bodek, or a WebUI in another browser
				// profile) can never be loaded by another: the per-session
				// token only reaches the client that created the session,
				// and the legacy bootstrap only covers sessions that have
				// no token at all.
				// Bootstrap requests still pay limiter budget: instance
				// tokens are weaker secrets than per-session tokens, and
				// this is a one-shot path (the client stores the returned
				// session token) — legitimate clients never churn it.
				// The bootstrap is mint-only: it returns the session token
				// header with a minimal body, never the transcript itself —
				// the weaker instance token must not yield session contents.
				// Callers re-fetch the detail with the minted per-session
				// token (the WebUI's ensureSessionToken already follows this
				// two-step flow).
				if !sessionLookupLimiter.allow(clientIP(r, trustedProxies)) {
					http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
					return
				}
				// Legacy tokenless session presented with a stale/wrong token:
				// mint and persist a token now so bootstrap always yields a
				// usable X-Session-Token header (never bootstrapped:true with no token).
				if sess.AuthToken == "" {
					if minted, mintedOK := validateSessionToken(store, sess, ""); mintedOK && minted != "" {
						sess.AuthToken = minted
					} else {
						http.Error(w, "failed to mint session token", http.StatusInternalServerError)
						return
					}
				}
				// Export and plan views are explicit operator-initiated
				// downloads that authenticate with the instance token header
				// in the browser; they stay reachable on the bootstrap path.
				// The base detail response is mint-only.
				if strings.HasSuffix(r.URL.Path, "/export") {
					w.Header().Set("X-Session-Token", sess.AuthToken)
					handleSessionExport(sess, exportFormat, w)
					return
				}
				if planView {
					w.Header().Set("X-Session-Token", sess.AuthToken)
					handleSessionPlan(sess, w)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Session-Token", sess.AuthToken)
				writeAPIJSON(w, http.StatusOK, map[string]any{"session_id": sess.ID, "bootstrapped": true})
				return
			}
			if !ok {
				rejectWithLimit(http.StatusUnauthorized, "invalid session token")
				return
			}
			if strings.HasSuffix(r.URL.Path, "/export") {
				handleSessionExport(sess, exportFormat, w)
				return
			}
			if planView {
				handleSessionPlan(sess, w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if effectiveToken != "" {
				w.Header().Set("X-Session-Token", effectiveToken)
			}
			json.NewEncoder(w).Encode(sessionDetailView(sess))

		case http.MethodDelete:
			sess, err := store.Load(id)
			if err != nil {
				rejectSessionLookup(w, r, trustedProxies, http.StatusNotFound, "session not found")
				return
			}
			token := sessionTokenFromRequest(r)
			if !validateSessionTokenStrict(store, sess, token) {
				rejectSessionLookup(w, r, trustedProxies, http.StatusUnauthorized, "invalid session token")
				return
			}
			if err := store.Delete(id); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			danger.ForgetReadLedger(id)
			w.WriteHeader(http.StatusNoContent)

		case http.MethodPost:
			// Rename and/or pin a session. Pointer fields distinguish
			// "absent" from explicit false so each may be sent alone.
			var body struct {
				Name   *string `json:"name"`
				Pinned *bool   `json:"pinned"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if body.Name == nil && body.Pinned == nil {
				http.Error(w, "nothing to update (name or pinned required)", http.StatusBadRequest)
				return
			}
			if body.Name != nil && len([]rune(*body.Name)) > maxSessionTitleRunes {
				http.Error(w, fmt.Sprintf("name too long (max %d characters)", maxSessionTitleRunes), http.StatusBadRequest)
				return
			}
			sess, err := store.Load(id)
			if err != nil {
				rejectSessionLookup(w, r, trustedProxies, http.StatusNotFound, "session not found")
				return
			}
			token := sessionTokenFromRequest(r)
			if !validateSessionTokenStrict(store, sess, token) {
				rejectSessionLookup(w, r, trustedProxies, http.StatusUnauthorized, "invalid session token")
				return
			}
			// A metadata-only update: it leaves the transcript revision alone,
			// so a turn running on this session keeps checkpointing (and its
			// saves adopt the new title/pin). A failed save (disk full,
			// permissions) must not be reported as success: the client would
			// show a rename or pin that is lost on reload.
			sess, err = store.UpdateMeta(id, func(s *session.Session) {
				if body.Name != nil {
					s.Task = *body.Name
				}
				if body.Pinned != nil {
					s.Pinned = *body.Pinned
				}
			})
			if err != nil {
				http.Error(w, "failed to save session", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(sessionDetailView(sess))

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// clientIP returns a best-effort client identifier for rate limiting.
// X-Forwarded-For / X-Real-Ip headers are only honored when the direct remote
// address is in trustedProxies. An empty trustedProxies list means headers are
// ignored even from loopback, closing the X-Forwarded-For spoofing bypass.
func clientIP(r *http.Request, trustedProxies []string) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	canonHost := host
	if ip := net.ParseIP(host); ip != nil {
		canonHost = ip.String()
	}
	if isTrustedProxy(canonHost, trustedProxies) {
		if fwds := r.Header.Values("X-Forwarded-For"); len(fwds) > 0 {
			// Walk X-Forwarded-For right-to-left past trusted proxies so multi-hop
			// proxy chains resolve the actual client IP rather than an upstream
			// proxy, while earlier client-supplied entries before the first
			// untrusted hop remain ignored. XFF presence wins even if empty:
			// never fall back to X-Real-Ip when any XFF header is present.
			parts := strings.Split(strings.Join(fwds, ","), ",")
			for i := len(parts) - 1; i >= 0; i-- {
				candidate := strings.TrimSpace(parts[i])
				ip := net.ParseIP(candidate)
				if ip == nil {
					return canonHost
				}
				canon := ip.String()
				if i > 0 && isTrustedProxy(canon, trustedProxies) {
					continue
				}
				return canon
			}
			return canonHost
		}
		if real := strings.TrimSpace(r.Header.Get("X-Real-Ip")); real != "" {
			if ip := net.ParseIP(real); ip != nil {
				return ip.String()
			}
		}
	}
	return canonHost
}

// isTrustedProxy reports whether host is in the trusted proxy list. Entries may
// be exact IPs or CIDR ranges. Single IPs are compared with net.IP.Equal so
// IPv4-mapped IPv6 and non-canonical IPv6 spellings match reliably.
func isTrustedProxy(host string, trusted []string) bool {
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	for _, entry := range trusted {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == host {
			return true
		}
		if ip != nil {
			if entryIP := net.ParseIP(entry); entryIP != nil && entryIP.Equal(ip) {
				return true
			}
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(ip) {
				return true
			}
		}
	}
	return false
}

// listedModel is one provider-reported id for the /api/models picker.
type listedModel struct {
	ID            string
	DisplayName   string
	ContextWindow int
}

// modelLister fetches the provider catalog. Nil means configured-only
// (tests, or ListModels unavailable).
type modelLister func(ctx context.Context) ([]listedModel, error)

const maxListedModels = 256

// newServeModelLister lists models from the bound provider and caches a
// successful catalog for the process lifetime (5s bound per attempt). A
// transient failure is not latched permanently: subsequent requests retry
// after a short cooldown while returning the configured model in the meantime.
func newServeModelLister(resolved config.ResolvedConfig) modelLister {
	const retryCooldown = 15 * time.Second
	var (
		mu          sync.Mutex
		fetched     bool
		lastAttempt time.Time
		cached      []listedModel
	)
	return func(context.Context) ([]listedModel, error) {
		mu.Lock()
		defer mu.Unlock()
		if fetched || (!lastAttempt.IsZero() && time.Since(lastAttempt) < retryCooldown) {
			return cached, nil
		}
		lastAttempt = time.Now()
		s, err := llmclient.NewSDK(llmclient.Options{
			Provider:  resolved.Provider,
			Model:     resolved.Model,
			APIKey:    resolved.APIKey,
			BaseURL:   resolved.BaseURL,
			Providers: resolved.ProviderOverrides(),
		})
		if err != nil {
			return nil, nil
		}
		id := resolved.Provider
		if id == "" {
			id = "deepseek"
		}
		p, err := s.Provider(id)
		if err != nil {
			return nil, nil
		}
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		models, err := p.ListModels(cctx)
		if err != nil {
			return nil, nil
		}
		fetched = true
		cached = nil
		for _, m := range models {
			if m.ID == "" {
				continue
			}
			cached = append(cached, listedModel{
				ID:            m.ID,
				DisplayName:   m.DisplayName,
				ContextWindow: m.ContextWindow,
			})
		}
		return cached, nil
	}
}

type modelEntry struct {
	ID          string `json:"id"`
	MaxContext  int    `json:"max_context"`
	Description string `json:"description,omitempty"`
	Current     bool   `json:"current,omitempty"`
}

func modelListEntry(id, display string, maxCtx int, current bool) modelEntry {
	if display == "" {
		display = id
	}
	e := modelEntry{ID: id, MaxContext: maxCtx, Description: display, Current: current}
	if maxCtx > 0 {
		e.Description = fmt.Sprintf("%s — %s ctx", display, contextSizeLabel(maxCtx))
	}
	return e
}

// contextSizeLabel renders a context window the way providers advertise it:
// decimal windows in thousands or millions (128000 → 128K, 1000000 → 1M),
// power-of-two windows in binary units (131072 → 128K, 1048576 → 1M), and
// anything else rounded to the nearest thousand.
func contextSizeLabel(n int) string {
	switch {
	case n%1_000_000 == 0:
		return strconv.Itoa(n/1_000_000) + "M"
	case n%1000 == 0:
		return strconv.Itoa(n/1000) + "K"
	case n%(1<<20) == 0:
		return strconv.Itoa(n>>20) + "M"
	case n%1024 == 0:
		return strconv.Itoa(n/1024) + "K"
	case n >= 1000:
		return strconv.Itoa((n+500)/1000) + "K"
	default:
		return strconv.Itoa(n)
	}
}

// availableModels is the model picker: the provider's catalog, its shortcuts
// and the configured model, which comes first.
func availableModels(ctx context.Context, configuredModel string, list modelLister, provider string) []modelEntry {
	byID := make(map[string]modelEntry)
	if provider == "deepseek" || provider == "" {
		for _, id := range []string{"deepseek-flash", "deepseek-pro"} {
			byID[id] = modelListEntry(id, id, llmclient.LastResortContext(id), id == configuredModel)
		}
	}
	if list != nil {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if found, err := list(ctx); err == nil {
			for _, m := range found {
				if m.ID == "" {
					continue
				}
				maxCtx := m.ContextWindow
				if maxCtx <= 0 {
					maxCtx = llmclient.LastResortContext(m.ID)
				}
				byID[m.ID] = modelListEntry(m.ID, m.DisplayName, maxCtx, m.ID == configuredModel)
			}
		}
	}
	if configuredModel != "" {
		if existing, ok := byID[configuredModel]; ok {
			existing.Current = true
			byID[configuredModel] = existing
		} else {
			byID[configuredModel] = modelListEntry(configuredModel, configuredModel, llmclient.LastResortContext(configuredModel), true)
		}
	}
	models := make([]modelEntry, 0, len(byID))
	for _, e := range byID {
		models = append(models, e)
	}
	sort.Slice(models, func(i, j int) bool {
		if models[i].Current != models[j].Current {
			return models[i].Current
		}
		return models[i].ID < models[j].ID
	})
	if len(models) > maxListedModels {
		models = models[:maxListedModels]
	}
	return models
}

// handleModelList is GET /api/models. The payload is the provider's
// ListModels catalog (when the lister is set), provider shortcuts, and the configured model,
// marked current. /api/profiles is retired — this is the picker source.
func handleModelList(configuredModel string, list modelLister, provider string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		models := availableModels(r.Context(), configuredModel, list, provider)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(models)
	}
}

// handleLimits returns the execution-budget configuration resolved at server
// start plus the effective per-million token prices for the configured model
// (Limits.ResolvePrices). Clients rendering session costs use
// effective_prices directly; limits.model_prices lets them price other
// models. When no prices are configured, effective_prices is 0/0 — clients
// should treat that as "costs unavailable". The payload is built by
// buildLimitsView (introspect.go); the config_view tool renders the same
// map, pinned equal by TestRESTLimitsMatchesSharedBuilder.
func handleLimits(configuredModel string, limits budget.Limits) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, buildLimitsView(configuredModel, limits))
	}
}

// handleCancel cancels the running prompt for the requested session.
// POST /api/cancel?session_id=<id> — cancels the agent execution scoped to
// that session. Requiring the session ID prevents one connection from
// cancelling another connection's prompt.
//
// Returns 200 with {"session_id", "idle"} mirroring the WS cancel contract:
// idle=false means a live prompt was found and cancelled, idle=true means
// nothing was running. The old unconditional 204 hid misses from API
// clients (asymmetric with WS/runs, which both report idle), which masked
// exactly the dropped-cancel bugs this endpoint exists to expose.
func handleCancel(store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		sessionID := r.URL.Query().Get("session_id")
		if sessionID == "" {
			http.Error(w, "missing session_id", http.StatusBadRequest)
			return
		}

		sess, err := store.Load(sessionID)
		if err != nil {
			rejectSessionLookup(w, r, sessionScopedProxies, http.StatusNotFound, "session not found")
			return
		}
		if !validateSessionTokenStrict(store, sess, sessionTokenFromRequest(r)) {
			rejectSessionLookup(w, r, sessionScopedProxies, http.StatusUnauthorized, "invalid session token")
			return
		}

		// cancelPrompt fires the registered entry — context cancel plus the
		// approver interrupt (approval waits are ctx-blind, see handleWS).
		idle := !cancelPrompt(sessionID)
		writeAPIJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "idle": idle})
	}
}

// ── Static Handler ─────────────────────────────────────────────────────

// staticFiles maps URL paths to embedded file paths and their content types.
var staticFiles = map[string][2]string{
	"/":          {"ui/index.html", "text/html; charset=utf-8"},
	"/style.css": {"ui/style.css", "text/css; charset=utf-8"},
	"/app.js":    {"ui/app.js", "application/javascript; charset=utf-8"},
	// Self-hosted fonts so the UI works offline and does not depend on
	// any font CDN. Space Grotesk: variable weight 300–700; Geist: 100–900.
	"/fonts/space-grotesk.woff2":       {"ui/fonts/space-grotesk.woff2", "font/woff2"},
	"/fonts/space-grotesk-LICENSE.txt": {"ui/fonts/space-grotesk-LICENSE.txt", "text/plain; charset=utf-8"},
	"/fonts/geist.woff2":               {"ui/fonts/geist.woff2", "font/woff2"},
	"/fonts/geist-mono.woff2":          {"ui/fonts/geist-mono.woff2", "font/woff2"},
	"/fonts/geist-LICENSE.txt":         {"ui/fonts/geist-LICENSE.txt", "text/plain; charset=utf-8"},
}

// staticETagComputes counts SHA-256 ETag computations (observable in tests:
// each asset variant is hashed once per handler, not once per request).
var staticETagComputes atomic.Int64

// staticETags memoises strong ETags per asset variant. The embedded UI is
// immutable at runtime, and the only per-request variation of an asset's
// bytes is the index.html token substitution, which has a fixed number of
// outcomes per handler (token present, or empty).
type staticETags struct {
	mu sync.Mutex
	m  map[string]string
}

func (c *staticETags) get(key string, data []byte) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[key]; ok {
		return e
	}
	staticETagComputes.Add(1)
	e := `"` + fmt.Sprintf("%x", sha256.Sum256(data)) + `"`
	if c.m == nil {
		c.m = make(map[string]string)
	}
	c.m[key] = e
	return e
}

func handleStatic(wsToken string) http.HandlerFunc {
	etags := &staticETags{}
	return func(w http.ResponseWriter, r *http.Request) {
		// Browsers auto-request favicon.ico — serve a minimal SVG inline.
		if r.URL.Path == "/favicon.ico" {
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><text y="14" font-size="14">⚡</text></svg>`))
			return
		}
		entry, ok := staticFiles[r.URL.Path]
		if !ok && strings.HasPrefix(r.URL.Path, "/js/") {
			// ES modules under /js/ are served from the embedded ui/js
			// directory. Sanitize to a flat .js file name so path traversal
			// is impossible.
			name := strings.TrimPrefix(r.URL.Path, "/js/")
			if name != "" && !strings.Contains(name, "..") &&
				!strings.ContainsAny(name, "/\\") && strings.HasSuffix(name, ".js") &&
				!strings.HasSuffix(name, ".test.js") {
				entry = [2]string{"ui/js/" + name, "application/javascript; charset=utf-8"}
				ok = true
			}
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		data, err := uiFS.ReadFile(entry[0])
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}

		// The HTML entry point only receives the per-instance CSRF token when
		// the request presents the token in the `?token=` query parameter. This
		// prevents a network attacker from retrieving the token with a simple
		// `GET /`. The token is delivered in a meta tag (read by the page, kept in
		// origin-scoped storage and sent as a header or WebSocket subprotocol).
		variant := ""
		if r.URL.Path == "/" && wsToken != "" {
			variant = "#empty"
			authed := false
			// Constant-time, like every other comparison in this file: this
			// is the one endpoint that hands the token to a page.
			if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(wsToken)) == 1 {
				// Cookies are host-scoped, not port-scoped, so the token is
				// never stored in one: the page keeps it in origin-scoped
				// browser storage instead. Expire a cookie minted by an
				// earlier version.
				http.SetCookie(w, &http.Cookie{
					Name:     wsTokenCookieName,
					Value:    "",
					Path:     "/",
					MaxAge:   -1,
					SameSite: http.SameSiteStrictMode,
					HttpOnly: true,
					Secure:   true,
				})
				data = []byte(strings.Replace(string(data), "{{ODEK_WS_TOKEN}}", wsToken, 1))
				w.Header().Set("Cache-Control", "no-store")
				authed = true
				variant = "#token"
			}
			if !authed {
				// No valid token in the URL: serve the UI but leave
				// the meta tag empty so the browser cannot connect until the
				// user uses the token URL printed to the console.
				data = []byte(strings.Replace(string(data), "{{ODEK_WS_TOKEN}}", "", 1))
			}
		}

		w.Header().Set("Content-Type", entry[1])
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		// Assets are content-addressed by a strong ETag with
		// must-revalidate semantics: a browser tab left open across an
		// odek upgrade revalidates, gets a 304 when the file is unchanged,
		// and picks up the new UI the moment it differs — no heuristic
		// caching serving a stale frontend after `odek upgrade`.
		etag := etags.get(entry[0]+variant, data)
		w.Header().Set("ETag", etag)
		// The token-bearing index.html keeps its stricter no-store policy
		// (set above) — only plain assets get the revalidate contract.
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache, must-revalidate")
		}
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		// Strict CSP: no inline scripts (all handlers are addEventListener /
		// delegation), styles only from self + the few style="" attributes in
		// index.html. frame-ancestors replaces the old standalone CSP line.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; frame-src blob:; object-src 'none'; font-src 'self'; connect-src 'self' ws: wss:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Write(data)
	}
}

// ── Helpers ────────────────────────────────────────────────────────────

func makeSessionMessageStrings(sess *session.Session) []string {
	msgs := sess.GetMessages()
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.Role+": "+m.Content)
	}
	return out
}

// serveDisplayAddr returns the host:port a local browser should use for the
// listener: an unspecified bind address becomes the loopback address the
// server's Host and Origin checks accept.
func serveDisplayAddr(a net.Addr) string {
	if ta, ok := a.(*net.TCPAddr); ok && ta.IP.IsUnspecified() {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(ta.Port))
	}
	return a.String()
}

// serveNonLoopbackHostNote explains why the printed URL does not work from a
// browser for a bind to one specific non-loopback address: the server accepts
// only loopback Host and Origin values. It returns "" for loopback and
// wildcard binds, whose printed URL already names 127.0.0.1.
func serveNonLoopbackHostNote(a net.Addr) string {
	ta, ok := a.(*net.TCPAddr)
	if !ok || ta.IP.IsLoopback() || ta.IP.IsUnspecified() {
		return ""
	}
	return "The URL above is served on " + a.String() + " but the server accepts only loopback Host/Origin values: " +
		"opening it directly answers 403 \"Host not allowed\". Reach it through a proxy or tunnel that presents a localhost Host and Origin."
}

// browserOpenerDirs are the system directories openInBrowser searches for a
// browser opener. Only these absolute locations are used: never PATH and never
// the current directory (the possibly untrusted workspace). Only root-owned
// system directories are listed, never user-writable ones like Homebrew prefixes.
var browserOpenerDirs = []string{"/usr/bin", "/bin"}

// browserOpenerNames lists the openers to try, preferred first for the host OS.
func browserOpenerNames() []string {
	if runtime.GOOS == "darwin" {
		return []string{"open"}
	}
	return []string{"xdg-open", "gnome-open"}
}

// findBrowserOpener returns the absolute path of the first regular executable
// opener found in a trusted directory, or "" when none exists.
func findBrowserOpener() string {
	for _, name := range browserOpenerNames() {
		for _, dir := range browserOpenerDirs {
			p := filepath.Join(dir, name)
			if !filepath.IsAbs(p) {
				continue
			}
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
				return p
			}
		}
	}
	return ""
}

// openInBrowser launches the system browser opener on url. The opener is
// started by absolute path from a trusted directory with a neutral working
// directory, so a binary planted in the workspace is never executed.
func openInBrowser(url string) {
	p := findBrowserOpener()
	if p == "" {
		return
	}
	cmd := exec.Command(p, url)
	cmd.Dir = "/"
	if err := cmd.Start(); err != nil {
		return
	}
	go func() { _ = cmd.Wait() }()
}

// isLoopbackAddr reports whether a TCP listener is bound to a loopback
// address. Unix sockets and non-TCP listeners are treated as non-loopback
// (fail safe) because we cannot reason about their exposure.
func isLoopbackAddr(a net.Addr) bool {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return false
	}
	return ta.IP.IsLoopback()
}

// serveAuditBinder routes ingest records to a session's audit log. The session
// id may be bound after the recorder is installed (new conversations), and
// records are dropped for sessions that no longer exist.
type serveAuditBinder struct {
	store    *session.AuditStore
	mu       sync.Mutex
	id       string
	turn     int
	pending  [][2]string
	pendingB int // bytes held in pending
	dropped  int // ingests dropped because pending was full
	// pendingEsc holds untrusted-args escalations recorded before the id
	// is bound (bounded like pending).
	pendingEsc []loop.TaintEscalation
}

// escalation records an untrusted-args escalation, holding it until the
// session id is bound.
func (b *serveAuditBinder) escalation(e loop.TaintEscalation) {
	b.mu.Lock()
	id, turn := b.id, b.turn
	if id == "" {
		if len(b.pendingEsc) < 1024 {
			b.pendingEsc = append(b.pendingEsc, e)
		}
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	_ = b.store.RecordEscalation(id, auditEscalation(turn, e))
}

// serveAuditPendingMaxBytes bounds the ingests held before a new session's id
// exists; the rest are dropped and counted in a marker ingest.
const serveAuditPendingMaxBytes = 4 << 20

func (b *serveAuditBinder) ingest(source, content string) {
	b.mu.Lock()
	id, turn := b.id, b.turn
	if id == "" {
		if len(b.pending) < 1024 && b.pendingB+len(source)+len(content) <= serveAuditPendingMaxBytes {
			b.pending = append(b.pending, [2]string{source, content})
			b.pendingB += len(source) + len(content)
		} else {
			b.dropped++
		}
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	_ = b.store.RecordIngest(id, turn, source, content)
}

func (b *serveAuditBinder) bind(id string, turn int) {
	b.mu.Lock()
	b.id, b.turn = id, turn
	pending, dropped, pendingEsc := b.pending, b.dropped, b.pendingEsc
	b.pending, b.pendingB, b.dropped, b.pendingEsc = nil, 0, 0, nil
	b.mu.Unlock()
	for _, p := range pending {
		_ = b.store.RecordIngest(id, turn, p[0], p[1])
	}
	for _, e := range pendingEsc {
		_ = b.store.RecordEscalation(id, auditEscalation(turn, e))
	}
	if dropped > 0 {
		_ = b.store.RecordIngest(id, turn, fmt.Sprintf("audit:dropped_ingests:%d", dropped), "")
	}
}

// sessionTitle is what a session is called after its first prompt. Secrets go
// before the cut: a truncated key is too short to be recognised later.
func sessionTitle(prompt string) string { return shorten(redact.RedactSecrets(prompt), 60) }
