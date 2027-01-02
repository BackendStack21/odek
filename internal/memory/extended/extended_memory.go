package extended

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BackendStack21/odek/internal/embedding"
	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/redact"
)

// ExtendedMemory orchestrates atom storage, embedding, extraction, recall,
// and eviction for the Extended Memory subsystem.
type ExtendedMemory struct {
	cfg        Config
	store      *AtomStore
	index      *atomVectorIndex
	extractor  *Extractor
	recall     *Recall
	evictor    Evictor
	quarantine *Quarantine
	userModel  *UserModel
	assoc      *Associations
	predictor  *Predictor
	llm        LLMClient

	// llmTimeout is the deadline for background LLM calls (predictor,
	// per-turn extraction). It follows the memory LLM client's own
	// per-request timeout when the client exposes one, so a slow provider
	// (e.g. a concurrency-limited coding-plan endpoint queuing behind the
	// main call) is not cut off at an arbitrary hard-coded mark.
	llmTimeout time.Duration

	guard    guard.Guard
	guardCfg guard.Config

	dir     string
	mu      sync.RWMutex
	session string
	project string

	// testCapBytes overrides cfg.MaxSizeMB in tests. 0 means use cfg.
	testCapBytes int64

	closeOnce      sync.Once
	pendingWg      sync.WaitGroup
	userStateTurns int

	recentUserMessages []string
	recentMu           sync.Mutex

	// lastFollowUps holds the high-confidence predicted intents captured
	// during the most recent recall, surfaced as follow-up suggestions.
	followUpsMu   sync.Mutex
	lastFollowUps []PredictedIntent

	// nudgeMu serializes TakeNudges so concurrent takers cannot both spend
	// the same daily budget.
	nudgeMu sync.Mutex

	inferenceMu  sync.Mutex
	closed       bool
	inferRunning bool

	// stats holds the atomic recall-failure counters backing Stats().
	stats recallStats
}

const recentUserMessageLimit = 10

// defaultLLMTimeout bounds background memory LLM calls when the client does
// not expose its own per-request timeout (test fakes, custom clients).
const defaultLLMTimeout = 30 * time.Second

// timeoutHinter is implemented by LLM clients that can report their
// per-request HTTP timeout (*llm.Client does).
type timeoutHinter interface {
	RequestTimeout() time.Duration
}

// llmDeadline returns the deadline for background LLM calls: the client's
// own per-request timeout when available and longer than the default, the
// default otherwise.
func llmDeadline(llm LLMClient) time.Duration {
	if h, ok := llm.(timeoutHinter); ok {
		if t := h.RequestTimeout(); t > defaultLLMTimeout {
			return t
		}
	}
	return defaultLLMTimeout
}

// New creates an ExtendedMemory instance rooted at dir.
func New(dir string, llm LLMClient, cfg Config) *ExtendedMemory {
	return newExtended(dir, llm, cfg, true)
}

// NewForMaintenance opens the store like New but without the startup
// eviction of expired quarantine entries, so an operator command that only
// reports (stats, quarantine, prune --dry-run) changes nothing on open;
// Prune evicts explicitly.
func NewForMaintenance(dir string, llm LLMClient, cfg Config) *ExtendedMemory {
	return newExtended(dir, llm, cfg, false)
}

func newExtended(dir string, llm LLMClient, cfg Config, evictOnOpen bool) *ExtendedMemory {
	cfg = Resolve(cfg)
	store := NewAtomStore(dir)
	newEmb := func() embedding.TextEmbedder {
		return embedding.New(cfg.Embedding, vectorDim)
	}
	index := newAtomVectorIndex(dir, newEmb, func() ([]MemoryAtom, error) {
		return store.List()
	})
	em := &ExtendedMemory{
		cfg:        cfg,
		dir:        dir,
		store:      store,
		index:      index,
		extractor:  NewExtractor(llm, cfg),
		recall:     NewRecall(store, index, llm, cfg),
		evictor:    newEvictor(cfg),
		quarantine: NewQuarantine(dir),
		userModel:  NewUserModelWithStore(dir, llm, cfg),
		assoc:      NewAssociationsWithDir(dir),
		predictor:  NewPredictor(llm, cfg),
		llm:        llm,
	}
	em.llmTimeout = llmDeadline(llm)
	em.recall.SetPredictor(em.predictor)
	em.recall.SetFollowUpSink(em.setLastFollowUps)
	em.assoc.SetExists(func(id string) bool {
		_, err := store.Get(id)
		return !errors.Is(err, ErrAtomNotFound)
	})
	em.assoc.SetRecency(func() map[string]time.Time {
		atoms, err := store.List()
		if err != nil {
			return nil
		}
		m := make(map[string]time.Time, len(atoms))
		for _, a := range atoms {
			m[a.ID] = a.CreatedAt
		}
		return m
	})
	em.recall.stats = &em.stats
	// The rerank breaker outlives this instance: serve and Telegram build a
	// new agent per connection, run or message, and each one opens the
	// directory again.
	em.recall.breaker = rerankBreakerFor(dir)
	// Wire the hygiene sweep's atom-existence checker to the live atom store,
	// before Load runs it. Only a definitive not-found counts as missing —
	// transient read errors must not cause the sweep to drop entries.
	em.userModel.SetAtomChecker(func(id string) bool {
		_, err := store.Get(id)
		if err == nil {
			return true
		}
		return !strings.Contains(err.Error(), "not found")
	})
	// A maintenance open is report-only: it must not sweep (and persist) the
	// pending-review queue.
	em.userModel.noSweep = !evictOnOpen
	_ = em.userModel.Load()
	if !evictOnOpen {
		// Listing the quarantine also evicts expired entries when a TTL is
		// set (Quarantine.loadLocked); a maintenance open keeps the TTL at
		// zero so nothing is dropped until Prune evicts explicitly with
		// the configured TTL.
		em.quarantine.SetTTLDays(0)
		return em
	}
	em.quarantine.SetTTLDays(cfg.QuarantineTTLDays)
	if removed, err := em.quarantine.EvictExpired(cfg.QuarantineTTLDays); err != nil {
		log.Printf("extended memory: startup quarantine eviction failed: %v", err)
	} else if removed > 0 {
		log.Printf("extended memory: evicted %d expired quarantined atom(s) at startup", removed)
	}
	return em
}

// Enabled reports whether Extended Memory is active.
func (em *ExtendedMemory) Enabled() bool {
	return em != nil && em.cfg.Enabled != nil && *em.cfg.Enabled
}

// SetGuard installs the shared prompt-injection detector and propagates it to
// the user-model and recall sub-components. The extractor is deliberately not
// guarded: atoms are scanned once at persistence time in addAtom, which
// quarantines rejections for human review instead of dropping them.
func (em *ExtendedMemory) SetGuard(g guard.Guard, cfg guard.Config) {
	if em == nil {
		return
	}
	em.mu.Lock()
	em.guard = g
	em.guardCfg = cfg
	em.mu.Unlock()
	if em.userModel != nil {
		em.userModel.SetGuard(g, cfg)
	}
	if em.recall != nil {
		em.recall.SetGuard(g, cfg)
	}
}

// scanContent runs the guard against an extended-memory-scoped input.
func (em *ExtendedMemory) scanContent(ctx context.Context, content string) error {
	em.mu.RLock()
	g, cfg := em.guard, em.guardCfg
	em.mu.RUnlock()
	if err := guard.ScanContentWithScope(ctx, content, g, &cfg, "memory"); err != nil {
		return fmt.Errorf("extended memory: %v", err)
	}
	return nil
}

// SetSessionContext sets the current session and project identifiers.
func (em *ExtendedMemory) SetSessionContext(sessionID, project string) {
	if em == nil {
		return
	}
	em.mu.Lock()
	defer em.mu.Unlock()
	em.session = sessionID
	em.project = project
}

// setLastFollowUps replaces the captured follow-up suggestions. It is the
// sink wired into Recall so every recall refreshes the list; a nil slice
// clears it.
func (em *ExtendedMemory) setLastFollowUps(intents []PredictedIntent) {
	em.followUpsMu.Lock()
	defer em.followUpsMu.Unlock()
	em.lastFollowUps = intents
}

// LastFollowUps returns a copy of the predicted follow-up intents captured
// during the most recent recall, or nil when none were captured.
func (em *ExtendedMemory) LastFollowUps() []PredictedIntent {
	if em == nil {
		return nil
	}
	em.followUpsMu.Lock()
	defer em.followUpsMu.Unlock()
	out := make([]PredictedIntent, len(em.lastFollowUps))
	copy(out, em.lastFollowUps)
	return out
}

// AddAtom manually adds an atom. Manual adds are treated as user-approved.
func (em *ExtendedMemory) AddAtom(ctx context.Context, atom MemoryAtom) error {
	return em.addAtoms(ctx, []MemoryAtom{atom}, false)
}

// addAtoms is the persistence path for all atoms. The guard scan runs before
// anything is stored, regardless of trust boundary. A scan rejection does NOT
// drop the atom: it is quarantined with a scan_rejected reason so a human can
// review guard false positives (odek memory extended quarantine/promote)
// instead of silently losing memories. skipScan is reserved for PromoteAtom,
// where a human has explicitly approved the atom after review — without the
// bypass, a guard-rejected atom could never be promoted.
//
// The vector index is marked dirty once for the whole batch and association
// building runs only after every atom is stored, so a turn that extracts M
// atoms costs a single index rebuild instead of M.
func (em *ExtendedMemory) addAtoms(ctx context.Context, atoms []MemoryAtom, skipScan bool) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	dedupThreshold := float32(0)
	if em.cfg.SemanticDedupThreshold != nil {
		dedupThreshold = *em.cfg.SemanticDedupThreshold
	}
	if dedupThreshold > 0 {
		// Refresh the index once for the whole batch so semantic dedup
		// searches see the pre-batch corpus. This is a no-op when the index
		// is already fresh, so the one-rebuild-per-batch invariant (the
		// single markDirty after the adds) is preserved.
		em.index.ensureFresh()
	}
	var firstErr error
	stored := make([]MemoryAtom, 0, len(atoms))
	for _, atom := range atoms {
		NormalizeAtom(&atom)
		atom.Text = redact.RedactSecrets(atom.Text)
		if atom.SourceClass == SourceUserSaid {
			// Manual addition through the tool/API is explicitly approved.
			atom.SourceClass = SourceUserApproved
		}
		if atom.ID == "" {
			id, err := generateAtomID()
			if err != nil {
				return fmt.Errorf("extended memory: generate id: %w", err)
			}
			atom.ID = id
		}

		// Keep the caller-supplied context: extraction runs in the background
		// and the shared session fields may have moved on by the time atoms
		// are stored. Only fill in what the caller left empty.
		if atom.Context.SessionID == "" || atom.Context.Project == "" {
			em.mu.RLock()
			if atom.Context.SessionID == "" {
				atom.Context.SessionID = em.session
			}
			if atom.Context.Project == "" {
				atom.Context.Project = em.project
			}
			em.mu.RUnlock()
		}

		// Security scan before persistence, regardless of trust boundary.
		if !skipScan {
			if err := em.scanContent(ctx, atom.Text); err != nil {
				reason := "scan_rejected: " + err.Error()
				if len(reason) > 200 {
					reason = reason[:200]
				}
				// Quarantine counts toward max_size_mb, so the cap must be
				// enforced on this path too, or a rejection storm can wedge
				// the store.
				if cerr := em.enforceCap(ctx, projectedAtomSize(atom)); cerr != nil {
					log.Printf("extended memory: cap enforcement failed: %v", cerr)
					if firstErr == nil {
						firstErr = cerr
					}
					continue
				}
				if qerr := em.quarantine.StoreWithReason(atom, reason); qerr != nil {
					log.Printf("extended memory: quarantine store failed: %v", qerr)
					if firstErr == nil {
						firstErr = qerr
					}
					continue
				}
				log.Printf("extended memory: atom quarantined after guard rejection: %v", err)
				continue
			}
		}

		incoming := projectedAtomSize(atom)
		if err := em.enforceCap(ctx, incoming); err != nil {
			log.Printf("extended memory: cap enforcement failed: %v", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		// Tainted atoms go to quarantine instead of the live store.
		if IsTaintedSourceClass(atom.SourceClass) {
			if err := em.quarantine.Store(atom); err != nil {
				log.Printf("extended memory: quarantine store failed: %v", err)
				if firstErr == nil {
					firstErr = err
				}
			}
			continue
		}

		if err := em.ensureDir(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// Exact-match dedup: a re-stated fact refreshes the existing live atom
		// (new CreatedAt, higher confidence, original ID) instead of
		// appending a duplicate with a fresh random ID. When no exact match
		// exists, a semantic tier refreshes a near-duplicate live atom whose
		// similarity reaches semantic_dedup_threshold.
		if existing, ok, err := em.findDuplicateAtom(atom); err != nil {
			log.Printf("extended memory: dedup lookup failed: %v", err)
		} else if ok {
			atom = refreshDuplicate(existing, atom)
		} else if dedupThreshold > 0 {
			if existing, found := em.findSemanticDuplicate(atom, dedupThreshold, stored); found {
				atom = refreshDuplicate(existing, atom)
			}
		}
		if err := em.store.Add(atom, em.cfg.AtomMaxChars); err != nil {
			log.Printf("extended memory: atom store add failed: %v", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		em.userModel.Update(atom)
		stored = append(stored, atom)
	}
	if len(stored) == 0 {
		return firstErr
	}

	// One index invalidation for the whole batch: the first association
	// search below triggers a single rebuild that already sees every new
	// atom, and subsequent searches reuse the fresh index.
	em.index.markDirty()
	if em.cfg.AssociationsEnabled != nil && *em.cfg.AssociationsEnabled {
		for _, atom := range stored {
			atom.Context.RelatedAtomIDs = em.buildAssociations(atom)
			// Metadata-only update: must NOT re-dirty the index.
			if err := em.store.Add(atom, em.cfg.AtomMaxChars); err != nil {
				log.Printf("extended memory: association context update failed: %v", err)
			}
		}
		_ = em.assoc.Persist()
	}
	return firstErr
}

// refreshDuplicate merges an incoming atom into the existing live atom it
// duplicates: the original ID is kept, CreatedAt is refreshed, and the higher
// confidence wins.
func refreshDuplicate(existing, incoming MemoryAtom) MemoryAtom {
	existing.CreatedAt = incoming.CreatedAt
	if incoming.Confidence > existing.Confidence {
		existing.Confidence = incoming.Confidence
	}
	return existing
}

// findSemanticDuplicate returns the live atom most similar to atom when its
// cosine similarity reaches threshold. The vector index (refreshed once per
// batch) covers atoms stored before this batch; atoms stored earlier in the
// same batch are not yet indexed, so they are compared by embedding both
// texts directly.
func (em *ExtendedMemory) findSemanticDuplicate(atom MemoryAtom, threshold float32, batchStored []MemoryAtom) (MemoryAtom, bool) {
	best := threshold
	var match MemoryAtom
	found := false
	for _, c := range em.index.searchCurrent(atom.Text, 1) {
		if c.Score < best {
			continue
		}
		existing, err := em.store.Get(c.ID)
		if err != nil {
			continue // stale index entry (evicted/removed atom)
		}
		best, match, found = c.Score, existing, true
	}
	for _, prev := range batchStored {
		if score := em.index.similarity(prev.Text, atom.Text); score >= best {
			best, match, found = score, prev, true
		}
	}
	return match, found
}

// findDuplicateAtom returns the live atom with the same normalized text as
// atom, if any. Exact normalized match only — no similarity search.
func (em *ExtendedMemory) findDuplicateAtom(atom MemoryAtom) (MemoryAtom, bool, error) {
	atoms, err := em.store.List()
	if err != nil {
		return MemoryAtom{}, false, err
	}
	want := normalizeAtomText(atom.Text)
	for _, a := range atoms {
		if normalizeAtomText(a.Text) == want {
			return a, true, nil
		}
	}
	return MemoryAtom{}, false, nil
}

// UserStateStyle returns the inferred style state for style mirroring, or nil
// if style mirroring is disabled or no style has been inferred.
func (em *ExtendedMemory) UserStateStyle() *StyleState {
	if em == nil || !em.Enabled() || em.userModel == nil {
		return nil
	}
	if em.cfg.StyleMirroringEnabled == nil || !*em.cfg.StyleMirroringEnabled {
		return nil
	}
	style := em.userModel.State().Style
	if styleEmpty(style) {
		return nil
	}
	return &style
}

// projectedAtomSize estimates the on-disk bytes this atom will consume.
func projectedAtomSize(atom MemoryAtom) int64 {
	return int64(len(atom.Text)) + 256
}

// AddAtoms adds multiple atoms in one call. It batches embeddings indirectly
// by marking the index dirty once at the end. Per-atom failures are logged
// and tolerated: the remaining atoms are still stored.
func (em *ExtendedMemory) AddAtoms(ctx context.Context, atoms []MemoryAtom) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	if len(atoms) == 0 {
		return nil
	}
	if err := em.addAtoms(ctx, atoms, false); err != nil {
		log.Printf("extended memory: batch add incomplete: %v", err)
	}
	return nil
}

// buildAssociations links a new atom to related atoms and returns the
// related ids to record on its atoms.json entry (relatedForRecord).
func (em *ExtendedMemory) buildAssociations(atom MemoryAtom) []string {
	if em.assoc == nil {
		return nil
	}
	atoms, err := em.store.List()
	if err != nil {
		log.Printf("extended memory: list atoms for associations failed: %v", err)
		return em.relatedForRecord(atom.ID, nil)
	}
	// Temporal: adjacent turns in the same session. The turn counter starts
	// over with every agent (Telegram builds one per message, `odek
	// continue` one per run), so a long session can hold any number of atoms
	// within the window: link only the nearest turns, newest first.
	var temporal []MemoryAtom
	for _, other := range atoms {
		if other.ID == atom.ID {
			continue
		}
		if other.Context.SessionID == "" || other.Context.SessionID != atom.Context.SessionID {
			continue
		}
		if abs(other.Context.Turn-atom.Context.Turn) <= 2 {
			temporal = append(temporal, other)
		}
	}
	// atoms is newest first; the stable sort keeps that order within a turn
	// distance.
	sort.SliceStable(temporal, func(i, j int) bool {
		return abs(temporal[i].Context.Turn-atom.Context.Turn) < abs(temporal[j].Context.Turn-atom.Context.Turn)
	})
	if len(temporal) > maxTemporalLinksPerAtom {
		temporal = temporal[:maxTemporalLinksPerAtom]
	}
	for _, other := range temporal {
		em.assoc.Link(atom.ID, other.ID)
	}
	// Task: same project and durable task-related types.
	taskTypes := map[string]bool{TypeGoal: true, TypeDecision: true, TypeConvention: true, TypeIntent: true}
	if atom.Context.Project != "" && taskTypes[atom.Type] {
		// atoms is newest first, so the cap keeps the most recent task atoms.
		linked := 0
		for _, other := range atoms {
			if other.ID == atom.ID {
				continue
			}
			if other.Context.Project == atom.Context.Project && taskTypes[other.Type] {
				em.assoc.Link(atom.ID, other.ID)
				if linked++; linked >= maxTaskLinksPerAtom {
					break
				}
			}
		}
	}
	// Semantic: top-K cosine neighbours.
	k := em.cfg.AssociationSemanticTopK
	if k > 0 && em.index != nil {
		candidates := em.index.search(atom.Text, k+1)
		for _, c := range candidates {
			if c.ID == atom.ID {
				continue
			}
			if c.Score >= em.cfg.SemanticSearchMinScore {
				em.assoc.Link(atom.ID, c.ID)
			}
		}
	}
	return em.relatedForRecord(atom.ID, atoms)
}

// relatedForRecord returns the related ids recorded on an atom's atoms.json
// entry: every linked atom while there are at most maxLinksPerAtom, otherwise
// the newest maxLinksPerAtom of them (atoms is newest first), so a record
// never grows with the atom's link count. A refreshed duplicate keeps its old
// id, which may already hold many links. The result is sorted by id.
func (em *ExtendedMemory) relatedForRecord(id string, atoms []MemoryAtom) []string {
	related := em.assoc.Related(id)
	if len(related) <= maxLinksPerAtom {
		return related
	}
	if atoms == nil {
		return related[:maxLinksPerAtom]
	}
	linked := make(map[string]bool, len(related))
	for _, r := range related {
		linked[r] = true
	}
	out := make([]string, 0, maxLinksPerAtom)
	for _, a := range atoms {
		if linked[a.ID] {
			out = append(out, a.ID)
			if len(out) == maxLinksPerAtom {
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func abs(a int) int {
	if a < 0 {
		return -a
	}
	return a
}

// inferUserState runs the background user-model inference goroutine.
func (em *ExtendedMemory) inferUserState(ctx context.Context) {
	if em == nil || em.userModel == nil {
		return
	}
	if err := em.userModel.Infer(ctx); err != nil {
		log.Printf("extended memory: user-state inference failed: %v", err)
	}
}

// triggerBackgroundInference starts a goroutine to infer the user model if
// the turn interval is reached or the focus shifted. Only one inference runs
// at a time: concurrent triggers are coalesced so overlapping Infer runs
// cannot pile up duplicate pending-review entries.
func (em *ExtendedMemory) triggerBackgroundInference() {
	if em == nil || !em.Enabled() || em.userModel == nil || !em.userModel.Enabled() {
		return
	}
	em.inferenceMu.Lock()
	if em.closed || em.inferRunning {
		em.inferenceMu.Unlock()
		return
	}
	em.inferRunning = true
	em.pendingWg.Add(1)
	em.inferenceMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), em.llmTimeout)
	go func() {
		defer func() {
			cancel()
			em.inferenceMu.Lock()
			em.inferRunning = false
			em.inferenceMu.Unlock()
			em.pendingWg.Done()
		}()
		em.inferUserState(ctx)
	}()
}

// ConfirmPendingReview applies a pending review to the user model.
func (em *ExtendedMemory) ConfirmPendingReview(id string) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	if em.userModel == nil {
		return fmt.Errorf("extended memory: user model not initialized")
	}
	return em.userModel.ConfirmPendingReview(id)
}

// RejectPendingReview removes a pending review from the user model.
func (em *ExtendedMemory) RejectPendingReview(id string) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	if em.userModel == nil {
		return fmt.Errorf("extended memory: user model not initialized")
	}
	return em.userModel.RejectPendingReview(id)
}

// ListPendingReview lists pending user-model inferences.
func (em *ExtendedMemory) ListPendingReview() ([]PendingReview, error) {
	if em == nil {
		return nil, nil
	}
	if em.userModel == nil {
		return nil, nil
	}
	return em.userModel.ListPendingReview(), nil
}

// FormatUserStateContext returns formatted user-model context.
func (em *ExtendedMemory) FormatUserStateContext(ctx context.Context) string {
	if em == nil || !em.Enabled() || em.userModel == nil {
		return ""
	}
	return em.userModel.Summary()
}

// ReturnAfterBreak generates a resume summary from recent atoms and the user
// model. It returns empty string if there is no data or the feature is disabled.
func (em *ExtendedMemory) ReturnAfterBreak(ctx context.Context) string {
	if em == nil || !em.Enabled() || em.userModel == nil || em.llm == nil {
		return ""
	}
	if em.cfg.ProactiveReturnAfterBreak == nil || !*em.cfg.ProactiveReturnAfterBreak {
		return ""
	}
	atoms, err := em.store.List()
	if err != nil {
		log.Printf("extended memory: return after break list failed: %v", err)
		return ""
	}
	// Use the most recent trusted atoms (up to 5). List returns newest first.
	var recent []MemoryAtom
	for i := 0; i < len(atoms) && len(recent) < 5; i++ {
		if IsTaintedSourceClass(atoms[i].SourceClass) {
			continue
		}
		recent = append(recent, atoms[i])
	}
	if len(recent) == 0 {
		return ""
	}
	state := em.userModel.State()
	stateJSON, _ := json.Marshal(state)
	recentJSON, _ := json.Marshal(recent)
	prompt := fmt.Sprintf(`You are a context-resumption system. The user is returning after a break. Summarize where they left off and what the next likely step is, based on the recent atoms and user model. Be concise (1-2 sentences). Return only the summary.

Recent atoms: %s
User model: %s`, recentJSON, stateJSON)
	resp, err := em.llm.SimpleCall(ctx,
		"You are a context-resumption system. Return only a concise summary.",
		prompt,
	)
	if err != nil {
		log.Printf("extended memory: return after break LLM failed: %v", err)
		return ""
	}
	resp = strings.TrimSpace(resp)
	if resp == "" {
		return ""
	}
	// The summary is injected into the system prompt; like AnaphoraResolve,
	// drop LLM output the injection guard rejects.
	if err := em.scanContent(ctx, resp); err != nil {
		log.Printf("extended memory: return after break output rejected: %v", err)
		return ""
	}
	return "\n═══ WHERE YOU LEFT OFF ═══\n" + resp + "\n─────────────────────────\n"
}

var pronounRE = regexp.MustCompile(`(?i)\b(it|that|this|them|those)\b`)

// AnaphoraResolve replaces the first pronoun in a user message with the
// most likely antecedent from recent trusted atoms when the semantic score
// is high enough. It returns the resolved message and true when a replacement
// happened, otherwise the original message and false.
func (em *ExtendedMemory) AnaphoraResolve(ctx context.Context, msg string) (string, bool) {
	if em == nil || !em.Enabled() || em.recall == nil || em.cfg.AnaphoraResolutionEnabled == nil || !*em.cfg.AnaphoraResolutionEnabled {
		return msg, false
	}
	// Untrusted wrapper blocks are dropped before any pronoun is located: a
	// rewrite inside a wrapper tag would break it, and the wrapped body would
	// then pass later stripping as if the user had said it. Extraction strips
	// them anyway, so nothing trusted is lost.
	msg = StripUntrustedWrappers(msg)
	if !pronounRE.MatchString(msg) {
		return msg, false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// queryAtomsScored already filters by min score and ranks by the blended
	// similarity/retention score, so the top candidate is the antecedent. The
	// paid LLM rerank is skipped: the blended order is what picks it, and a
	// rerank per pronoun-bearing turn would only add cost. The search uses the
	// bounded principal text, like recall: embedding takes no context, so an
	// unbounded paste would be embedded whole on every such turn. The pronoun
	// is still replaced in the whole message below.
	scored, err := em.recall.queryAtomsScored(ctx, principalQuery(msg), true)
	if err != nil || len(scored) == 0 {
		return msg, false
	}

	loc := pronounRE.FindStringIndex(msg)
	if loc == nil {
		return msg, false
	}
	resolved := msg[:loc[0]] + scored[0].atom.Text + msg[loc[1]:]
	if err := em.scanContent(context.Background(), resolved); err != nil {
		log.Printf("extended memory: anaphora resolution rejected by scan: %v", err)
		return msg, false
	}
	return resolved, true
}

// openLoopTypes are the atom types that represent unresolved threads: user
// questions that went unanswered and stated goals/intentions.
var openLoopTypes = map[string]bool{
	TypeQuestion: true,
	TypeGoal:     true,
	TypeIntent:   true,
}

// OpenLoops returns trusted question/goal/intent atoms, newest first, capped
// at limit (limit <= 0 returns all). It lists the store directly instead of
// running a semantic query: open loops are a recency-ordered data view, so
// the embedding search, min-score filtering, and LLM rerank of the recall
// pipeline would only add cost without improving the answer.
func (em *ExtendedMemory) OpenLoops(ctx context.Context, limit int) ([]MemoryAtom, error) {
	if em == nil || !em.Enabled() {
		return nil, nil
	}
	atoms, err := em.store.List() // newest first
	if err != nil {
		return nil, fmt.Errorf("extended memory: open loops list: %w", err)
	}
	out := make([]MemoryAtom, 0, len(atoms))
	for _, atom := range atoms {
		if !openLoopTypes[atom.Type] || IsTaintedSourceClass(atom.SourceClass) {
			continue
		}
		out = append(out, atom)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// SearchAtoms performs an explicit semantic search and returns ranked atoms.
func (em *ExtendedMemory) SearchAtoms(ctx context.Context, query string) ([]MemoryAtom, error) {
	if em == nil || !em.Enabled() {
		return nil, nil
	}
	atoms, err := em.recall.queryAtoms(ctx, query)
	if err != nil {
		log.Printf("extended memory: search_atoms failed: %v", err)
		return nil, err
	}
	out := make([]MemoryAtom, 0, len(atoms))
	for _, atom := range atoms {
		if err := em.scanContent(ctx, atom.Text); err != nil {
			log.Printf("extended memory: search_atoms skipped guard-rejected atom %s: %v", atom.ID, err)
			continue
		}
		atom.Context.RelatedAtomIDs = em.assoc.Related(atom.ID)
		out = append(out, atom)
	}
	return out, nil
}

// ForgetAtom removes an atom by ID from both the live store and quarantine.
// An atom that exists in only one of them is still reported as forgotten; an
// error is returned only when the ID is found in neither.
func (em *ExtendedMemory) ForgetAtom(id string) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	storeErr := em.store.Remove(id)
	quarantineErr := em.quarantine.Forget(id)
	if storeErr != nil && quarantineErr != nil {
		return storeErr
	}
	em.assoc.RemoveAtom(id)
	_ = em.assoc.Persist()
	em.index.markDirty()
	return nil
}

// PromoteAtom moves an atom from quarantine into the live store with
// SourceUserApproved. This is the human-gated escape hatch for tainted and
// guard-rejected atoms. The guard rescan is skipped: the human review IS the
// approval, and a rescan would reject guard false positives again.
func (em *ExtendedMemory) PromoteAtom(id string) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	atom, err := em.quarantine.Promote(id)
	if err != nil {
		return err
	}
	atom.SourceClass = SourceUserApproved
	if err := em.addAtoms(context.Background(), []MemoryAtom{atom}, true); err != nil {
		return err
	}
	_ = em.quarantine.Forget(id)
	em.index.markDirty()
	return nil
}

// PinAtom pins a live atom by ID so it is never evicted.
func (em *ExtendedMemory) PinAtom(id string) error {
	if em == nil || !em.Enabled() {
		return fmt.Errorf("extended memory: disabled")
	}
	return em.store.Pin(id, true)
}

// FormatExtendedContext returns formatted Extended Memory context for the
// query, or empty string if nothing matches or Extended Memory is disabled.
//
// The query is a user turn as the loop sees it, which can carry wrapped
// untrusted content (@-refs, attachments, --ctx files, forwards, voice
// transcripts, photo captions and descriptions, a fenced delegated task).
// The local vector search embeds the turn with that content unwrapped
// (recallSearchText), so it may decide which trusted atoms surface. The
// memory LLM (intent prediction and rerank) only ever sees the principal's
// own words (principalQuery). A turn with no principal words gets the vector
// search alone: no memory-LLM call, and the previous turn's follow-up
// suggestions are cleared. A turn with no text at all makes no recall.
func (em *ExtendedMemory) FormatExtendedContext(ctx context.Context, query string) string {
	if em == nil || !em.Enabled() {
		return ""
	}
	principal := principalQuery(query)
	search := recallSearchText(query)
	if principal == "" {
		em.recall.clearFollowUps()
	}
	if search == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	em.recentMu.Lock()
	recent := make([]string, len(em.recentUserMessages))
	copy(recent, em.recentUserMessages)
	em.recentMu.Unlock()

	context, err := em.recall.queryTurn(ctx, principal, search, recent, em.userModel.State())
	if err != nil {
		log.Printf("extended memory: format context failed: %v", err)
		return ""
	}
	return context
}

// FormatContext is an alias for FormatExtendedContext.
func (em *ExtendedMemory) FormatContext(ctx context.Context, query string) string {
	return em.FormatExtendedContext(ctx, query)
}

// OnUserMessage extracts atoms from a user message and stores them. The turn
// is remembered for later predictions as the principal's own words only
// (principalQuery); extraction strips untrusted regions itself.
func (em *ExtendedMemory) OnUserMessage(ctx AtomContext, msg string) {
	if em == nil || !em.Enabled() {
		return
	}
	principal := principalQuery(msg)

	em.mu.Lock()
	if ctx.SessionID != "" {
		em.session = ctx.SessionID
	} else {
		// Stamp the shared session context so every stored atom can be
		// traced to the session it came from.
		ctx.SessionID = em.session
	}
	if ctx.Project != "" {
		em.project = ctx.Project
	} else {
		ctx.Project = em.project
	}
	em.userStateTurns++
	triggerInference := em.userModel.Enabled() && (em.userStateTurns%em.cfg.UserStateTurnInterval == 0 || em.userModel.FocusChanged())
	if em.userModel.FocusChanged() {
		em.userModel.ResetFocusChanged()
	}
	em.mu.Unlock()

	if principal != "" {
		em.recentMu.Lock()
		em.recentUserMessages = append(em.recentUserMessages, principal)
		if len(em.recentUserMessages) > recentUserMessageLimit {
			em.recentUserMessages = em.recentUserMessages[len(em.recentUserMessages)-recentUserMessageLimit:]
		}
		em.recentMu.Unlock()
	}

	if em.cfg.AutoExtractPerTurn == nil || !*em.cfg.AutoExtractPerTurn {
		return
	}

	c, cancel := context.WithTimeout(context.Background(), em.llmTimeout)
	defer cancel()
	atoms, err := em.extractor.Extract(c, msg)
	if err != nil {
		log.Printf("extended memory: user message extraction failed: %v", err)
		return
	}
	for i := range atoms {
		atoms[i].Context = ctx
	}
	if err := em.addAtoms(c, atoms, false); err != nil {
		log.Printf("extended memory: batch atom add failed: %v", err)
	}

	if triggerInference {
		em.triggerBackgroundInference()
	}
}

func (em *ExtendedMemory) maxCapBytes() int64 {
	if em.testCapBytes > 0 {
		return em.testCapBytes
	}
	return int64(em.cfg.MaxSizeMB) * 1024 * 1024
}

// enforceCap evicts atoms if adding newBytes would exceed max_size_mb.
func (em *ExtendedMemory) enforceCap(ctx context.Context, newBytes int64) error {
	maxBytes := em.maxCapBytes()
	if maxBytes <= 0 {
		return nil
	}

	// Evict expired quarantine entries first so stale rejected atoms never
	// force eviction of live user memory.
	if removed, err := em.quarantine.EvictExpired(em.cfg.QuarantineTTLDays); err != nil {
		log.Printf("extended memory: quarantine eviction failed: %v", err)
	} else if removed > 0 {
		log.Printf("extended memory: evicted %d expired quarantined atom(s)", removed)
	}

	quarantineSize, err := em.quarantine.Size()
	if err != nil {
		log.Printf("extended memory: quarantine size failed: %v", err)
		quarantineSize = 0
	}

	atoms, err := em.store.List()
	if err != nil {
		log.Printf("extended memory: list atoms for eviction failed: %v", err)
		return fmt.Errorf("extended memory: list atoms: %w", err)
	}
	sized := buildSizedAtoms(em.store, atoms)
	// Include amortized vector cost in each atom's footprint.
	for i := range sized {
		sized[i].size += vectorCost(len(atoms))
	}

	var existingEffective int64
	for _, s := range sized {
		existingEffective += s.size
	}
	// associations.json counts toward the cap, but only atoms can be
	// evicted: a dense map (a store written before links were bounded) is
	// pruned first, so a legacy file can neither block every add nor cost a
	// live atom for links the prune frees.
	if err := em.assoc.PruneIfDense(); err != nil {
		log.Printf("extended memory: association prune failed: %v", err)
	}
	total := existingEffective + quarantineSize + em.assoc.FileSize() + newBytes

	if total <= maxBytes {
		return nil
	}

	need := total - maxBytes + 4096 // headroom
	before := len(atoms)
	ids, freed, ok := em.evictor.SelectForEviction(sized, need)
	if !ok && quarantineSize > 0 {
		// Live eviction alone could not free enough space (for example, all
		// live atoms are pinned). Evict the oldest quarantined entries so a
		// burst of scan-rejected writes cannot wedge the store until TTL.
		shortfall := need - freed
		target := quarantineSize - shortfall
		if target < 0 {
			target = 0
		}
		if removed, qerr := em.quarantine.EvictOldestToFit(target); qerr != nil {
			log.Printf("extended memory: quarantine fallback eviction failed: %v", qerr)
		} else if removed > 0 {
			newQSize, serr := em.quarantine.Size()
			if serr != nil {
				newQSize = target
			}
			freedQ := quarantineSize - newQSize
			if freedQ < 0 {
				freedQ = 0
			}
			log.Printf("extended memory: evicted %d oldest quarantined atom(s) to free cap headroom", removed)
			if freed+freedQ >= need || total-freed-freedQ <= maxBytes {
				ok = true
			}
		}
	}
	if !ok {
		return fmt.Errorf("extended memory: cannot free %s; all atoms are pinned or no evictable atoms exist", sizeLabel(need))
	}
	for _, id := range ids {
		_ = em.store.Remove(id)
		em.assoc.RemoveAtom(id)
	}
	if len(ids) > 0 {
		em.index.markDirty()
		_ = em.assoc.Persist()
		log.Printf("extended memory: evicted %d atom(s) to stay under %s cap", len(ids), sizeLabel(maxBytes))
		// Trigger background compaction if we removed more than 10%.
		if float64(len(ids)) > 0.1*float64(before) {
			em.index.Compact()
		}
	}

	return nil
}

// SetEmbedderFactory overrides the embedder factory used by the vector index.
func (em *ExtendedMemory) SetEmbedderFactory(fn func() embedding.TextEmbedder) {
	if em == nil || em.index == nil {
		return
	}
	em.index.newEmb = fn
}

// SetEmbedder overrides the active embedder used by the vector index.
func (em *ExtendedMemory) SetEmbedder(emb embedding.TextEmbedder) {
	if em == nil || em.index == nil {
		return
	}
	em.index.emb = emb
}

// MarkDirty marks the vector index as needing a rebuild.
func (em *ExtendedMemory) MarkDirty() {
	if em == nil || em.index == nil {
		return
	}
	em.index.markDirty()
}

// Compact triggers a background compaction of the vector index.
func (em *ExtendedMemory) Compact() {
	if em == nil {
		return
	}
	em.index.Compact()
}

// Close waits for background operations to finish. It is safe to call
// multiple times.
func (em *ExtendedMemory) Close() error {
	if em == nil {
		return nil
	}
	em.closeOnce.Do(func() {
		em.inferenceMu.Lock()
		em.closed = true
		em.inferenceMu.Unlock()
		em.index.Wait()
		em.pendingWg.Wait()
	})
	return nil
}

// Size returns the current on-disk size of the Extended Memory store.
func (em *ExtendedMemory) Size() int64 {
	if em == nil {
		return 0
	}
	storeSize, _ := em.store.Size()
	quarantineSize, _ := em.quarantine.Size()
	indexSize := em.index.Size()
	return storeSize + quarantineSize + indexSize + em.assoc.FileSize()
}

// List returns all stored atoms (trusted only; quarantined atoms are separate).
func (em *ExtendedMemory) List() ([]MemoryAtom, error) {
	if em == nil {
		return nil, nil
	}
	return em.store.List()
}

// ListQuarantine returns all quarantined atoms.
func (em *ExtendedMemory) ListQuarantine() ([]MemoryAtom, error) {
	if em == nil {
		return nil, nil
	}
	return em.quarantine.List()
}

// ListQuarantineEntries returns all quarantined atoms with their review
// metadata (quarantine time and reason).
func (em *ExtendedMemory) ListQuarantineEntries() ([]QuarantinedAtom, error) {
	if em == nil {
		return nil, nil
	}
	return em.quarantine.ListEntries()
}

// ensureDir creates the Extended Memory directory with restricted permissions.
func (em *ExtendedMemory) ensureDir() error {
	return os.MkdirAll(em.dir, 0700)
}
