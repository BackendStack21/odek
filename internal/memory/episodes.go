package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/go-vector/pkg/vector"
	"github.com/BackendStack21/odek/internal/embedding"
	"github.com/BackendStack21/odek/internal/flock"
	"github.com/BackendStack21/odek/internal/fsatomic"
	"github.com/BackendStack21/odek/internal/redact"
	"github.com/BackendStack21/odek/internal/session"
)

// maxEpisodeSummaryBytes caps how much summary text we store per episode.
// Recall injects at most three episodes per turn, so the cap bounds the
// prompt cost at ~6 KiB; the cut prefers a sentence end
// (truncateEpisodeSummary) so the outcome, which comes last, is not lost
// mid-word.
const maxEpisodeSummaryBytes = 2048

// episodeIndexFile is the index filename inside the episodes dir.
const episodeIndexFile = "index.json"

// errNoRelevantEpisodes is returned by a RankStrategy when it examined the
// candidates and explicitly judged NONE of them relevant — as opposed to a
// ranking failure (LLM error, unparseable output), which returns a real
// error or a degraded fallback ranking. Callers must honor it by returning
// an empty result instead of falling back to unranked candidates.
var errNoRelevantEpisodes = errors.New("memory: ranker found no relevant episodes")

// episodesDirLocks serializes index read-modify-write across every
// EpisodeStore that shares a directory within this process. The per-instance
// mutex only guards one store, but `odek serve` builds one MemoryManager
// (and thus one EpisodeStore) per WebSocket — all pointing at ~/.odek/memory.
// Without a directory lock, connection B's warm idxCache can rewrite
// index.json over connection A's promote. Keyed by absolute directory.
var (
	episodesDirLocksMu sync.Mutex
	episodesDirLocks   = map[string]*sync.Mutex{}
)

func episodesDirLock(dir string) *sync.Mutex {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	episodesDirLocksMu.Lock()
	defer episodesDirLocksMu.Unlock()
	mu := episodesDirLocks[abs]
	if mu == nil {
		mu = &sync.Mutex{}
		episodesDirLocks[abs] = mu
	}
	return mu
}

// lockEpisodes serializes this directory across goroutines AND processes.
// Lock order is in-process mutex then flock, matching schedule/session.
// A flock failure aborts the mutation rather than proceeding as last-writer-wins.
func lockEpisodes(dir string) (func(), error) {
	mu := episodesDirLock(dir)
	mu.Lock()
	rel, err := flock.Lock(filepath.Join(dir, "episodes.lock"))
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("memory: episodes lock: %w", err)
	}
	return func() {
		rel()
		mu.Unlock()
	}, nil
}

func (e *EpisodeStore) invalidateIndexCache() {
	e.muCache.Lock()
	e.idxCache = nil
	e.idxInfo, e.idxMtime, e.idxSize, e.idxSettled = nil, time.Time{}, 0, false
	e.muCache.Unlock()
}

// indexSettle is how much older than the moment it was observed an index
// mtime must be before the cache relies on it. File clocks tick coarsely
// (ext4, tmpfs: a few ms; HFS+, ext3: 1 s; FAT: 2 s), so another store or
// process that rewrites index.json inside one tick leaves the mtime, and with
// an in-place or inode-recycling rewrite the size and inode too, exactly as
// they were.
var indexSettle = 3 * time.Second // a var only so tests can pin the window

// observeIndex stats index.json and reports whether its mtime was settled:
// older than indexSettle at a moment taken before the stat. A write after
// that moment gets an mtime no earlier than one clock tick before it, so a
// settled mtime on the same file (device and inode, see sameIndexStamp) that
// is still equal on a later stat proves the file was not written since. The
// file identity is what covers rename: a file renamed into place keeps the
// mtime its temp file was written with, which may predate the observation,
// but it is a different file, because the temp file existed beside the old
// one. The rule assumes a local file clock that does not step back across
// the window. An unsettled mtime may be shared by a same-tick rewrite.
func observeIndex(path string) (os.FileInfo, bool, error) {
	at := time.Now()
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	return info, info.ModTime().Before(at.Add(-indexSettle)), nil
}

// setIndexCacheLocked stores idx as the cached index together with what was
// observed of index.json before idx was read (or after it was written).
// Caller holds muCache for writing.
func (e *EpisodeStore) setIndexCacheLocked(idx []EpisodeMeta, info os.FileInfo, settled bool, statErr error) {
	e.idxCache = idx
	if statErr != nil {
		e.idxInfo, e.idxMtime, e.idxSize, e.idxSettled = nil, time.Time{}, 0, false
		return
	}
	e.idxInfo, e.idxMtime, e.idxSize, e.idxSettled = info, info.ModTime(), info.Size(), settled
}

// sameIndexStamp reports whether info describes the same file, with the same
// mtime and size, as the cached stamp. Caller holds muCache.
func (e *EpisodeStore) sameIndexStamp(info os.FileInfo) bool {
	return e.idxInfo != nil && os.SameFile(e.idxInfo, info) &&
		info.ModTime().Equal(e.idxMtime) && info.Size() == e.idxSize
}

// EpisodeMeta holds metadata for a single episode.
type EpisodeMeta struct {
	SessionID  string            `json:"session_id"`
	Turns      int               `json:"turns"`
	CreatedAt  time.Time         `json:"created_at"`
	Summary    string            `json:"summary"` // truncated for index listing
	Provenance EpisodeProvenance `json:"provenance,omitempty"`
}

// RankStrategy is an injectable function for ranking episodes by relevance
// to a query. The default implementation uses SimpleCall; tests can inject
// a deterministic mock.
type RankStrategy func(query string, episodes []EpisodeMeta) ([]EpisodeMeta, error)

// EpisodeStore manages on-disk episode summaries (Tier 3 memory).
// Written after sessions with sufficient turns, searchable via SimpleCall.
// Index operations are protected by a mutex to prevent TOCTOU races
// between concurrent sessions sharing the same memory directory.
//
// The in-memory idxCache avoids reading + unmarshalling index.json from
// disk on every FormatEpisodeContext call (which fires every loop turn).
// The cache is invalidated after every write and is only served while
// index.json is still the same file with the size and settled mtime it was
// loaded with (see observeIndex), so a sibling EpisodeStore (odek serve builds one
// MemoryManager per WebSocket) or another process cannot leave it serving a
// stale promotion bit, even when it rewrote the file inside one clock tick.
type EpisodeStore struct {
	mu         sync.Mutex
	dir        string
	rankFn     RankStrategy
	idxCache   []EpisodeMeta // cached index, nil = not loaded
	idxMtime   time.Time     // mtime of index.json when idxCache was loaded
	idxSize    int64         // size of index.json when idxCache was loaded
	idxInfo    os.FileInfo   // stat of index.json when idxCache was loaded (file identity)
	idxSettled bool          // idxMtime was settled when observed (see observeIndex)
	muCache    sync.RWMutex  // fine-grained lock for cache reads

	// newEmbedder builds the embedding backend used for per-turn recall
	// (via sharedEpisodeIndex) and write-time dedup. A factory rather than
	// an instance because the default RandomProjections embedder is
	// stateful per fitted corpus — the shared index and each dedup pass
	// need their own instance. Defaults to RandomProjections; overridden
	// via setEmbedderFactory when memory.embedding is configured.
	newEmbedder func() textEmbedder

	// notifier receives episode lifecycle events (stored, deduped, evicted,
	// promoted, pending-review). Defaults to a NoopMemoryNotifier so callers
	// never have to nil-check before firing. Set via SetNotifier, normally
	// propagated from the owning MemoryManager.
	notifier MemoryNotifier

	// Lifecycle policy (see NewEpisodeStoreWithLifecycle). Zero values disable
	// each mechanism, so the bare NewEpisodeStore constructor keeps the legacy
	// behavior (no dedup, no eviction); production wiring supplies defaults via
	// MemoryConfig.
	dedupThreshold float32 // cosine ≥ this → new episode replaces near-duplicate; 0 disables
	maxEpisodes    int     // keep at most this many episodes; 0 disables the cap
	ttlDays        int     // evict episodes older than this many days; 0 disables TTL

	// queryCache caches the last Search query result to avoid
	// re-ranking identical queries on consecutive turns. It is reused only
	// for the same query over the same candidates (lastCandidates).
	// Protected by muQuery.
	lastQuery      string
	lastCandidates []EpisodeMeta
	lastResult     []EpisodeMeta
	muQuery        sync.RWMutex
}

// NewEpisodeStore creates an EpisodeStore rooted at dir with lifecycle
// management disabled (no dedup, no eviction). If rankFn is nil, a default
// ranker is used (SimpleCall-based — requires LLM client).
func NewEpisodeStore(dir string, rankFn RankStrategy) *EpisodeStore {
	return NewEpisodeStoreWithLifecycle(dir, rankFn, 0, 0, 0)
}

// NewEpisodeStoreWithLifecycle creates an EpisodeStore with dedup + eviction
// policy. dedupThreshold is the cosine above which a new episode replaces an
// existing near-duplicate (0 disables); maxEpisodes caps the stored count
// (0 disables); ttlDays evicts episodes older than that many days (0 disables).
func NewEpisodeStoreWithLifecycle(dir string, rankFn RankStrategy, dedupThreshold float32, maxEpisodes, ttlDays int) *EpisodeStore {
	if rankFn == nil {
		rankFn = defaultRanker
	}
	return &EpisodeStore{
		dir:            dir,
		rankFn:         rankFn,
		dedupThreshold: dedupThreshold,
		maxEpisodes:    maxEpisodes,
		ttlDays:        ttlDays,
		notifier:       NoopMemoryNotifier{},
		newEmbedder:    defaultEmbedderFactory,
	}
}

// defaultEmbedderFactory preserves the pre-config behavior: local
// RandomProjections at the index dimensionality.
func defaultEmbedderFactory() textEmbedder { return newRPTextEmbedder(episodeVectorDim) }

// setEmbedderFactory replaces the embedding backend factory. Passing nil
// restores the default. Normally called once at construction time by
// NewMemoryManager, before any recall/write traffic.
func (e *EpisodeStore) setEmbedderFactory(f func() textEmbedder) {
	if f == nil {
		f = defaultEmbedderFactory
	}
	e.newEmbedder = f
}

// SetNotifier replaces the episode store's lifecycle notifier. If n is nil a
// NoopMemoryNotifier is used so the fire path is always safe.
func (e *EpisodeStore) SetNotifier(n MemoryNotifier) {
	if n == nil {
		n = NoopMemoryNotifier{}
	}
	e.mu.Lock()
	e.notifier = n
	e.mu.Unlock()
}

// notifyAll fires the given events on the configured notifier, stamping the
// timestamp on any that left it zero. It MUST be called WITHOUT holding e.mu:
// notifiers run arbitrary caller code (a WebSocket send under `odek serve`, or
// a user handler that could re-enter the store), so firing under the lock would
// serialize writes behind the sink and risk a reentrancy deadlock. Lifecycle
// methods therefore collect events while locked and fan them out after Unlock.
// Safe even if the notifier is nil.
func (e *EpisodeStore) notifyAll(events []MemoryEvent) {
	if e.notifier == nil || len(events) == 0 {
		return
	}
	now := time.Now().UTC()
	for _, ev := range events {
		if ev.Timestamp.IsZero() {
			ev.Timestamp = now
		}
		e.notifier.Notify(ev)
	}
}

// Write stores an episode summary for a session. Creates the episodes
// directory and updates the index. Equivalent to WriteWithProvenance
// with a zero-value (trusted) provenance.
func (e *EpisodeStore) Write(sessionID, summary string, turns int) error {
	return e.WriteWithProvenance(sessionID, summary, turns, EpisodeProvenance{})
}

// WriteWithProvenance stores an episode and attaches the given
// provenance to the index entry. An episode written with Untrusted=true
// is kept on disk but never auto-replayed (Search filters it out unless
// UserApproved=true).
// sessionID is validated for path traversal before use.
func (e *EpisodeStore) WriteWithProvenance(sessionID, summary string, turns int, prov EpisodeProvenance) error {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("memory: episodes write: %w", err)
	}
	if err := os.MkdirAll(e.dir, 0700); err != nil {
		return fmt.Errorf("memory: episodes mkdir: %w", err)
	}

	// Secrets are redacted before truncation so a cut cannot split a token
	// into a form the patterns no longer recognise.
	summary = redact.RedactSecrets(summary)

	// Bound the summary, cutting at a sentence end where possible.
	summary = truncateEpisodeSummary(summary, maxEpisodeSummaryBytes)

	unlock, err := lockEpisodes(e.dir)
	if err != nil {
		return err
	}
	e.invalidateIndexCache()
	e.mu.Lock()
	events, err := e.writeLocked(sessionID, summary, turns, prov)
	e.mu.Unlock()
	unlock()
	// Fan out lifecycle events only after releasing the lock (see notifyAll).
	e.notifyAll(events)
	return err
}

// writeLocked performs the full episode write under e.mu: dedup against
// existing episodes, write the summary file, update + prune the index, and
// mark the vector index dirty. The index is written before the summary file,
// which happens before markDirty, so a crash leaves at most a dangling index
// entry (rebuild/recall tolerate a missing .md). Caller must hold e.mu. Lifecycle events are returned (not fired) so the
// caller can fan them out after releasing the lock (see notifyAll).
func (e *EpisodeStore) writeLocked(sessionID, summary string, turns int, prov EpisodeProvenance) ([]MemoryEvent, error) {
	var events []MemoryEvent
	// Files of entries that leave the index are unlinked only after the new
	// index is durable, so a failed index write never loses an entry's text.
	var dedupedFile string
	idx, err := e.ReadIndex()
	if err != nil {
		idx = []EpisodeMeta{}
	}

	// Drop any existing entry for this same sessionID (re-running a session
	// overwrites its episode rather than appending a duplicate index entry).
	idx = removeBySessionID(idx, sessionID)

	// Dedup: if a near-duplicate exists, replace it with this newer episode —
	// but never let an untrusted episode evict a trusted/approved one.
	if e.dedupThreshold > 0 {
		if dupIdx, sim := e.findDuplicate(summary, idx); dupIdx >= 0 && sim >= e.dedupThreshold {
			if trustRank(prov) < trustRank(idx[dupIdx].Provenance) {
				// Incoming is the untrusted loser: do not store it. Keeping
				// it used to occupy a cap slot and leave a promote-able
				// near-copy of trusted knowledge. The session transcript
				// remains the audit record.
				events = append(events, MemoryEvent{
					Type:       "episode_deduped",
					SessionID:  sessionID,
					Similarity: sim,
				})
				return events, nil
			}
			deduped := idx[dupIdx].SessionID
			dedupedFile = deduped
			idx = append(idx[:dupIdx], idx[dupIdx+1:]...)
			events = append(events, MemoryEvent{
				Type:       "episode_deduped",
				SessionID:  deduped,
				Similarity: sim,
			})
		}
	}

	idx = append(idx, EpisodeMeta{
		SessionID:  sessionID,
		Turns:      turns,
		CreatedAt:  time.Now().UTC(),
		Summary:    truncateForIndex(summary),
		Provenance: prov,
	})

	// Evict by TTL + count cap.
	idx, removed := e.pruneLocked(idx)

	// The index entry (with this episode's provenance) is written before the
	// summary file. A failed index write leaves the previous entry and text
	// paired as they were; a failed file write leaves the new provenance over
	// the previous text, which can only be stricter. The reverse order could
	// pair an old trusted entry with new untrusted text.
	if err := e.writeIndex(idx); err != nil {
		return events, err
	}
	path := filepath.Join(e.dir, sessionID+".md")
	if err := fsatomic.WriteFile(path, []byte(summary), 0600); err != nil {
		return events, fmt.Errorf("memory: write episode: %w", err)
	}
	if dedupedFile != "" {
		e.removeEpisodeFile(dedupedFile)
	}
	for _, sid := range removed {
		e.removeEpisodeFile(sid)
	}

	// Mark the vector index dirty so it rebuilds on the next recall, picking up
	// the new episode and dropping any evicted/replaced ids.
	sharedEpisodeIndex(e.dir, e.newEmbedder).markDirty()

	// Collect lifecycle signals only after the write has durably succeeded. They
	// are fired by the caller once e.mu is released (see notifyAll).
	events = append(events, MemoryEvent{
		Type:      "episode_stored",
		SessionID: sessionID,
		Content:   truncateForIndex(summary),
		Count:     turns,
		Untrusted: prov.Untrusted,
	})
	// An untrusted, unapproved episode is persisted but excluded from recall
	// until `odek memory promote` — make that gap observable.
	if prov.Untrusted && !prov.UserApproved && !prov.AutoApproved {
		events = append(events, MemoryEvent{Type: "episode_pending_review", SessionID: sessionID})
	}
	if len(removed) > 0 {
		events = append(events, MemoryEvent{Type: "episode_evicted", Sessions: removed, Count: len(removed)})
	}
	return events, nil
}

// WriteIfEnough calls Write only if turns >= threshold.
// Returns nil without writing if the threshold isn't met.
func (e *EpisodeStore) WriteIfEnough(sessionID, summary string, turns int) error {
	return e.WriteIfEnoughWithProvenance(sessionID, summary, turns, EpisodeProvenance{})
}

// WriteIfEnoughWithProvenance is the provenance-carrying counterpart of
// WriteIfEnough.
func (e *EpisodeStore) WriteIfEnoughWithProvenance(sessionID, summary string, turns int, prov EpisodeProvenance) error {
	const defaultThreshold = 3
	if turns < defaultThreshold {
		return nil
	}
	return e.WriteWithProvenance(sessionID, summary, turns, prov)
}

// Read returns the full summary content for a session.
// sessionID is validated for path traversal before use.
func (e *EpisodeStore) Read(sessionID string) (string, error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return "", fmt.Errorf("memory: episodes read: %w", err)
	}
	path := filepath.Join(e.dir, sessionID+".md")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("memory: read episode %s: %w", sessionID, err)
	}
	return string(data), nil
}

// EpisodePendingReview reports whether the episode for sessionID is tainted
// but unpromoted (Untrusted && !UserApproved && !AutoApproved) — the same
// filter Search/recallByVector apply before replaying content into the
// system prompt. Agents must not sidestep the quarantine by reading the
// episode file directly: the content would re-enter the conversation as a
// plain tool result and be re-extracted at session end as a trusted
// (recallable) episode, laundering the taint. Unknown episodes and index
// read errors fail closed (treated as pending review) — the index lives in
// the agent-writable memory directory, so "no entry found" must not
// degrade into an allow.
func (e *EpisodeStore) EpisodePendingReview(sessionID string) bool {
	idx, err := e.ReadIndex()
	if err != nil {
		return true
	}
	for _, ep := range idx {
		if ep.SessionID == sessionID {
			return ep.Provenance.Untrusted && !ep.Provenance.UserApproved && !ep.Provenance.AutoApproved
		}
	}
	return true
}

// ReadIndex reads the episode index from disk. Returns empty slice if the
// index file doesn't exist yet. Entries are ordered newest-first.
//
// Uses an in-memory cache to avoid disk I/O on every Search() call. The cache
// is replaced after every writeIndex() and served only while index.json is
// still the same file with the size and settled mtime it was loaded with (see
// observeIndex).
func (e *EpisodeStore) ReadIndex() ([]EpisodeMeta, error) {
	idxPath := filepath.Join(e.dir, episodeIndexFile)
	// Stat before reading: a rewrite that lands while the file is read then
	// leaves the cache recorded as older than its content, never newer.
	info, settled, statErr := observeIndex(idxPath)
	e.muCache.RLock()
	if e.idxCache != nil && e.idxSettled && statErr == nil && e.sameIndexStamp(info) {
		cpy := make([]EpisodeMeta, len(e.idxCache))
		copy(cpy, e.idxCache)
		e.muCache.RUnlock()
		return cpy, nil
	}
	e.muCache.RUnlock()

	// Slow path: read from disk.
	data, err := os.ReadFile(idxPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []EpisodeMeta{}, nil
		}
		return nil, fmt.Errorf("memory: read episode index: %w", err)
	}
	var idx []EpisodeMeta
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, fmt.Errorf("memory: parse episode index: %w", err)
	}
	// Ensure newest-first
	sort.Slice(idx, func(i, j int) bool {
		return idx[i].CreatedAt.After(idx[j].CreatedAt)
	})

	// Populate cache.
	e.muCache.Lock()
	e.setIndexCacheLocked(idx, info, settled, statErr)
	e.muCache.Unlock()

	// Return a copy to prevent callers from mutating the cache.
	cpy := make([]EpisodeMeta, len(idx))
	copy(cpy, idx)
	return cpy, nil
}

// Search returns the most relevant episodes for a query, ranked by the
// configured RankStrategy. Limited to limit results.
func (e *EpisodeStore) Search(query string, limit int) ([]EpisodeMeta, error) {
	// Check query cache under a single lock to close the window between the
	// "same query?" check and the actual read. The old pattern (RLock/RUnlock
	// then RLock again) allowed the cache to be invalidated in between.
	idx, err := e.ReadIndex()
	if err != nil {
		return nil, err
	}
	// Filter out tainted episodes that the user has not promoted. They
	// remain on disk for audit (see ReadIndex) but must not be replayed
	// into a new session's context — that is the persistence vector
	// EpisodeProvenance exists to close.
	filtered := idx[:0:len(idx)]
	for _, ep := range idx {
		if ep.Provenance.Untrusted && !ep.Provenance.UserApproved && !ep.Provenance.AutoApproved {
			continue
		}
		filtered = append(filtered, ep)
	}
	if len(filtered) == 0 {
		return nil, nil
	}

	// Reuse the cached ranking only for the same query over the same
	// candidates: another store's promote, discard or write changes them
	// without passing through this store's writeIndex. The check and the read
	// happen under one lock so the cache cannot change in between.
	e.muQuery.RLock()
	if query == e.lastQuery && e.lastResult != nil && sameEpisodeCandidates(filtered, e.lastCandidates) {
		result := make([]EpisodeMeta, len(e.lastResult))
		copy(result, e.lastResult)
		e.muQuery.RUnlock()
		if limit > 0 && len(result) > limit {
			result = result[:limit]
		}
		return result, nil
	}
	e.muQuery.RUnlock()
	candidates := append([]EpisodeMeta(nil), filtered...)

	ranked, err := e.rankFn(query, filtered)
	if errors.Is(err, errNoRelevantEpisodes) {
		// Explicit "none relevant" — honor it with an empty result.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("memory: search episodes: %w", err)
	}

	// Cache result for this query
	e.muQuery.Lock()
	e.lastQuery = query
	e.lastCandidates = candidates
	e.lastResult = make([]EpisodeMeta, len(ranked))
	copy(e.lastResult, ranked)
	e.muQuery.Unlock()

	if limit > 0 && len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked, nil
}

// recallByVector is the per-turn recall path. It searches the cached go-vector
// index (zero LLM calls), applies the provenance filter, and returns up to k
// trusted episodes. Falls back to nil on any error so the turn is never blocked.
func (e *EpisodeStore) recallByVector(query string, k int) ([]EpisodeMeta, error) {
	if k <= 0 {
		k = 3
	}
	// Over-fetch so the provenance filter still leaves k usable results.
	// Discard zero-score results: when the query has no vocabulary overlap with
	// the episode corpus (all-OOV), go-vector returns a zero vector and every
	// Store.Search result has cosine similarity = 0. Returning those as
	// "candidates" would make SearchEpisodes skip the LLM fallback with noise.
	raw := sharedEpisodeIndex(e.dir, e.newEmbedder).search(query, k*3+5)
	scored := raw[:0:len(raw)]
	for _, s := range raw {
		if s.Score > 0 {
			scored = append(scored, s)
		}
	}
	if len(scored) == 0 {
		return nil, nil
	}
	idx, err := e.ReadIndex()
	if err != nil {
		return nil, err
	}
	byID := make(map[string]EpisodeMeta, len(idx))
	for _, ep := range idx {
		byID[ep.SessionID] = ep
	}
	out := make([]EpisodeMeta, 0, k)
	for _, s := range scored {
		ep, ok := byID[s.ID]
		if !ok {
			continue
		}
		if ep.Provenance.Untrusted && !ep.Provenance.UserApproved && !ep.Provenance.AutoApproved {
			continue
		}
		out = append(out, ep)
		if len(out) >= k {
			break
		}
	}
	return out, nil
}

// ── Promotion (human-gated escape hatch) ──────────────────────────────

// Promote marks a tainted episode as user-approved so it can be replayed
// into future sessions. This is the human-gated escape hatch for episodes
// whose originating session legitimately touched external content. It is
// intentionally NOT exposed to the agent (only via `odek memory promote`) so
// that a prompt-injected agent cannot self-approve poisoned memory.
//
// Returns an error if the session is unknown or already approved.
func (e *EpisodeStore) Promote(sessionID string) error {
	_, err := e.promote(sessionID, false, "")
	return err
}

// ErrEpisodeSummaryChanged reports that the stored episode text no longer
// matches the hash the reviewer saw; nothing was promoted.
var ErrEpisodeSummaryChanged = errors.New("memory: episode summary changed since it was reviewed")

// PromoteIfHash promotes an episode only when the SHA-256 (hex) of its stored
// text equals wantSHA256, and returns the text it promoted. The text is read
// and compared under the episode lock, in the same critical section as the
// index update, so what was reviewed is exactly what becomes recallable. An
// empty wantSHA256 skips the comparison but still requires the text to be
// readable and returns it (the CLI prints it). A mismatch returns
// ErrEpisodeSummaryChanged.
func (e *EpisodeStore) PromoteIfHash(sessionID, wantSHA256 string) (string, error) {
	return e.promote(sessionID, true, wantSHA256)
}

func (e *EpisodeStore) promote(sessionID string, readText bool, wantSHA256 string) (string, error) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return "", fmt.Errorf("memory: episodes promote: %w", err)
	}
	unlock, err := lockEpisodes(e.dir)
	if err != nil {
		return "", err
	}
	e.invalidateIndexCache()
	e.mu.Lock()
	text, err := e.promoteLocked(sessionID, readText, wantSHA256)
	e.mu.Unlock()
	unlock()
	if err != nil {
		return "", err
	}
	// Fired after releasing the lock (see notifyAll).
	e.notifyAll([]MemoryEvent{{Type: "episode_promoted", SessionID: sessionID}})
	return text, nil
}

// promoteLocked judges the index entry before touching the file, so an
// unknown id is "not found" and a trusted episode is "not pending review" —
// the same answers Discard gives — rather than a filesystem error. Caller
// holds e.mu and the episodes file lock.
func (e *EpisodeStore) promoteLocked(sessionID string, readText bool, wantSHA256 string) (string, error) {
	idx, err := e.ReadIndex()
	if err != nil {
		return "", err
	}
	pos := -1
	for i := range idx {
		if idx[i].SessionID == sessionID {
			pos = i
			break
		}
	}
	if pos < 0 {
		return "", fmt.Errorf("memory: episode %q not found", sessionID)
	}
	prov := idx[pos].Provenance
	if prov.UserApproved {
		return "", fmt.Errorf("memory: episode %q is already approved", sessionID)
	}
	if !prov.Untrusted {
		return "", fmt.Errorf("memory: episode %q is not pending review (trusted; already recallable)", sessionID)
	}

	text := ""
	if readText {
		data, err := os.ReadFile(filepath.Join(e.dir, sessionID+".md"))
		if err != nil {
			return "", fmt.Errorf("memory: read episode %s: %w", sessionID, err)
		}
		text = string(data)
		if wantSHA256 != "" {
			sum := sha256.Sum256(data)
			if !strings.EqualFold(wantSHA256, hex.EncodeToString(sum[:])) {
				return "", ErrEpisodeSummaryChanged
			}
		}
	}

	idx[pos].Provenance.UserApproved = true
	if err := e.writeIndex(idx); err != nil {
		return "", err
	}
	return text, nil
}

// Discard removes a pending (untrusted, unapproved) episode from the index
// and deletes its summary file. This is the other side of the human gate:
// where Promote approves a tainted episode for recall, Discard rejects it
// permanently. It is intentionally NOT exposed to the agent (only via
// `odek memory discard` / the operator API) so a prompt-injected agent
// cannot erase audit-relevant memory.
//
// Returns an error if the session is unknown or not actually pending
// review: approved, trusted, and auto-approved episodes are recallable
// memory and are never deletable through this path.
func (e *EpisodeStore) Discard(sessionID string) error {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return fmt.Errorf("memory: episodes discard: %w", err)
	}
	unlock, err := lockEpisodes(e.dir)
	if err != nil {
		return err
	}
	e.invalidateIndexCache()
	e.mu.Lock()

	idx, err := e.ReadIndex()
	if err != nil {
		e.mu.Unlock()
		unlock()
		return err
	}
	found := false
	kept := idx[:0]
	for _, ep := range idx {
		if ep.SessionID == sessionID {
			found = true
			if ep.Provenance.UserApproved || !ep.Provenance.Untrusted || ep.Provenance.AutoApproved {
				e.mu.Unlock()
				unlock()
				return fmt.Errorf("memory: episode %q is not pending review (approved, trusted, or auto-approved)", sessionID)
			}
			continue
		}
		kept = append(kept, ep)
	}
	if !found {
		e.mu.Unlock()
		unlock()
		return fmt.Errorf("memory: episode %q not found", sessionID)
	}
	if err := e.writeIndex(kept); err != nil {
		e.mu.Unlock()
		unlock()
		return err
	}
	// Delete the summary file only after the index write succeeded, so a
	// failed write never leaves a dangling index entry.
	e.removeEpisodeFile(sessionID)
	sharedEpisodeIndex(e.dir, e.newEmbedder).markDirty()
	e.mu.Unlock()
	unlock()
	// Fired after releasing the lock (see notifyAll).
	e.notifyAll([]MemoryEvent{{Type: "episode_discarded", SessionID: sessionID}})
	return nil
}

// PendingReview returns the episodes that are untrusted and not yet
// user-approved — the ones currently excluded from recall that a user may
// want to promote. Ordered newest-first (as ReadIndex returns them).
func (e *EpisodeStore) PendingReview() ([]EpisodeMeta, error) {
	idx, err := e.ReadIndex()
	if err != nil {
		return nil, err
	}
	var pending []EpisodeMeta
	for _, ep := range idx {
		if ep.Provenance.Untrusted && !ep.Provenance.UserApproved && !ep.Provenance.AutoApproved {
			pending = append(pending, ep)
		}
	}
	return pending, nil
}

// ── Lifecycle helpers ─────────────────────────────────────────────────

// Prune evicts episodes by TTL and count cap (see NewEpisodeStoreWithLifecycle)
// and removes their summary files. Safe to call at session end or from a CLI.
// No-op when both the cap and TTL are disabled.
func (e *EpisodeStore) Prune() error {
	unlock, err := lockEpisodes(e.dir)
	if err != nil {
		return err
	}
	e.invalidateIndexCache()
	e.mu.Lock()

	if e.maxEpisodes <= 0 && e.ttlDays <= 0 {
		e.mu.Unlock()
		unlock()
		return nil
	}
	idx, err := e.ReadIndex()
	if err != nil {
		e.mu.Unlock()
		unlock()
		return err
	}
	idx, removed := e.pruneLocked(idx)
	if len(removed) == 0 {
		e.mu.Unlock()
		unlock()
		return nil
	}
	for _, sid := range removed {
		e.removeEpisodeFile(sid)
	}
	if err := e.writeIndex(idx); err != nil {
		e.mu.Unlock()
		unlock()
		return err
	}
	sharedEpisodeIndex(e.dir, e.newEmbedder).markDirty()
	e.mu.Unlock()
	unlock()
	// Fired after releasing the lock (see notifyAll).
	e.notifyAll([]MemoryEvent{{Type: "episode_evicted", Sessions: removed, Count: len(removed)}})
	return nil
}

// pruneLocked applies TTL then count-cap eviction, returning the kept entries
// and the sessionIDs whose summary files should be removed. Trust-blind by
// design: eviction is a disk/recall budget, not a trust decision. Caller must
// hold e.mu.
func (e *EpisodeStore) pruneLocked(idx []EpisodeMeta) ([]EpisodeMeta, []string) {
	var removed []string

	if e.ttlDays > 0 {
		cutoff := time.Now().UTC().Add(-time.Duration(e.ttlDays) * 24 * time.Hour)
		kept := make([]EpisodeMeta, 0, len(idx))
		for _, m := range idx {
			if m.CreatedAt.Before(cutoff) {
				removed = append(removed, m.SessionID)
			} else {
				kept = append(kept, m)
			}
		}
		idx = kept
	}

	if e.maxEpisodes > 0 && len(idx) > e.maxEpisodes {
		// Newest-first so the oldest fall off the end.
		sort.Slice(idx, func(i, j int) bool {
			return idx[i].CreatedAt.After(idx[j].CreatedAt)
		})
		for _, m := range idx[e.maxEpisodes:] {
			removed = append(removed, m.SessionID)
		}
		idx = idx[:e.maxEpisodes]
	}

	return idx, removed
}

// findDuplicate returns the index of the existing episode most similar to
// newSummary and that similarity, comparing full on-disk summaries via an
// ephemeral embedder from the store's factory. Returns (-1, 0) for an empty
// corpus or when embedding fails (no dedup is safer than a wrong dedup —
// writeLocked would DELETE the matched episode). Caller must hold e.mu.
func (e *EpisodeStore) findDuplicate(newSummary string, idx []EpisodeMeta) (int, float32) {
	if len(idx) == 0 {
		return -1, 0
	}
	corpus := make([]string, len(idx))
	for i, m := range idx {
		if s, err := e.Read(m.SessionID); err == nil {
			corpus[i] = s
		} else {
			corpus[i] = m.Summary // fallback to the index summary
		}
	}

	emb := e.newEmbedder()
	if err := emb.Fit(append(append([]string{}, corpus...), newSummary)); err != nil {
		return -1, 0
	}
	newVec, err := emb.Embed(newSummary)
	if err != nil {
		return -1, 0
	}
	vecs, err := emb.EmbedAll(corpus)
	if err != nil {
		return -1, 0
	}

	best := -1
	var bestSim float32
	for i, vec := range vecs {
		if vec == nil {
			continue
		}
		if sim := cosineVector(newVec, vec); sim > bestSim {
			bestSim = sim
			best = i
		}
	}
	return best, bestSim
}

// removeEpisodeFile deletes a session's summary file, but ONLY after validating
// the sessionID — defense-in-depth so a crafted/corrupted index.json entry can
// never make eviction/dedup os.Remove a path outside the episodes dir. Mirrors
// the validation that Read/Write/Promote already apply. Best-effort.
func (e *EpisodeStore) removeEpisodeFile(sessionID string) {
	if err := session.ValidateSessionID(sessionID); err != nil {
		return
	}
	_ = os.Remove(filepath.Join(e.dir, sessionID+".md"))
}

// removeBySessionID returns idx without any entry matching sessionID.
func removeBySessionID(idx []EpisodeMeta, sessionID string) []EpisodeMeta {
	out := idx[:0]
	for _, m := range idx {
		if m.SessionID != sessionID {
			out = append(out, m)
		}
	}
	return out
}

// trustRank maps provenance to a coarse trust level for dedup gating: an
// untrusted, unapproved episode ranks below any trusted/approved one, so it
// can never evict it. Mirrors the recall provenance filter.
func trustRank(p EpisodeProvenance) int {
	if p.Untrusted && !p.UserApproved && !p.AutoApproved {
		return 0
	}
	return 1
}

// writeIndex serializes the index to disk atomically (temp + rename).
// Caller must hold e.mu.
// Invalidates the in-memory index cache and the Search query cache after a
// successful write so the next ReadIndex/Search picks up the new data.
func (e *EpisodeStore) writeIndex(idx []EpisodeMeta) error {
	// Write atomically and durably (temp → fsync → rename → dir fsync).
	idxPath := filepath.Join(e.dir, episodeIndexFile)

	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return fmt.Errorf("memory: marshal index: %w", err)
	}
	if err := fsatomic.WriteFile(idxPath, data, 0600); err != nil {
		return err
	}

	// Update in-memory cache with sorted copy (newest-first).
	sorted := make([]EpisodeMeta, len(idx))
	copy(sorted, idx)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].CreatedAt.After(sorted[j].CreatedAt)
	})
	info, settled, statErr := observeIndex(idxPath)
	e.muCache.Lock()
	e.setIndexCacheLocked(sorted, info, settled, statErr)
	e.muCache.Unlock()

	// The corpus changed — a cached Search result (lastQuery/lastResult) would
	// keep serving the pre-mutation ranking. Drop it so the next identical
	// query re-reads and re-ranks.
	e.muQuery.Lock()
	e.lastQuery = ""
	e.lastCandidates = nil
	e.lastResult = nil
	e.muQuery.Unlock()

	return nil
}

// sameEpisodeCandidates reports whether two candidate lists match entry for
// entry in every field, so any change another store made to an entry counts.
// CreatedAt is compared as an instant.
func sameEpisodeCandidates(a, b []EpisodeMeta) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		x.CreatedAt, y.CreatedAt = x.CreatedAt.UTC(), y.CreatedAt.UTC()
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

// truncateForIndex shortens the summary for the index entry (first 120 chars).
func truncateForIndex(summary string) string {
	if len(summary) > 120 {
		return truncateAtRune(summary, 117) + "..."
	}
	return summary
}

// ── Default ranker ────────────────────────────────────────────────────

// defaultRanker returns all episodes sorted by recency (no LLM).
func defaultRanker(query string, episodes []EpisodeMeta) ([]EpisodeMeta, error) {
	out := make([]EpisodeMeta, len(episodes))
	copy(out, episodes)
	return out, nil
}

// NewLLMRanker creates a RankStrategy that uses an LLM client to rank
// episodes by semantic relevance to the query. Falls back to recency
// ordering if the LLM call fails or returns unparseable output.
func NewLLMRanker(llm LLMClient) RankStrategy {
	return func(query string, episodes []EpisodeMeta) ([]EpisodeMeta, error) {
		if len(episodes) == 0 {
			return episodes, nil
		}

		// Build a compact prompt listing episodes
		var b strings.Builder
		fmt.Fprintf(&b, "Rank these memory summaries by relevance to: %s\n\n", query)
		for i, ep := range episodes {
			// Truncate summary for the prompt (already truncated in index, but be safe)
			summary := ep.Summary
			if len(summary) > 200 {
				summary = summary[:197] + "..."
			}
			fmt.Fprintf(&b, "[%d] %s\n", i, summary)
		}
		b.WriteString("\nReturn only the indices of the most relevant entries, ordered by relevance (most relevant first).\n")
		b.WriteString("Format: a single line of comma-separated numbers, e.g. \"3,0,1\"\n")
		b.WriteString("If none are relevant, return \"none\".")

		resp, err := llm.SimpleCall(context.Background(),
			"You are a relevance ranking system. Given a query and a list of items, return the indices of the most relevant items ordered by relevance. Return only a comma-separated list of numbers or the word 'none'.",
			b.String(),
		)
		if err != nil || strings.TrimSpace(resp) == "" {
			return defaultRanker(query, episodes)
		}

		resp = strings.TrimSpace(resp)
		if resp == "none" {
			// The ranker examined the candidates and explicitly judged none
			// relevant — signal that distinctly from a rerank failure so the
			// caller returns an empty result instead of unranked candidates.
			return nil, errNoRelevantEpisodes
		}

		// Parse "3,0,1" or "3, 0, 1" into indices
		parts := strings.Split(resp, ",")
		seen := make(map[int]bool)
		var ranked []EpisodeMeta
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			idx := 0
			for _, c := range p {
				if c >= '0' && c <= '9' {
					idx = idx*10 + int(c-'0')
				}
			}
			if idx >= 0 && idx < len(episodes) && !seen[idx] {
				ranked = append(ranked, episodes[idx])
				seen[idx] = true
			}
		}

		if len(ranked) == 0 {
			return defaultRanker(query, episodes)
		}
		return ranked, nil
	}
}

// NewRPRanker creates a RankStrategy that uses RandomProjections (go-vector)
// for semantic similarity search over episodes. No LLM calls — pure vector
// math. Falls back to recency ordering if RP fitting fails.
func NewRPRanker(dims int) RankStrategy {
	if dims <= 0 {
		dims = 64 // lower dims = faster, fine for short summaries
	}
	return newEmbedderRanker(func() textEmbedder { return newRPTextEmbedder(dims) })
}

// newEmbedderRanker creates a RankStrategy that ranks episodes by cosine
// similarity in the embedding space produced by newEmb. Falls back to recency
// ordering (the input order) when embedding fails.
//
// The ranker fits a fresh embedder on episode summaries on each call. For
// RandomProjections that takes < 1ms at typical episode counts; for HTTP
// backends it costs one batch call, which only the explicit memory-search
// path pays (per-turn recall goes through the cached shared index instead).
func newEmbedderRanker(newEmb func() textEmbedder) RankStrategy {
	return func(query string, episodes []EpisodeMeta) ([]EpisodeMeta, error) {
		if len(episodes) <= 1 {
			out := make([]EpisodeMeta, len(episodes))
			copy(out, episodes)
			return out, nil
		}

		// Build corpus from episode summaries
		corpus := make([]string, len(episodes))
		for i, ep := range episodes {
			corpus[i] = ep.Summary
		}

		recency := func() []EpisodeMeta {
			out := make([]EpisodeMeta, len(episodes))
			copy(out, episodes)
			return out
		}

		emb := newEmb()
		if err := emb.Fit(append(corpus, query)); err != nil {
			return recency(), nil
		}
		queryVec, err := emb.Embed(query)
		if err != nil {
			return recency(), nil
		}
		vecs, err := emb.EmbedAll(corpus)
		if err != nil {
			return recency(), nil
		}

		// Score each episode by cosine similarity
		type scored struct {
			idx   int
			score float32
		}
		scores := make([]scored, len(episodes))
		for i, vec := range vecs {
			scores[i] = scored{idx: i, score: cosineVector(queryVec, vec)}
		}

		// Sort by score descending
		sort.Slice(scores, func(i, j int) bool {
			return scores[i].score > scores[j].score
		})

		out := make([]EpisodeMeta, len(episodes))
		for i, s := range scores {
			out[i] = episodes[s.idx]
		}
		return out, nil
	}
}

// cosineVector computes cosine similarity between two go-vector Vectors. It
// delegates to embedding.Cosine (which clamps NaN/Inf to 0 so ranking stays
// well-defined against a hostile backend — the guard MergeDetector.Classify
// also relies on).
func cosineVector(a, b vector.Vector) float32 {
	return embedding.Cosine(a, b)
}

// truncateAtRune returns s truncated to at most maxBytes bytes, always
// cutting at a rune boundary so the result is valid UTF-8.
func truncateAtRune(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Walk backwards from maxBytes until we find a valid rune boundary.
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
