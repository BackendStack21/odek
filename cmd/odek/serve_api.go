package main

// serve_api.go — REST management endpoints for `odek serve`:
//
//   GET  /api/health                        server info (version, uptime, model, …)
//   GET  /api/sessions?limit=&offset=&q=    session list w/ pagination + search
//   GET  /api/sessions/{id}/export?format=  transcript export (md | json)
//   GET  /api/sessions/{id}/plan            read-only structured plan view
//   GET  /api/memory                        facts + pending-review episodes
//   POST /api/memory/facts                  add a fact          {target, content}
//   DEL  /api/memory/facts                  remove a fact       {target, old_text}
//   POST /api/memory/episodes/promote       promote an episode  {session_id}
//   POST /api/memory/episodes/discard       discard an episode  {session_id}
//   GET  /api/skills                        skill listing (source, provenance)
//   GET  /api/tools                         tool registry + filter state
//   GET  /api/models                        provider ListModels + configured model
//
// Every handler is mounted behind the apiAuth wrapper in serveCmd (per-instance
// CSRF token + loopback Host + local-origin on mutations), so anything here is
// reachable only by the operator who holds the token URL. Session-scoped reads
// (export) additionally require the session auth token, mirroring
// handleSessionByID. The agent itself cannot reach these endpoints: its
// browser/http tools refuse loopback via the SSRF dial guard and it never sees
// the instance token — which keeps the human gates (episode promotion, fact
// edits) human.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BackendStack21/odek"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/llmclient"
	"github.com/BackendStack21/odek/internal/loop"
	"github.com/BackendStack21/odek/internal/memory"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/skills"
)

// serveState carries the immutable server metadata shared by the management
// endpoints: process start time and the resolved configuration snapshot taken
// when the listener was created.
type serveState struct {
	startedAt time.Time
	resolved  config.ResolvedConfig
}

// serveWSConnections counts live handleWS goroutines for /api/health and the
// pong info payload. Incremented in handleWS, decremented on exit.
var serveWSConnections int64

// maxSessionListLimit caps the ?limit= parameter on GET /api/sessions.
const maxSessionListLimit = 200

// ── GET /api/health ─────────────────────────────────────────────────────

// handleHealth reports server metadata for monitoring and the WebUI status
// popover. Deliberately carries no secrets: the model ID and flags come from
// the operator's own config, and ws_connections is a count, not a list.
func handleHealth(st *serveState) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"status":         "ok",
			"version":        version,
			"started_at":     st.startedAt.UTC().Format(time.RFC3339),
			"uptime_seconds": int64(time.Since(st.startedAt).Seconds()),
			"model":          st.resolved.Model,
			"sandbox":        st.resolved.Sandbox,
			"stream":         st.resolved.Stream,
			"ws_connections": atomic.LoadInt64(&serveWSConnections),
		})
	}
}

// ── GET /api/sessions (?q= &limit= &offset=) ────────────────────────────

// handleSessionListPaged extends the legacy fixed-50 listing with server-side
// search and pagination. With no query parameters the response is identical to
// the legacy handler (tests pin that shape), so the WebUI and bodek keep
// working while they adopt the new params.
func handleSessionListPaged(store *session.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		// Response shapes: with NO query parameters return the legacy bare
		// array (tests and external clients pin that shape); with any of
		// q/limit/offset present return the pagination envelope.
		paged := query.Has("q") || query.Has("limit") || query.Has("offset")
		q := strings.ToLower(strings.TrimSpace(query.Get("q")))
		limit := parseIntDefault(query.Get("limit"), 50)
		if limit < 1 {
			limit = 50
		}
		if limit > maxSessionListLimit {
			limit = maxSessionListLimit
		}
		offset := parseIntDefault(query.Get("offset"), 0)
		if offset < 0 {
			offset = 0
		}

		// Paged requests (q/limit/offset) always scan the full store: a
		// search query's matches may sit arbitrarily deep in recency
		// order, and pinned sessions must float on the FULL list before
		// the window is cut. Floating inside a pre-windowed slice
		// (List(limit+offset)) structurally hides a pin whose recency rank
		// is beyond the window from every page — it floats to the window
		// front and the offset slice cuts it off again — and shifts
		// boundary entries between pages (duplicates across pages).
		// List is an index read — cheap.
		var sessions []session.Session
		if paged {
			all, err := store.List(0)
			if err == nil {
				sessions = all
			}
		} else {
			s, err := store.List(limit + offset)
			if err == nil {
				sessions = s
			}
		}
		if sessions == nil {
			sessions = []session.Session{}
		}

		// Never leak session-scoped auth tokens in listings.
		for i := range sessions {
			sessions[i].AuthToken = ""
		}

		sessions = arrangeSessions(sessions, q)
		if !paged {
			if sessions == nil {
				sessions = []session.Session{}
			}
			writeAPIJSON(w, http.StatusOK, sessions)
			return
		}
		if offset > len(sessions) {
			sessions = []session.Session{}
		} else {
			end := offset + limit
			if end > len(sessions) {
				end = len(sessions)
			}
			sessions = sessions[offset:end]
		}
		if sessions == nil {
			sessions = []session.Session{}
		}

		writeAPIJSON(w, http.StatusOK, map[string]any{
			"sessions": sessions,
			"offset":   offset,
			"limit":    limit,
			"count":    len(sessions),
			"query":    q,
		})
	}
}

// arrangeSessions keeps the sessions that match the lower-case query q and
// floats the pinned ones to the top (presentation only; store order stays
// updated-desc). The stable sort keeps recency order within each group,
// including across pagination windows. It reuses the slice.
func arrangeSessions(sessions []session.Session, q string) []session.Session {
	if q != "" {
		filtered := sessions[:0]
		for _, s := range sessions {
			hay := strings.ToLower(s.Task + " " + s.Model + " " + s.ID)
			if strings.Contains(hay, q) {
				filtered = append(filtered, s)
			}
		}
		sessions = filtered
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		return sessions[i].Pinned && !sessions[j].Pinned
	})
	return sessions
}

func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
		if n > 1_000_000 {
			return 1_000_000
		}
	}
	return n
}

// ── GET /api/sessions/{id}/export?format=md|json ─────────────────────────

// handleSessionExport streams a transcript as a downloadable file. Markdown
// is a human-shareable rendering; json is the raw session record. Session
// token auth matches handleSessionByID (this handler is reached through it).
func handleSessionExport(sess *session.Session, format string, w http.ResponseWriter) {
	switch format {
	case "", "md", "markdown":
		md := exportSessionMarkdown(sess)
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=odek-session-%s.md", shortID(sess.ID)))
		_, _ = w.Write([]byte(md))
	case "json":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=odek-session-%s.json", shortID(sess.ID)))
		_ = json.NewEncoder(w).Encode(exportSessionRecord(sess))
	default:
		http.Error(w, "unsupported format (md|json)", http.StatusBadRequest)
	}
}

// exportSessionRecord returns the raw record of a session for export. The
// export is meant to be shareable — the session-scoped auth token must never
// appear in it.
func exportSessionRecord(sess *session.Session) *session.Session {
	sanitized := *sess
	sanitized.AuthToken = ""
	return &sanitized
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// ── GET /api/sessions/{id}/plan ──────────────────────────────────────────

// sessionPlanStep is one step of the structured plan view. Note is omitted
// when empty so the shape stays compact for consumers that don't use it.
type sessionPlanStep struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

// sessionPlanResponse is the read-only plan view. found=false (still 200)
// means the transcript carries no parseable plan message; version and steps
// stay zero/empty in that case. A collapsed all-done plan parses to a
// version with no step rows — steps is [] then, not null.
type sessionPlanResponse struct {
	SessionID string            `json:"session_id"`
	Version   int               `json:"version"`
	Steps     []sessionPlanStep `json:"steps"`
	Found     bool              `json:"found"`
}

// handleSessionPlan renders the session's persisted plan state as JSON.
// Read-only by contract: it parses the newest parseable "[Current plan:"
// system message with the same strict resume parser the engine uses
// (loop.ExtractPlan) and never mutates anything. Reached through
// handleSessionByID, so rate limiting + session-token auth match the
// sibling GET endpoints exactly.
func handleSessionPlan(sess *session.Session, w http.ResponseWriter) {
	resp := sessionPlanResponse{
		SessionID: sess.ID,
		Steps:     []sessionPlanStep{},
	}
	if plan, ok := loop.ExtractPlan(sess.Messages); ok {
		resp.Found = true
		resp.Version = plan.Version
		for _, st := range plan.Steps {
			resp.Steps = append(resp.Steps, sessionPlanStep{
				ID:     st.ID,
				Title:  st.Title,
				Status: string(st.Status),
				Note:   st.Note,
			})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// exportSessionMarkdown renders a session as a standalone markdown document.
// All message bodies are emitted inside fenced blocks so model-generated
// markdown in the transcript can never break the document structure.
func exportSessionMarkdown(sess *session.Session) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# odek session %s\n\n", sess.ID)
	fmt.Fprintf(&b, "- **Task:** %s\n", orDash(exportInlineText(sess.Task)))
	fmt.Fprintf(&b, "- **Model:** %s\n", orDash(exportInlineText(sess.Model)))
	fmt.Fprintf(&b, "- **Turns:** %d\n", sess.Turns)
	fmt.Fprintf(&b, "- **Created:** %s\n", sess.CreatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Updated:** %s\n", sess.UpdatedAt.UTC().Format(time.RFC3339))
	if sess.Sandbox {
		b.WriteString("- **Sandboxed:** yes\n")
	}
	b.WriteString("\n---\n\n")
	if len(sess.Decisions) > 0 {
		b.WriteString("## Principal decisions\n\n")
		for _, decision := range sess.Decisions {
			text := decision.Kind + " · " + decision.Action + " · " + decision.State + "\n" + decision.Risk + " · " + decision.TurnID + "\n" + decision.Command
			fence := codeFence(text)
			b.WriteString(fence + "text\n" + text + "\n" + fence + "\n\n")
		}
	}

	for _, m := range sess.Messages {
		switch m.Role {
		case "system":
			continue // empty head / internal injections — not part of the transcript
		case "user":
			body := stripUntrustedEnvelopes(m.Content)
			fence := codeFence(body)
			b.WriteString("## user\n\n" + fence + "text\n")
			b.WriteString(body)
			b.WriteString("\n" + fence + "\n\n")
		case "assistant":
			if m.ReasoningContent != "" {
				body := stripUntrustedEnvelopes(m.ReasoningContent)
				fence := codeFence(body)
				b.WriteString("<details><summary>reasoning</summary>\n\n" + fence + "text\n")
				b.WriteString(body)
				b.WriteString("\n" + fence + "\n</details>\n\n")
			}
			for _, tc := range m.ToolCalls {
				args := prettyJSONArgs(tc.Function.Arguments)
				fence := codeFence(args)
				fmt.Fprintf(&b, "### tool call: %s\n\n%sjson\n", exportInlineText(tc.Function.Name), fence)
				b.WriteString(args)
				b.WriteString("\n" + fence + "\n\n")
			}
			if m.Content != "" {
				body := stripUntrustedEnvelopes(m.Content)
				fence := codeFence(body)
				b.WriteString("## " + assistantExportHeading(m) + "\n\n" + fence + "markdown\n")
				b.WriteString(body)
				b.WriteString("\n" + fence + "\n\n")
			}
		case "tool":
			body := stripUntrustedEnvelopes(m.Content)
			fence := codeFence(body)
			fmt.Fprintf(&b, "### tool result: %s\n\n%stext\n", orDash(exportInlineText(m.Name)), fence)
			b.WriteString(body)
			b.WriteString("\n" + fence + "\n\n")
		}
	}
	return b.String()
}

// exportInlineText renders untrusted text (model-chosen tool names, the
// session title, the model id) for a single markdown line outside a code
// fence: control, bidi and invisible characters are escaped, '<', '>' and
// '&' become entities so no raw HTML survives, and the ASCII punctuation
// that opens inline markup (links, images, emphasis, code spans, tables,
// autolinks) is backslash-escaped so it renders as literal text. '-', '.',
// ',', '/', quotes and '=' stay as they are: they open nothing mid-line and
// tool names and model ids are full of them.
func exportInlineText(s string) string {
	s = danger.SanitizeInline(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '<':
			b.WriteString("&lt;")
		case r == '>':
			b.WriteString("&gt;")
		case r == '&':
			b.WriteString("&amp;")
		case r < 0x80 && strings.ContainsRune("!#$%()*+:;?@[\\]^_`{|}~", r):
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// assistantExportHeading labels a superseded draft so the export does not
// read as two consecutive answers. The reason maps through a fixed table:
// session files are not trusted to supply heading text.
func assistantExportHeading(m session.Message) string {
	if !m.Superseded {
		return "assistant"
	}
	switch m.SupersededReason {
	case loop.SupersededVerifyRetry:
		return "assistant (draft, revised after verification)"
	case loop.SupersededCompletionNudge:
		return "assistant (draft, revised after completion check)"
	}
	return "assistant (draft, revised)"
}

// codeFence returns a backtick fence strictly longer than any backtick run
// in body (minimum 4). Transcript content is model/tool generated — a fixed
// 4-backtick fence let any content line of exactly ```` close it early and
// forge document structure in the "human-shareable" export (audit 2026-08).
func codeFence(body string) string {
	longest, cur := 0, 0
	for i := 0; i < len(body); i++ {
		if body[i] == '`' {
			cur++
			if cur > longest {
				longest = cur
			}
		} else {
			cur = 0
		}
	}
	n := longest + 1
	if n < 4 {
		n = 4
	}
	return strings.Repeat("`", n)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func prettyJSONArgs(args string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(args), &obj); err != nil {
		return args
	}
	out, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return args
	}
	return string(out)
}

// ── /api/memory ─────────────────────────────────────────────────────────

// newServeMemoryManager builds a MemoryManager over the operator's memory
// directory for the REST surface. The LLM client is nil: the endpoints here
// only use the file-backed paths (ReadFacts / AddFact / RemoveFact), which
// never call the provider.
func newServeMemoryManager(dir string, cfg memory.MemoryConfig) *memory.MemoryManager {
	if cfg.Enabled == nil {
		t := true
		cfg.Enabled = &t
	}
	return memory.NewMemoryManager(dir, nil, cfg)
}

// attachServeMemoryGuard installs the configured injection guard on mm —
// the same detector the agent's memory tool and `odek memory facts` consult
// on every fact write — and returns its closer. An error (a sidecar that
// cannot be set up with fallback_to_local off) means the write must be
// refused rather than checked by the local scan alone.
func attachServeMemoryGuard(mm *memory.MemoryManager, gcfg guard.Config) (func(), error) {
	g, err := guard.New(&gcfg)
	if err != nil {
		return func() {}, err
	}
	mm.SetGuard(g, gcfg)
	return func() { _ = g.Close() }, nil
}

// splitFactEntries splits a raw facts-file body into entries. Entries are
// separated by a line containing only "§" (memory.entrySep).
func splitFactEntries(content string) []string {
	if strings.TrimSpace(content) == "" {
		return []string{}
	}
	parts := strings.Split(content, "\n§\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// memoryView is the durable memory as the operator reviews it.
type memoryView struct {
	User, Env       []string
	UserCap, EnvCap int
	Episodes        int
	Pending         []pendingEpisodeView
}

func readMemoryView(memoryDir string, cfg memory.MemoryConfig) (memoryView, error) {
	userFacts, envFacts, err := newServeMemoryManager(memoryDir, cfg).ReadFacts()
	if err != nil {
		return memoryView{}, err
	}
	v := memoryView{
		User:    splitFactEntries(userFacts),
		Env:     splitFactEntries(envFacts),
		UserCap: factCap(cfg.FactsLimitUser, 4000),
		EnvCap:  factCap(cfg.FactsLimitEnv, 8000),
		Pending: []pendingEpisodeView{},
	}
	episodes := memory.NewEpisodeStore(memoryDir, nil)
	if pending, err := episodes.PendingReview(); err == nil {
		for _, ep := range pending {
			v.Pending = append(v.Pending, newPendingEpisodeView(episodes, ep))
		}
	}
	if idx, err := episodes.ReadIndex(); err == nil {
		v.Episodes = len(idx)
	}
	return v, nil
}

// addMemoryFact appends a fact through the unsafe-content filter and the
// configured guard, like the agent's memory tool.
func addMemoryFact(memoryDir string, cfg memory.MemoryConfig, gcfg guard.Config, target, content string) error {
	mm := newServeMemoryManager(memoryDir, cfg)
	closeGuard, err := attachServeMemoryGuard(mm, gcfg)
	defer closeGuard()
	if err != nil {
		return fmt.Errorf("%w: %w", errMemoryGuard, err)
	}
	return mm.AddFact(target, content)
}

// errMemoryGuard means that a fact could not be checked, as opposed to it
// having been refused.
var errMemoryGuard = errors.New("memory guard unavailable")

// handleMemoryGet reports facts (user/env), their configured caps, and the
// pending-review episode queue (tainted episodes awaiting human promotion).
func handleMemoryGet(memoryDir string, cfg memory.MemoryConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		v, err := readMemoryView(memoryDir, cfg)
		if err != nil {
			http.Error(w, "memory unavailable: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"facts":       map[string][]string{"user": v.User, "env": v.Env},
			"fact_limits": map[string]int{"user": v.UserCap, "env": v.EnvCap},
			"episodes":    map[string]any{"total": v.Episodes, "pending": v.Pending},
		})
	}
}

// factCap mirrors FactStore cap resolution: operator value when set, else the
// built-in default (the constants are unexported in internal/memory).
func factCap(configured, def int) int {
	if configured > 0 {
		return configured
	}
	return def
}

// handleMemoryFactsAdd appends a fact via the same MemoryManager path the
// agent's memory tool uses (including the unsafe-content filter and the
// configured guard sidecar).
// POST {target: "user"|"env", content: "..."}
func handleMemoryFactsAdd(memoryDir string, cfg memory.MemoryConfig, gcfg guard.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Target  string `json:"target"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Target != "user" && body.Target != "env" {
			http.Error(w, "target must be \"user\" or \"env\"", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.Content) == "" {
			http.Error(w, "content required", http.StatusBadRequest)
			return
		}
		if err := addMemoryFact(memoryDir, cfg, gcfg, body.Target, body.Content); err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errMemoryGuard) {
				code = http.StatusServiceUnavailable
			}
			http.Error(w, err.Error(), code)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// handleMemoryFactsRemove deletes the fact whose text matches old_text.
// DELETE {target, old_text}
func handleMemoryFactsRemove(memoryDir string, cfg memory.MemoryConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Target  string `json:"target"`
			OldText string `json:"old_text"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Target != "user" && body.Target != "env" {
			http.Error(w, "target must be \"user\" or \"env\"", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.OldText) == "" {
			http.Error(w, "old_text required", http.StatusBadRequest)
			return
		}
		if err := newServeMemoryManager(memoryDir, cfg).RemoveFact(body.Target, body.OldText); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// pendingEpisodeView is a pending-review episode as the operator reviews it.
// The index entry's summary is cut at 120 characters, but recall replays the
// whole episode file, so Summary carries the full stored text (sanitised for
// display) and SummarySHA256 the hash of the raw text, which a promote request
// can pin so the operator promotes exactly what was shown.
type pendingEpisodeView struct {
	memory.EpisodeMeta
	Summary       string `json:"summary"`
	SummarySHA256 string `json:"summary_sha256,omitempty"`
}

// newPendingEpisodeView reads the full episode text for review. When the
// episode file cannot be read, the (sanitised) index summary is shown and no
// hash is offered.
func newPendingEpisodeView(store *memory.EpisodeStore, ep memory.EpisodeMeta) pendingEpisodeView {
	v := pendingEpisodeView{EpisodeMeta: ep, Summary: danger.SanitizeForDisplay(ep.Summary)}
	if full, err := store.Read(ep.SessionID); err == nil {
		v.Summary = danger.SanitizeForDisplay(full)
		v.SummarySHA256 = episodeSummaryHash(full)
	}
	return v
}

func episodeSummaryHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// handleMemoryEpisodePromote promotes a tainted episode to recallable state.
// This is the same human gate as `odek memory promote <id>` — reachable only
// with the operator instance token, never by the agent.
//
// POST {session_id, summary_sha256} → 200 {session_id, summary, sources}
//
// summary_sha256 is required: it is the hash of the episode text the operator
// reviewed (the pending listing provides it). The store compares it with the
// stored text under the episode lock and promotes only on a match, so what
// becomes recallable is exactly what was shown; a mismatch is a 409 and
// nothing is promoted. The response carries the promoted text (sanitised)
// and its taint sources.
func handleMemoryEpisodePromote(memoryDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SessionID     string `json:"session_id"`
			SummarySHA256 string `json:"summary_sha256"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.SessionID == "" {
			http.Error(w, "session_id required", http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(body.SummarySHA256) == "" {
			http.Error(w, "summary_sha256 required: promote the summary you reviewed (see GET /api/memory)", http.StatusBadRequest)
			return
		}
		store := memory.NewEpisodeStore(memoryDir, nil)
		var sources []string
		if idx, err := store.ReadIndex(); err == nil {
			for _, ep := range idx {
				if ep.SessionID == body.SessionID {
					sources = ep.Provenance.Sources
				}
			}
		}
		promoted, err := store.PromoteIfHash(body.SessionID, body.SummarySHA256)
		if errors.Is(err, memory.ErrEpisodeSummaryChanged) {
			http.Error(w, "episode summary changed since it was reviewed; reload and review it again", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		summary := danger.SanitizeForDisplay(promoted)
		if sources == nil {
			sources = []string{}
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"session_id": body.SessionID,
			"summary":    summary,
			"sources":    sources,
		})
	}
}

// handleMemoryEpisodeDiscard removes a pending (untrusted, unapproved)
// episode from memory. The other side of the promote human gate — reachable
// only with the operator instance token, never by the agent.
// POST {session_id}
func handleMemoryEpisodeDiscard(memoryDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SessionID string `json:"session_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.SessionID == "" {
			http.Error(w, "session_id required", http.StatusBadRequest)
			return
		}
		if err := memory.NewEpisodeStore(memoryDir, nil).Discard(body.SessionID); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// ── GET /api/skills ─────────────────────────────────────────────────────

// skillSummary is the wire form of a skill for the listing endpoint. Bodies
// are omitted: they can be large and the UI loads them through skill_load /
// the session context, never from a listing.
type skillSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	AutoLoad    bool   `json:"auto_load"`
	UsageCount  int    `json:"usage_count"`
	Source      string `json:"source"`
	NeedsReview bool   `json:"needs_review"`
	Untrusted   bool   `json:"untrusted"`
	// RequiresForce is the promote gate's own condition: promoting this
	// skill needs force (untrusted origin, or any provenance source —
	// every project-dir skill carries "project").
	RequiresForce bool `json:"requires_force"`
}

// handleSkills lists discovered skills with their provenance state, so the
// operator can see what the agent may auto-load and what is pinned
// NeedsReview (excluded from trigger matching until promoted).
// skillReviewReadFile reads the SKILL.md whose hash binds a WebUI promote.
// Tests replace it to simulate a file rewritten after the listing scan.
var skillReviewReadFile = readSkillFileSafe

func readSkillFileSafe(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	if st.Size() > skills.MaxSkillFileBytes {
		return nil, fmt.Errorf("skill file exceeds maximum size")
	}
	data, err := io.ReadAll(io.LimitReader(f, skills.MaxSkillFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > skills.MaxSkillFileBytes {
		return nil, fmt.Errorf("skill file exceeds maximum size")
	}
	return data, nil
}

func handleSkills(sc skills.SkillsConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if name := r.URL.Query().Get("name"); name != "" {
			for _, s := range scanSkills(sc) {
				if s.Name != name {
					continue
				}
				data, err := reviewSkill(s)
				if err != nil {
					code := http.StatusNotFound
					if errors.Is(err, errSkillChanged) {
						code = http.StatusConflict
					}
					http.Error(w, err.Error(), code)
					return
				}
				sum := sha256.Sum256(data)
				writeAPIJSON(w, http.StatusOK, struct {
					skills.Skill
					SHA256 string `json:"sha256"`
				}{s, hex.EncodeToString(sum[:])})
				return
			}
			http.Error(w, "skill not found", http.StatusNotFound)
			return
		}
		out := []skillSummary{}
		for _, s := range scanSkills(sc) {
			out = append(out, summarizeSkill(s))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		writeAPIJSON(w, http.StatusOK, map[string]any{"skills": out})
	}
}

// scanSkills returns every skill the agent can discover.
func scanSkills(sc skills.SkillsConfig) []skills.Skill {
	extra := append([]string(nil), sc.Dirs...)
	for i := range extra {
		extra[i] = expandHome(extra[i])
	}
	res := skills.ScanDirs(skills.ProjectSkillsDir(), expandHome("~/.odek/skills"), extra)
	return append(append([]skills.Skill{}, res.AutoLoad...), res.Lazy...)
}

func summarizeSkill(s skills.Skill) skillSummary {
	return skillSummary{
		Name:        s.Name,
		Description: s.Description,
		AutoLoad:    s.AutoLoad,
		UsageCount:  s.UsageCount,
		Source:      s.Source.Dir,
		NeedsReview: s.Provenance.NeedsReview,
		Untrusted:   s.Provenance.Untrusted,
		RequiresForce: s.Provenance.NeedsReview &&
			(s.Provenance.Untrusted || len(s.Provenance.Sources) > 0),
	}
}

var errSkillChanged = errors.New("skill changed while loading; reload to review the current file")

// reviewSkill returns the file behind a scanned skill, for the operator to
// review. A promotion sends its hash back with the path, so exactly the
// reviewed copy, unchanged, is promoted; a file rewritten since the scan is
// refused, because the shown skill and the hash must describe the same bytes.
func reviewSkill(s skills.Skill) ([]byte, error) {
	data, err := skillReviewReadFile(s.Source.Path)
	if err != nil {
		return nil, errors.New("skill unreadable")
	}
	if !skills.SameSkillContent(data, s) {
		return nil, errSkillChanged
	}
	return data, nil
}

// ── GET /api/tools ──────────────────────────────────────────────────────

// toolSummary names one tool and whether the resolved tool filter exposes it
// to the model.
type toolSummary struct {
	Description string `json:"description,omitempty"`
	Schema      any    `json:"schema,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Name        string `json:"name"`
	Enabled     bool   `json:"enabled"`
}

// toolSummaries describes every built-in tool as the resolved configuration
// leaves it.
func toolSummaries(resolved config.ResolvedConfig) []toolSummary {
	enabledSet := map[string]bool{}
	for _, n := range resolved.Tools.Enabled {
		enabledSet[n] = true
	}
	disabledSet := map[string]bool{}
	for _, n := range resolved.Tools.Disabled {
		disabledSet[n] = true
	}
	whitelistActive := resolved.Tools.Enabled != nil

	// Descriptors come from the resolved tool config so gated tools
	// (transcribe, vision, speak, web_search) appear exactly when the
	// agent would be offered them. Planning is forced on so plan is
	// always described; it is reported unavailable below when off.
	tcfg := toolConfigFromResolved(resolved)
	pc := config.DefaultPlanningConfig()
	tcfg.Planning = &pc
	descriptors := map[string]odek.Tool{}
	for _, t := range builtinTools(danger.DangerousConfig{}, nil, nil, 1, "", tcfg, nil) {
		descriptors[t.Name()] = t
	}
	// One tool build: registered tools, the surface-injected principal
	// tools, and gated tools (listed as unavailable when not built).
	nameSet := map[string]bool{"clarify": true, "send_message": true}
	for name := range descriptors {
		nameSet[name] = true
	}
	for name := range gatedBuiltinTools {
		nameSet[name] = true
	}
	names := make([]string, 0, len(nameSet))
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]toolSummary, 0, len(names))
	for _, n := range names {
		// Shared filter rule (introspect.go) — the same one the
		// agent-facing list_tools tool applies.
		entry := toolSummary{Name: n, Enabled: toolEnabled(n, enabledSet, disabledSet, whitelistActive)}
		if t := descriptors[n]; t != nil {
			entry.Description = t.Description()
			entry.Schema = t.Schema()
		}
		if !entry.Enabled {
			entry.Reason = "Disabled by the operator tool filter"
		} else if reason, gated := gatedBuiltinTools[n]; gated && descriptors[n] == nil {
			entry.Enabled = false
			entry.Reason = "Not available: " + reason
		} else if n == "plan" && !resolved.Planning.Enabled {
			entry.Enabled = false
			entry.Reason = "Not available: planning is disabled (planning.enabled)"
		}
		out = append(out, entry)
	}
	return out
}

// handleTools lists the built-in tool registry with its enabled/disabled
// state after the resolved tools.enabled / tools.disabled filter (the same
// rule internal/tool.FilterTools applies). MCP tools are listed per server
// name — the concrete tool list is per-connection.
func handleTools(resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{
			"tools":       toolSummaries(resolved),
			"mcp_servers": len(resolved.MCPServers),
		})
	}
}

// ── shared helpers ──────────────────────────────────────────────────────

// writeAPIJSON writes a JSON response body with the given status. (Named
// distinctly from the WebSocket-side writeJSON helpers.)
func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// stripUntrustedEnvelopes removes every <untrusted_content_<nonce>> wrapper
// from an exported message body, keeping the inner text (group 3 of reWrapper,
// defined in untrusted.go). Both delimiter nonces must match; forged,
// mismatched tags are left untouched.
func stripUntrustedEnvelopes(s string) string {
	matches := reWrapper.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range matches {
		if len(m) < 10 || m[2] < 0 || m[6] < 0 || m[8] < 0 ||
			s[m[2]:m[3]] != s[m[8]:m[9]] {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(s[m[6]:m[7]])
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// ── GET /api/config (sanitized) ───────────────────────────────────────

// handleConfigView reports the operator-relevant resolved configuration as
// scalars and flags ONLY — the sanitization contract lives on
// buildConfigView (introspect.go), which excludes secrets structurally. The
// agent-facing config_view tool renders the same map; parity is pinned by
// TestRESTConfigViewMatchesToolAll.
func handleConfigView(resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, buildConfigView(resolved))
	}
}

// guardScanView renders the guard scan toggles, tolerating a nil ScanConfig
// (the zero-value ResolvedConfig carries one; resolved configs never do).
func guardScanView(sc *guard.ScanConfig) map[string]any {
	if sc == nil {
		return nil
	}
	return map[string]any{
		"memory":           sc.Memory,
		"system_prompt":    sc.SystemPrompt,
		"mcp_descriptions": sc.MCPDescriptions,
		"skills":           sc.Skills,
		"tool_outputs":     sc.ToolOutputs,
	}
}

// ── GET /api/mcp ──────────────────────────────────────────────────────

// mcpEntry is one sanitized MCP server row shared by GET /api/mcp and the
// list_tools tool (buildMCPServersView).
type mcpEntry struct {
	Name             string   `json:"name"`
	Command          string   `json:"command"`
	Args             []string `json:"args,omitempty"`
	Project          bool     `json:"project,omitempty"`
	AutoApprove      bool     `json:"auto_approve,omitempty"`
	Enabled          bool     `json:"enabled"`
	TimeoutSeconds   int      `json:"timeout_seconds,omitempty"`
	MaxResponseBytes int64    `json:"max_response_bytes,omitempty"`
	MaxResultChars   int      `json:"max_result_chars,omitempty"`
}

// handleMCPServers lists configured MCP servers with their extension
// limits. Command/args are operator config (the interactive approval UI
// already displays them verbatim); env values are withheld — they may carry
// credentials. The row shape lives on buildMCPServersView (introspect.go).
func handleMCPServers(resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out := buildMCPServersView(resolved)
		writeAPIJSON(w, http.StatusOK, map[string]any{"servers": out, "count": len(out)})
	}
}

// ── POST /api/skills/promote ──────────────────────────────────────────

// handleSkillPromote is the REST face of `odek skill promote` — clears
// NeedsReview so a skill can auto-load. Tainted skills (untrusted origin)
// still require force, exactly like the CLI. Operator-gated by the
// instance token; the agent cannot call it. path and sha256 (from
// GET /api/skills?name=) bind the promotion to the reviewed file; without
// them a name carried by several SKILL.md files is refused.
func handleSkillPromote() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Name   string `json:"name"`
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
			Force  bool   `json:"force"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Name == "" {
			http.Error(w, "name required", http.StatusBadRequest)
			return
		}
		if err := promoteSkillAt(expandHome("~/.odek/skills"), body.Name, body.Path, body.SHA256, body.Force); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// ── POST /api/memory/consolidate ──────────────────────────────────────

// newConsolidator returns a memory manager that can ask the model to merge
// facts, checked by the configured guard. The returned function is never nil.
func newConsolidator(memoryDir string, resolved config.ResolvedConfig) (*memory.MemoryManager, func(), error) {
	id := resolved.Provider
	baseURL := resolved.BaseURL
	if id == "" {
		if inferred := llmclient.InferProvider(baseURL); inferred != "" {
			id = inferred
			baseURL = llmclient.CanonicalBaseURL(inferred, baseURL)
		} else {
			id = "deepseek"
		}
	}
	s, err := llmclient.NewSDK(llmclient.Options{
		Provider:  id,
		Model:     resolved.Model,
		APIKey:    resolved.APIKey,
		BaseURL:   baseURL,
		Providers: resolved.ProviderOverrides(),
	})
	if err != nil {
		return nil, func() {}, err
	}
	client, err := llmclient.New(s, id, resolved.Model)
	if err != nil {
		return nil, func() {}, err
	}
	timeout := config.DefaultRequestTimeoutSeconds
	if resolved.LLM.RequestTimeoutSeconds > 0 {
		timeout = resolved.LLM.RequestTimeoutSeconds
	}
	client.Thinking = resolved.Thinking
	client.SetRequestTimeout(time.Duration(timeout) * time.Second)
	cfg := resolved.Memory
	if cfg.Enabled == nil {
		t := true
		cfg.Enabled = &t
	}
	mm := memory.NewMemoryManager(memoryDir, client, cfg)
	closeGuard, err := attachServeMemoryGuard(mm, resolved.Guard)
	if err != nil {
		return nil, closeGuard, fmt.Errorf("%w: %w", errMemoryGuard, err)
	}
	return mm, closeGuard, nil
}

// applyConsolidation stores a merge that the operator reviewed. It fails if
// the facts have changed since the preview.
func applyConsolidation(memoryDir string, resolved config.ResolvedConfig, target string, preview memory.ConsolidationPreview) error {
	mm := memory.NewMemoryManager(memoryDir, nil, resolved.Memory)
	closeGuard, err := attachServeMemoryGuard(mm, resolved.Guard)
	defer closeGuard()
	if err != nil {
		return fmt.Errorf("%w: %w", errMemoryGuard, err)
	}
	return mm.ApplyConsolidation(target, preview)
}

// handleMemoryConsolidate merges similar facts for a target through the
// LLM — the same MemoryManager.Consolidate the agent uses. The LLM client
// is built from the resolved provider config; without an API key this
// fails cleanly.
func handleMemoryConsolidate(memoryDir string, resolved config.ResolvedConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Target  string                      `json:"target"`
			Mode    string                      `json:"mode"`
			Preview memory.ConsolidationPreview `json:"preview"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Target != "user" && body.Target != "env" {
			http.Error(w, "target must be \"user\" or \"env\"", http.StatusBadRequest)
			return
		}
		if body.Mode == "apply" {
			if err := applyConsolidation(memoryDir, resolved, body.Target, body.Preview); err != nil {
				code := http.StatusConflict
				if errors.Is(err, errMemoryGuard) {
					code = http.StatusServiceUnavailable
				}
				http.Error(w, redact.RedactSecrets(err.Error()), code)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mm, closeGuard, err := newConsolidator(memoryDir, resolved)
		defer closeGuard()
		if err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errMemoryGuard) {
				code = http.StatusServiceUnavailable
			}
			http.Error(w, redact.RedactSecrets(err.Error()), code)
			return
		}
		if body.Mode == "preview" {
			preview, err := mm.PreviewConsolidation(body.Target)
			if err != nil {
				http.Error(w, redact.RedactSecrets(err.Error()), 400)
				return
			}
			writeAPIJSON(w, 200, preview)
			return
		}
		if body.Mode != "" {
			http.Error(w, "invalid consolidation mode", 400)
			return
		}
		if err := mm.Consolidate(body.Target); err != nil {
			http.Error(w, redact.RedactSecrets(err.Error()), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// ── POST /api/shutdown ────────────────────────────────────────────────

// handleShutdown triggers the graceful drain (stop accepting → close
// WebSockets → wait for sandbox cleanup) that SIGINT normally starts.
func handleShutdown() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeAPIJSON(w, http.StatusOK, map[string]any{"status": "shutting_down"})
		requestServeShutdown()
	}
}
