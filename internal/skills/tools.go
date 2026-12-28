package skills

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/embedding"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/session"
)

// ── Agent Tools ────────────────────────────────────────────────────────
//
// These are the tools exposed to the odek agent for skill management.
// Each tool implements a Name/Description/Schema/Call contract.

// MaxSkillBodySize is the maximum allowed body size for a skill, in bytes.
// FormatAsContext truncates bodies that exceed it before fencing.
const MaxSkillBodySize = 1_048_576 // 1MB

// MaxSkillInjectionBytes caps the combined fenced skill text injected in
// one turn (auto-load + lazy + rematch share this budget).
const MaxSkillInjectionBytes = 16 * 1024

// SkillManager holds the state needed by skill management tools.
// It wraps the skill store and provides access to the scan result.
// Thread-safe: use GetResult/GetTrieIndex for concurrent access.
type SkillManager struct {
	UserDir       string
	ProjectDir    string
	ExtraDirs     []string
	Result        *ScanResult
	TrieIndex     *triggerIndex  // kept for backward compat (GetTrieIndex)
	VectorMatcher *VectorMatcher // semantic vector matcher (go-vector RP)
	ScoredMatcher *ScoredMatcher // NEW: scoring-based matcher (replaces trie by default)
	Notifier      SkillNotifier  // receives skill lifecycle events
	mu            sync.RWMutex

	// Skills file cache — tracks mod times and pre-parsed, hash-anchored
	// skills to avoid re-parsing unchanged SKILL.md files on Reload().
	fileTimes  fileCache  // path → last-known mod time
	prevSkills skillCache // path → cached parsed skill (content-hash anchored)
	dirty      bool       // true after explicit mutation — bypasses cache on Reload

	// embeddingCfg optionally selects a remote (HTTP) embedding backend for
	// semantic skill matching. nil (default) = local RandomProjections. Set via
	// NewSkillManagerWithEmbedding; used when (re)building the VectorMatcher.
	embeddingCfg *embedding.Config

	// guard and guardCfg provide prompt-injection scanning for skill
	// bodies at load and save time. The fast local rule scan always runs;
	// the guard sidecar is only consulted when the "skills" scan scope is
	// enabled (see guard.ScanContentWithScope).
	guard    guard.Guard
	guardCfg guard.Config
}

// NewSkillManager creates a SkillManager with the given directories.
// It scans the directories and builds the trigger index.
// On first call, it loads a persistent cache from ~/.odek/skills/ to
// avoid re-parsing unchanged skills across process restarts.
func NewSkillManager(userDir, projectDir string) *SkillManager {
	return NewSkillManagerWithEmbedding(userDir, projectDir, nil)
}

// NewSkillManagerWithEmbedding is like NewSkillManager but selects an embedding
// backend for the semantic skill matcher. embCfg nil (or non-HTTP) keeps the
// default local RandomProjections; an HTTP config opts into remote semantic
// matching (time-bounded, with keyword fallback).
func NewSkillManagerWithEmbedding(userDir, projectDir string, embCfg *embedding.Config) *SkillManager {
	fc, prev := loadPersistentCache(userDir)
	sm := &SkillManager{
		UserDir:      userDir,
		ProjectDir:   projectDir,
		Notifier:     &NoopNotifier{},
		fileTimes:    fc,
		prevSkills:   prev,
		embeddingCfg: embCfg,
	}
	sm.Reload()
	return sm
}

// MatchLazySkills selects lazy skills for the user input. When a remote
// (HTTP) embedding backend is configured it tries semantic matching first and
// falls back to the keyword ScoredMatcher on no match, a failed/timed-out
// embed, or a down backend. Otherwise it uses the keyword ScoredMatcher
// directly (the default), then the vector and trie matchers. This is the
// single entry point the agent loop wires as its skill loader.
func (sm *SkillManager) MatchLazySkills(input string, maxSlots int) []Skill {
	input = skillMatchInput(input)
	sm.mu.RLock()
	vm, scored, trie := sm.VectorMatcher, sm.ScoredMatcher, sm.TrieIndex
	sm.mu.RUnlock()

	// Prefer semantic matching only when an HTTP backend is configured; the
	// local RP vector matcher is not obviously better than the keyword matcher
	// and stays a fallback.
	if vm.Semantic() {
		if m := vm.MatchSkills(input, maxSlots); len(m) > 0 {
			return m
		}
		// No match, or the query embed failed/timed out — fall through.
	}
	if scored != nil {
		return scored.MatchSkills(input, maxSlots)
	}
	if vm != nil {
		return vm.MatchSkills(input, maxSlots)
	}
	if trie != nil {
		return trie.MatchSkills(input, maxSlots)
	}
	return nil
}

// MatchLazySkillsFor is MatchLazySkills for a message that carries the
// principal's own request only inside an untrusted wrapper, such as a
// Telegram voice transcript or photo/document caption: principal, that
// request as the principal sent it, is matched together with the message's
// unwrapped text, under the same bound. Only text the principal authored may
// be passed — never tool output, fetched pages, file bodies or forwarded
// messages.
func (sm *SkillManager) MatchLazySkillsFor(input, principal string, maxSlots int) []Skill {
	if principal = strings.TrimSpace(principal); principal != "" {
		input = principal + "\n" + input
	}
	return sm.MatchLazySkills(input, maxSlots)
}

// maxSkillMatchRunes bounds the text skill matching looks at. The topic of a
// request is carried by far less than a pasted document.
const maxSkillMatchRunes = 2000

// skillMatchInput returns the text lazy skills are matched against: the
// principal's own words only. Attachments, @-resource bodies, context files
// and delegated-task fences arrive wrapped as untrusted content, so they can
// neither trigger a skill nor cost matching time. A text longer than
// maxSkillMatchRunes keeps its head and tail halves (a paste followed by the
// actual question is the commonest long message).
func skillMatchInput(input string) string {
	text := strings.TrimSpace(session.StripUntrustedBodies(input))
	if len(text) <= maxSkillMatchRunes {
		return text
	}
	r := []rune(text)
	if len(r) <= maxSkillMatchRunes {
		return text
	}
	half := maxSkillMatchRunes / 2
	return string(r[:half]) + "\n" + string(r[len(r)-half:])
}

// SetNotifier replaces the current notifier. If n is nil, a NoopNotifier is used.
func (sm *SkillManager) SetNotifier(n SkillNotifier) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if n == nil {
		n = &NoopNotifier{}
	}
	sm.Notifier = n
}

// SetExtraDirs sets additional operator-configured skill directories and
// reloads the skill store if the list changed.
func (sm *SkillManager) SetExtraDirs(dirs []string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.ExtraDirs = append([]string(nil), dirs...)
	sm.dirty = true
	sm.reloadLocked()
}

// SetGuard installs a prompt-injection guard and its config. The guard is used
// when skills are loaded (flagged auto-load skills are moved to lazy) and when
// skills are saved or patched via the skill management tools. Any skills
// already loaded before SetGuard are re-scanned and trigger matchers rebuilt.
func (sm *SkillManager) SetGuard(g guard.Guard, cfg guard.Config) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.guard = g
	sm.guardCfg = cfg
	if sm.Result != nil {
		sm.applyGuardToSkills()
		sm.rebuildMatchersLocked()
	}
}

// scanSkill checks a skill name, body and description for prompt-injection
// patterns. The fast local rule scan always runs (even when the skills
// scope or the guard itself is disabled); the sidecar second opinion
// only runs when the "skills" scope is enabled. If either field is
// flagged, it sets Provenance.NeedsReview so the skill cannot be
// auto-loaded or listed with a description without explicit promotion.
func (sm *SkillManager) scanSkill(ctx context.Context, s *Skill) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	flagged := false
	// The name is listed in the unwrapped system-prompt catalog, so it is
	// scanned like the description; a flagged name is withheld from it.
	s.NameFlagged = false
	if err := sm.scanField(ctx, s.Name); err != nil {
		log.Printf("guard: skill name flagged: %v", err)
		s.Provenance.NeedsReview = true
		s.NameFlagged = true
		flagged = true
	}
	if err := sm.scanField(ctx, s.Body); err != nil {
		log.Printf("guard: skill %q body flagged: %v", s.Name, err)
		s.Provenance.NeedsReview = true
		flagged = true
	}
	if strings.TrimSpace(s.Description) != "" {
		if err := sm.scanField(ctx, s.Description); err != nil {
			log.Printf("guard: skill %q description flagged: %v", s.Name, err)
			s.Provenance.NeedsReview = true
			flagged = true
		}
	}
	return flagged
}

// scanText is the guarded scan used for skill text; a variable so tests can
// count scans.
var scanText = guard.ScanContentWithScope

// localScanMemoMax bounds the number of remembered local-scan verdicts.
const localScanMemoMax = 8192

// localScanMemo remembers, for the life of the process, the verdict of the
// local rule scan by content hash. NewSkillManager and Reload run once per
// agent construction, and almost every skill is unchanged between them.
var localScanMemo struct {
	mu sync.Mutex
	m  map[[sha256.Size]byte]string // content hash -> flag message ("" = clean)
}

func resetScanMemo() {
	localScanMemo.mu.Lock()
	localScanMemo.m = nil
	localScanMemo.mu.Unlock()
}

// localOnlyScan reports whether scanning with the manager's guard config runs
// the local rule scan alone (no sidecar second opinion). Only then is the
// verdict a pure function of the text.
func (sm *SkillManager) localOnlyScan() bool {
	return !guard.IsEnabled(sm.guardCfg.Scan, "skills") || sm.guard == nil || guard.IsLocal(sm.guard)
}

// scanField scans one skill field. When only the local rule scan applies, the
// verdict is memoized by content hash; a sidecar guard is consulted on every
// call so its verdicts and availability are never cached.
func (sm *SkillManager) scanField(ctx context.Context, text string) error {
	if text == "" || !sm.localOnlyScan() {
		return scanText(ctx, text, sm.guard, &sm.guardCfg, "skills")
	}
	key := sha256.Sum256([]byte(text))
	localScanMemo.mu.Lock()
	msg, ok := localScanMemo.m[key]
	localScanMemo.mu.Unlock()
	if ok {
		if msg == "" {
			return nil
		}
		return errors.New(msg)
	}
	err := scanText(ctx, text, sm.guard, &sm.guardCfg, "skills")
	if err == nil || strings.HasPrefix(err.Error(), "content contains ") {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		localScanMemo.mu.Lock()
		if localScanMemo.m == nil || len(localScanMemo.m) >= localScanMemoMax {
			localScanMemo.m = make(map[[sha256.Size]byte]string)
		}
		localScanMemo.m[key] = msg
		localScanMemo.mu.Unlock()
	}
	return err
}

// applyGuardToSkills scans loaded skills and moves flagged auto-load skills to
// the lazy list so they are never injected into the system prompt automatically.
// It runs even without a configured guard — the local rule scan still catches
// pattern injections.
func (sm *SkillManager) applyGuardToSkills() {
	if sm.Result == nil {
		return
	}
	kept := make([]Skill, 0, len(sm.Result.AutoLoad))
	for i := range sm.Result.AutoLoad {
		if sm.scanSkill(context.Background(), &sm.Result.AutoLoad[i]) {
			sm.Result.Lazy = append(sm.Result.Lazy, sm.Result.AutoLoad[i])
		} else {
			kept = append(kept, sm.Result.AutoLoad[i])
		}
	}
	sm.Result.AutoLoad = kept

	for i := range sm.Result.Lazy {
		sm.scanSkill(context.Background(), &sm.Result.Lazy[i])
	}
}

// MarkDirty forces the next Reload() to do a full rescan, bypassing the
// file modification time cache. Call after writing, patching, or deleting
// skill files from outside the SkillManager (e.g. auto-save, import).
func (sm *SkillManager) MarkDirty() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.dirty = true
}

// Reload rescans skill directories and rebuilds the trigger index.
// Call after saving or deleting skills to keep the manager in sync.
func (sm *SkillManager) Reload() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.reloadLocked()
}

// reloadLocked rescans without acquiring the lock. Caller must hold sm.mu.
func (sm *SkillManager) reloadLocked() {
	if sm.dirty {
		// After explicit mutation (save/patch/delete), bypass the file cache
		// to avoid stale results from sub-second mtime granularity.
		sm.Result = ScanDirs(sm.ProjectDir, sm.UserDir, sm.ExtraDirs)
		sm.fileTimes = make(fileCache)
		sm.prevSkills = make(skillCache)
		clearPersistentCache(sm.UserDir)
		sm.dirty = false
	} else {
		sm.Result = scanDirsCached(sm.ProjectDir, sm.UserDir, sm.ExtraDirs, sm.fileTimes, sm.prevSkills)
	}

	// Persist cache for next process invocation.
	// Only the user dir is cached (global skills); project-level skills
	// are re-scanned on each project switch.
	savePersistentCache(sm.UserDir, sm.ProjectDir, sm.fileTimes, sm.prevSkills)

	// Scan first so flagged auto-load skills are demoted before the
	// trigger matchers are built.
	sm.applyGuardToSkills()
	sm.rebuildMatchersLocked()
}

// rebuildMatchersLocked builds the lazy trigger matchers from skills eligible
// for injection (excluding NeedsReview skills). Caller must hold sm.mu.
func (sm *SkillManager) rebuildMatchersLocked() {
	matchable := make([]Skill, 0, len(sm.Result.Lazy))
	for _, s := range sm.Result.Lazy {
		if s.Provenance.NeedsReview {
			continue
		}
		matchable = append(matchable, s)
	}

	// Build index from all lazy skills only (auto-load skills are always in context)
	sm.TrieIndex = BuildTriggerIndex(matchable)

	// Build scoring-based matcher (fixes AND-lock, adds stemming + synonyms)
	sm.ScoredMatcher = NewScoredMatcher(matchable, DefaultScoredConfig())

	// Build vector matcher for semantic skill matching (RP by default, or the
	// opt-in HTTP embedding backend when configured).
	sm.VectorMatcher = NewVectorMatcherWithConfig(matchable, DefaultMatcherConfig, sm.embeddingCfg)
}

// GetResult returns a read-locked copy of the scan result.
func (sm *SkillManager) GetResult() *ScanResult {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.Result == nil {
		return nil
	}
	// Return a shallow copy so callers can iterate safely
	cp := *sm.Result
	return &cp
}

// GetTrieIndex returns the trigger index for read-only use.
// The caller must not modify the returned index.
func (sm *SkillManager) GetTrieIndex() *triggerIndex {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.TrieIndex
}

// RecordUsage marks a skill as used, updating LastUsed and UsageCount.
// Safe for concurrent access. Called when a skill is loaded into context.
func (sm *SkillManager) RecordUsage(name string) {
	sm.mu.Lock()
	found := false
	for i := range sm.Result.AutoLoad {
		if sm.Result.AutoLoad[i].Name == name {
			sm.Result.AutoLoad[i].LastUsed = time.Now().UTC()
			sm.Result.AutoLoad[i].UsageCount++
			found = true
			break
		}
	}
	if !found {
		for i := range sm.Result.Lazy {
			if sm.Result.Lazy[i].Name == name {
				sm.Result.Lazy[i].LastUsed = time.Now().UTC()
				sm.Result.Lazy[i].UsageCount++
				break
			}
		}
	}
	notifier := sm.Notifier
	sm.mu.Unlock()

	if notifier != nil {
		notifier.Notify(SkillEvent{
			Type:      "used",
			SkillName: name,
			Timestamp: time.Now().UTC(),
		})
	}
}

// AllSkills returns a copy of all loaded skills (auto-load + lazy).
// Thread-safe.
func (sm *SkillManager) AllSkills() []Skill {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	var all []Skill
	if sm.Result != nil {
		all = append(all, sm.Result.AutoLoad...)
		all = append(all, sm.Result.Lazy...)
	}
	return all
}

// catalogMaxBytes caps the stable skills catalog in the system head.
const catalogMaxBytes = 4 * 1024

// catalogDescMaxRunes caps each promoted skill's description in the catalog.
const catalogDescMaxRunes = 200

// FormatCatalog renders a cache-stable skills list for the system prompt:
// name plus one-line description for promoted skills. Skills pending review
// are not named — only counted in one closing line pointing at
// `odek skill list` — because the catalog sits in the unwrapped system head
// and a skill name chosen by an untrusted repository (even a 64-character
// hyphenated one) must not reach it. A name that fails ValidateSkillName or
// that the injection scanner flagged is counted the same way. Descriptions
// are flattened to one line, bounded, and passed through
// danger.SanitizeInline so control, bidi and invisible characters are escaped.
// Empty when there are no skills. Truncates at maxBytes (default 4 KiB).
func FormatCatalog(list []Skill, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = catalogMaxBytes
	}
	sorted := append([]Skill(nil), list...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	var b strings.Builder
	header := "# Skills catalog\nNames and one-line descriptions only. Load a body with skill_load when you need the instructions.\n"
	b.WriteString(header)
	n, pending := 0, 0
	for _, s := range sorted {
		if s.Provenance.NeedsReview || s.NameFlagged || ValidateSkillName(s.Name) != nil {
			pending++
			continue
		}
		desc := catalogText(s.Description, catalogDescMaxRunes)
		if desc == "" {
			desc = "(no description)"
		}
		line := fmt.Sprintf("- %s — %s\n", catalogText(s.Name, MaxSkillNameRunes), desc)
		if b.Len()+len(line) > maxBytes {
			break
		}
		b.WriteString(line)
		n++
	}
	if pending > 0 {
		line := fmt.Sprintf("- (%d skill(s) pending review, not listed — the operator can run `odek skill list`)\n", pending)
		if b.Len()+len(line) <= maxBytes {
			b.WriteString(line)
		} else if n == 0 {
			pending = 0
		}
	}
	if n == 0 && pending == 0 {
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// catalogText flattens s to a single line (every Unicode space, line or
// paragraph separator, carriage return and tab becomes one space), bounds it
// to maxRunes with an ellipsis, and escapes control, bidi and invisible
// characters with danger.SanitizeInline.
func catalogText(s string, maxRunes int) string {
	s = strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " ")
	if utf8.RuneCountInString(s) > maxRunes {
		s = string([]rune(s)[:maxRunes]) + "…"
	}
	return danger.SanitizeInline(s)
}

// ── skill_load ─────────────────────────────────────────────────────────

// SkillLoadTool lets the agent load a skill's full content by name.
type SkillLoadTool struct {
	Manager *SkillManager
}

func (t *SkillLoadTool) Name() string { return "skill_load" }

func (t *SkillLoadTool) Description() string {
	return `Load the full content of a skill by name. Returns the skill's complete text including frontmatter and body. Use this when you need detailed instructions for a specific domain.

Skills pinned NeedsReview (pending human review) are refused — their bodies stay withheld until promoted via ` + "`odek skill promote`" + `.

Example: {"name": "docker-build"}`
}

func (t *SkillLoadTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "The name of the skill to load",
			},
		},
		"required": []string{"name"},
	}
}

func (t *SkillLoadTool) Call(args string) (string, error) {
	var input struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(args), &input); err != nil {
		return "", fmt.Errorf("skill_load: parse args: %w", err)
	}
	if input.Name == "" {
		return "", fmt.Errorf("skill_load: name is required")
	}

	// AllSkills snapshots the skill list under the manager's read lock —
	// RecordUsage mutates these entries concurrently under max_tool_parallel.
	for _, s := range t.Manager.AllSkills() {
		if s.Name != input.Name {
			continue
		}
		// Provenance gate: NeedsReview skills stay metadata-visible in
		// listings, but their bodies are withheld from the agent until a
		// human promotes them — an on-demand body read must not bypass
		// the same gate that keeps them out of trigger matching.
		if s.Provenance.NeedsReview {
			return "", fmt.Errorf("skill_load: skill %q is pinned NeedsReview and cannot be loaded until a human reviews and promotes it (odek skill promote %s)", input.Name, input.Name)
		}
		return FormatAsContext(s), nil
	}

	return "", fmt.Errorf("skill_load: skill %q not found", input.Name)
}

// ── skill_list ─────────────────────────────────────────────────────────

// SkillListTool lists all available skills with metadata.
type SkillListTool struct {
	Manager *SkillManager
}

func (t *SkillListTool) Name() string { return "skill_list" }

func (t *SkillListTool) Description() string {
	return `List all available skills with their name, description, quality, and trigger keywords. Optionally filter by topic keyword.

Skills pinned NeedsReview are listed for visibility only — their bodies cannot be loaded until promoted via ` + "`odek skill promote`" + `.

Example (all): {}
Example (filtered): {"filter": "docker"}`
}

func (t *SkillListTool) Schema() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"filter": map[string]any{
				"type":        "string",
				"description": "Optional filter: only show skills matching this topic keyword",
			},
		},
	}
}

func (t *SkillListTool) Call(args string) (string, error) {
	var input struct {
		Filter string `json:"filter,omitempty"`
	}
	json.Unmarshal([]byte(args), &input) // ignore error — Filter stays empty

	skills := t.Manager.AllSkills()

	var b strings.Builder
	b.WriteString("Available skills:\n\n")

	for _, s := range skills {
		if input.Filter != "" {
			// Do not let filter queries probe withheld metadata of unreviewed skills.
			if s.Provenance.NeedsReview || !containsKeyword(s.Trigger.TopicKeywords, input.Filter) {
				continue
			}
		}

		if s.Provenance.NeedsReview {
			name := s.Name
			nameRedacted := s.NameFlagged || ValidateSkillName(s.Name) != nil
			if nameRedacted {
				name = "(flagged-name)"
			} else {
				name = danger.SanitizeInline(name)
			}
			fmt.Fprintf(&b, "  %-20s [%s]  (metadata withheld pending operator review)\n", name, s.Quality)
			if nameRedacted && s.Source.Path != "" {
				fmt.Fprintf(&b, "  %-20s  [needs review] body withheld until promoted (human runs: odek skill promote --path %s)\n", "", danger.SanitizeInline(s.Source.Path))
			} else {
				fmt.Fprintf(&b, "  %-20s  [needs review] body withheld until promoted (human runs: odek skill promote %s)\n", "", name)
			}
			b.WriteString("\n")
			continue
		}

		fmt.Fprintf(&b, "  %-20s [%s]  %s\n", s.Name, s.Quality, s.Description)
		if len(s.Trigger.TopicKeywords) > 0 {
			fmt.Fprintf(&b, "  %-20s  triggers on: %s\n", "", strings.Join(s.Trigger.TopicKeywords, ", "))
		}
		b.WriteString("\n")
	}

	return strings.TrimRight(b.String(), "\n"), nil
}

func containsKeyword(kws []string, filter string) bool {
	filter = strings.ToLower(strings.TrimSpace(filter))
	if filter == "" {
		return true
	}
	for _, kw := range kws {
		if strings.Contains(strings.ToLower(kw), filter) {
			return true
		}
	}
	return false
}

// ── skill deletion (human CLI; agent-facing skill_delete tool removed
// with the self-learning feature) ─────────────────────────────────────

// DeleteSkill removes a skill's file (or directory) from disk and reloads
// the manager. The skill may live in either the user or the project dir;
// the file's parent directory is removed, mirroring the loader's
// one-directory-per-skill layout.
func (sm *SkillManager) DeleteSkill(name string) error {
	skillPath, err := findAnySkillPath(sm, name)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Dir(skillPath)); err != nil {
		return fmt.Errorf("skill delete: remove: %w", err)
	}
	sm.MarkDirty()
	sm.Reload()
	sm.mu.RLock()
	notifier := sm.Notifier
	sm.mu.RUnlock()
	if notifier != nil {
		notifier.Notify(SkillEvent{
			Type:      "deleted",
			SkillName: name,
			Timestamp: time.Now().UTC(),
		})
	}
	return nil
}

// findAnySkillPath searches for a skill under sm.mu.RLock and returns its file path.
func findAnySkillPath(sm *SkillManager, name string) (string, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.Result == nil {
		return "", fmt.Errorf("skill %q not found", name)
	}
	for i := range sm.Result.AutoLoad {
		if sm.Result.AutoLoad[i].Name == name {
			return sm.Result.AutoLoad[i].Source.Path, nil
		}
	}
	for i := range sm.Result.Lazy {
		if sm.Result.Lazy[i].Name == name {
			return sm.Result.Lazy[i].Source.Path, nil
		}
	}
	return "", fmt.Errorf("skill %q not found", name)
}
