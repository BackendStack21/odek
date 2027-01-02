// Package telegram provides Telegram bot integration.
package telegram

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/BackendStack21/odek/internal/danger"
	"github.com/BackendStack21/odek/internal/session"
)

// ── Types ──────────────────────────────────────────────────────────────

// SessionManager manages per-chat Telegram sessions backed by the existing
// session.Store. Each Telegram chat gets its own session identified by
// "tg-<chatID>". An in-memory cache avoids redundant disk reads.
type SessionManager struct {
	Store           *session.Store
	Cache           map[int64]*ChatSession
	Mu              sync.RWMutex
	BaseDir         string
	SessionTTL      time.Duration
	saveLocks       sync.Map // per-chat save serialization, independent of the cache mutex
	clarifyChannels sync.Map // map[int64]chan string — per-chat clarify response channels

	// archived marks chats whose session was archived by /new while a
	// turn could still be running (ArchiveAndDelete). Guarded by Mu. A
	// SaveNoIndex cache-miss for a marked chat is a dying turn's persist
	// callback — writing would resurrect the archived session under the
	// old "tg-<chatID>" ID. Cleared by GetOrCreate when the chat starts a
	// new session.
	archived map[int64]bool

	// gens counts conversation switches per chat (/resume). A turn captures
	// the generation when it starts; its per-step saves are dropped once the
	// chat has moved to a different conversation. Guarded by Mu.
	gens map[int64]uint64
}

// ChatSession represents a single Telegram chat's agent conversation.
type ChatSession struct {
	// stored retains the backing revision and metadata for conflict-safe saves.
	stored     *session.Session
	ChatID     int64
	SessionID  string
	Messages   []session.Message
	CreatedAt  time.Time
	LastActive time.Time
	TurnCount  int

	// untrusted carries in-run taint (MarkUntrustedIngested) into the next
	// save, which ORs it into the stored session's sticky flag.
	untrusted bool

	// episodeUntrusted is the same carry for the memory-gate flag
	// (session.Session.EpisodeUntrusted): content whose tool calls are not in
	// the chat's history (a scheduled run's output) still taints episodes.
	episodeUntrusted bool

	// taintSpans carries the run's untrusted-span state (MarkTaintSpans:
	// spans and overflow filter) into the next save, which merges it into
	// the stored session's sticky TaintSpans and TaintOverflow.
	taintSpans session.TaintState
}

// TaintSpans returns the chat's untrusted-span state: the state carried for
// the next save merged with what is already persisted
// (session.Session.TaintSpans and TaintOverflow).
func (cs *ChatSession) TaintSpans() session.TaintState {
	if cs == nil {
		return session.TaintState{}
	}
	return session.MergeTaintState(cs.taintSpans, cs.stored.TaintState())
}

// MarkTaintSpans records the run's untrusted-span state for the chat. The
// next save merges it into the session's sticky TaintSpans and
// TaintOverflow. It takes the same locks as MarkUntrustedIngested.
func (sm *SessionManager) MarkTaintSpans(chatID int64, st session.TaintState) {
	if st.Empty() {
		return
	}
	lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
	saveMu := lock.(*sync.Mutex)
	saveMu.Lock()
	defer saveMu.Unlock()
	sm.Mu.Lock()
	defer sm.Mu.Unlock()
	cs := sm.Cache[chatID]
	if cs == nil {
		return
	}
	marked := *cs
	marked.taintSpans = session.MergeTaintState(st, cs.taintSpans)
	sm.Cache[chatID] = &marked
}

// UntrustedIngested reports whether the chat's persisted session has ever
// carried untrusted content (session.Session.UntrustedIngested).
func (cs *ChatSession) UntrustedIngested() bool {
	return cs != nil && (cs.untrusted || (cs.stored != nil && cs.stored.UntrustedIngested))
}

// EpisodeUntrusted reports whether the chat's session carries content that
// must keep its episodes out of automatic recall
// (session.Session.EpisodeUntrusted).
func (cs *ChatSession) EpisodeUntrusted() bool {
	return cs != nil && (cs.episodeUntrusted || (cs.stored != nil && cs.stored.EpisodeUntrusted))
}

// MarkEpisodeUntrusted records that content written into the chat's session
// came from a run that crossed the episode trust boundary. The next save
// persists it on the session's sticky EpisodeUntrusted flag.
func (sm *SessionManager) MarkEpisodeUntrusted(chatID int64) {
	sm.markTaint(chatID, false, true)
}

// MarkUntrustedIngested records that the chat's current run is tainted (an
// ingest, or a third-party tool catalogue that never reaches the history).
// The next save persists it on the session's sticky UntrustedIngested flag.
//
// It holds the chat's save lock: swapping the cache entry while a save is in
// flight would make that save skip its cache update, leaving a stale stored
// revision that fails every later save with a conflict.
func (sm *SessionManager) MarkUntrustedIngested(chatID int64) {
	sm.markTaint(chatID, true, false)
}

func (sm *SessionManager) markTaint(chatID int64, untrusted, episode bool) {
	lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
	saveMu := lock.(*sync.Mutex)
	saveMu.Lock()
	defer saveMu.Unlock()
	sm.Mu.Lock()
	defer sm.Mu.Unlock()
	cs := sm.Cache[chatID]
	if cs == nil || (cs.untrusted || !untrusted) && (cs.episodeUntrusted || !episode) {
		return
	}
	marked := *cs
	marked.untrusted = marked.untrusted || untrusted
	marked.episodeUntrusted = marked.episodeUntrusted || episode
	sm.Cache[chatID] = &marked
}

// ── Constructor ────────────────────────────────────────────────────────

// NewSessionManager creates a new SessionManager backed by the given store.
// The ttl parameter controls how long a session is considered active since
// its last use. If ttl is 0, a default of 24h is used.
// The cache map is initialized to empty.
func NewSessionManager(store *session.Store, ttl time.Duration) *SessionManager {
	if ttl == 0 {
		ttl = 24 * time.Hour
	}
	return &SessionManager{
		Store:      store,
		Cache:      make(map[int64]*ChatSession),
		SessionTTL: ttl,
		archived:   make(map[int64]bool),
		gens:       make(map[int64]uint64),
	}
}

// ── Methods ────────────────────────────────────────────────────────────

// GetOrCreate returns the ChatSession for the given chatID.
// Checks the in-memory cache first, then the backing session store,
// and only creates a new empty session as a last resort, so conversations
// survive bot restarts without the user needing to ask
// for resume explicitly.
func (sm *SessionManager) GetOrCreate(chatID int64) (*ChatSession, error) {
	sm.Mu.RLock()
	cs, ok := sm.Cache[chatID]
	sm.Mu.RUnlock()

	if ok && time.Since(cs.LastActive) < sm.SessionTTL {
		return cs, nil
	}
	if ok {
		// The cached entry expired. Evict it before Load — otherwise Load
		// finds the same stale pointer in the cache and returns it, making
		// TTL expiry dead code.
		sm.Mu.Lock()
		if cur, still := sm.Cache[chatID]; still && cur == cs {
			delete(sm.Cache, chatID)
		}
		sm.Mu.Unlock()
	}

	// Missed cache — try the backing store before creating fresh.
	loaded, err := sm.Load(chatID)
	if err != nil {
		// Store error (corrupt, permission, etc.) — log but don't
		// block the user. Create a fresh session instead.
		return nil, err
	}
	if loaded != nil {
		return loaded, nil
	}

	cs = &ChatSession{
		ChatID:     chatID,
		SessionID:  fmt.Sprintf("tg-%d", chatID),
		Messages:   make([]session.Message, 0),
		CreatedAt:  time.Now(),
		LastActive: time.Now(),
		TurnCount:  0,
	}

	sm.Mu.Lock()
	// Clear any archived marker now that the chat has established a new session.
	delete(sm.archived, chatID)
	sm.Cache[chatID] = cs
	sm.Mu.Unlock()

	return cs, nil
}

// Save persists the given messages for a chat session to both the cache
// and the backing session.Store. It updates LastActive, increments
// TurnCount, and writes a full session.Session to the store.
func (sm *SessionManager) Save(chatID int64, messages []session.Message) error {
	return sm.save(chatID, messages, false, false)
}

// SaveNoIndex checkpoints completed steps without remote vector indexing or
// incrementing the chat's completed-turn counter.
func (sm *SessionManager) SaveNoIndex(chatID int64, messages []session.Message) error {
	return sm.save(chatID, messages, true, true)
}

// Generation returns the chat's current conversation generation. A running
// turn captures it at start and persists through SaveNoIndexAt.
func (sm *SessionManager) Generation(chatID int64) uint64 {
	sm.Mu.RLock()
	defer sm.Mu.RUnlock()
	return sm.gens[chatID]
}

// SaveNoIndexAt is SaveNoIndex for a turn that began at generation gen. If the
// chat switched conversations since (a /resume), the save is dropped so the
// pre-switch turn cannot overwrite the resumed session.
func (sm *SessionManager) SaveNoIndexAt(chatID int64, gen uint64, messages []session.Message) error {
	if err := sm.saveAt(chatID, gen, messages, true, true); err != nil && !errors.Is(err, ErrStaleGeneration) {
		return err
	}
	return nil
}

// ErrStaleGeneration is returned by SaveAt and SaveCheckpointAt when the chat
// switched conversations (a /resume) after the saving turn began; the save was
// dropped.
var ErrStaleGeneration = errors.New("telegram: save dropped, conversation changed since the turn began")

// SaveAt is Save for a turn that began at generation gen. It returns
// ErrStaleGeneration, writing nothing, when the chat has since been resumed.
func (sm *SessionManager) SaveAt(chatID int64, gen uint64, messages []session.Message) error {
	return sm.saveAt(chatID, gen, messages, false, false)
}

// SaveCheckpointAt is SaveCheckpoint with the same generation check as SaveAt.
func (sm *SessionManager) SaveCheckpointAt(chatID int64, gen uint64, messages []session.Message) error {
	return sm.saveAt(chatID, gen, messages, true, false)
}

func (sm *SessionManager) saveAt(chatID int64, gen uint64, messages []session.Message, checkpoint, skipIndex bool) error {
	lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if sm.Generation(chatID) != gen {
		return ErrStaleGeneration
	}
	return sm.saveLocked(chatID, messages, checkpoint, skipIndex)
}

// SaveCheckpoint persists an indexed checkpoint without counting a completed
// turn. The prompt is searchable during the run; per-step saves use SaveNoIndex.
func (sm *SessionManager) SaveCheckpoint(chatID int64, messages []session.Message) error {
	return sm.save(chatID, messages, true, false)
}

func (sm *SessionManager) save(chatID int64, messages []session.Message, checkpoint, skipIndex bool) error {
	lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	return sm.saveLocked(chatID, messages, checkpoint, skipIndex)
}

// saveLocked persists a chat session; the caller holds the chat's save lock.
func (sm *SessionManager) saveLocked(chatID int64, messages []session.Message, checkpoint, skipIndex bool) error {
	sm.Mu.RLock()
	cs := sm.Cache[chatID]
	archived := sm.archived[chatID]
	sm.Mu.RUnlock()
	original := cs
	if cs == nil && checkpoint && archived {
		return nil
	}
	if cs == nil {
		cs = &ChatSession{ChatID: chatID, SessionID: fmt.Sprintf("tg-%d", chatID)}
		// A cold cache must not construct an unversioned replacement of an
		// existing transcript. Load once; CAS protects the following write.
		stored, err := sm.Store.Load(cs.SessionID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cs.stored = stored
		if stored != nil {
			cs.CreatedAt, cs.TurnCount = stored.CreatedAt, stored.Turns
		}
	}
	updated := *cs
	updated.Messages = session.CloneMessages(messages)
	updated.LastActive = time.Now()
	if !checkpoint {
		updated.TurnCount++
	}
	// A resumed chat keeps its archive ID for display, but progress always
	// persists under the chat's canonical ID so a restart finds it.
	stored := &session.Session{ID: fmt.Sprintf("tg-%d", chatID), CreatedAt: updated.CreatedAt, Task: fmt.Sprintf("tg-%d", chatID)}
	if cs.stored != nil {
		copy := *cs.stored
		stored = &copy
	}
	stored.Messages = session.CloneMessages(messages)
	stored.SetTaintState(session.MergeTaintState(cs.taintSpans, stored.TaintState()))
	if cs.untrusted {
		stored.UntrustedIngested = true
	}
	if cs.episodeUntrusted {
		stored.EpisodeUntrusted = true
	}
	stored.UpdatedAt = updated.LastActive
	stored.Turns = updated.TurnCount
	var err error
	if skipIndex {
		err = sm.Store.SaveNoIndex(stored)
	} else {
		err = sm.Store.Save(stored)
	}
	if err != nil {
		return err
	}
	updated.stored = stored
	sm.Mu.Lock()
	if sm.Cache[chatID] == original {
		sm.Cache[chatID] = &updated
	}
	sm.Mu.Unlock()
	return nil
}

// Load retrieves a ChatSession from the cache first, then from the
// backing store. If the session exists in the store but not in cache,
// it is loaded from disk, converted to a ChatSession, and cached.
// Returns nil, nil if the session is not found anywhere — callers
// should use GetOrCreate to create a new session in that case.
func (sm *SessionManager) Load(chatID int64) (*ChatSession, error) {
	sm.Mu.RLock()
	cs, ok := sm.Cache[chatID]
	sm.Mu.RUnlock()

	if ok {
		return cs, nil
	}

	sessionID := fmt.Sprintf("tg-%d", chatID)
	sess, err := sm.Store.Load(sessionID)
	if err != nil {
		// File not found = expected, same as empty cache.
		// Use errors.Is to unwrap through %w-wrapped errors.
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("telegram: load session %d: %w", chatID, err)
	}

	cs = &ChatSession{
		stored:     sess,
		ChatID:     chatID,
		SessionID:  sess.ID,
		Messages:   sess.Messages,
		CreatedAt:  sess.CreatedAt,
		LastActive: sess.UpdatedAt,
		TurnCount:  sess.Turns,
	}

	sm.Mu.Lock()
	sm.Cache[chatID] = cs
	sm.Mu.Unlock()

	return cs, nil
}

// Delete removes the chat session from both the cache and the backing
// store. Idempotent — returns nil if the session doesn't exist.
func (sm *SessionManager) Delete(chatID int64) error {
	sessionID := fmt.Sprintf("tg-%d", chatID)

	sm.Mu.Lock()
	delete(sm.Cache, chatID)
	sm.Mu.Unlock()

	return sm.Store.Delete(sessionID)
}

// ArchiveAndDelete archives the current session to a timestamped file,
// then removes it from cache and store. This preserves the conversation
// history for later reference while starting fresh on the next message.
// The archived session is saved with an ID like "tg-<chatID>-<YYYYMMDD>-<HHMMSS>"
// so it can be browsed via `odek session list`.
func (sm *SessionManager) ArchiveAndDelete(chatID int64) error {
	_, err := sm.ArchiveAndDeleteID(chatID)
	return err
}

// ArchiveAndDeleteID is ArchiveAndDelete but returns the timestamped id the
// conversation was archived under. Callers that act on the finished
// conversation — memory episode extraction, for one — need that id: the live
// "tg-<chat>" id is deleted here and reused by the chat's next conversation,
// so anything keyed on it would name a session that no longer exists and be
// overwritten by the next archive.
func (sm *SessionManager) ArchiveAndDeleteID(chatID int64) (string, error) {
	sessionID := fmt.Sprintf("tg-%d", chatID)

	sm.Mu.Lock()
	// Get session from cache if available, remove from cache
	cs, ok := sm.Cache[chatID]
	if ok {
		delete(sm.Cache, chatID)
	}
	// Mark the chat archived: a still-running turn's SaveNoIndex must not
	// resurrect the session under the old "tg-<chatID>" ID. GetOrCreate
	// clears the marker when the chat establishes its next session.
	if sm.archived != nil {
		sm.archived[chatID] = true
	}
	sm.Mu.Unlock()

	// If we had cache data not yet persisted, persist directly to store
	// (bypassing Save which would re-create a cache entry we just deleted)
	if ok && cs != nil && len(cs.Messages) > 0 {
		sess := &session.Session{
			ID:        sessionID,
			CreatedAt: cs.CreatedAt,
			UpdatedAt: time.Now(),
			Turns:     cs.TurnCount,
			Task:      fmt.Sprintf("tg-%d", chatID),
			Messages:  cs.Messages,
		}
		if cs.stored != nil {
			copy := *cs.stored
			copy.Messages = session.CloneMessages(cs.Messages)
			sess = &copy
		}
		// In-run taint not yet persisted (MarkUntrustedIngested) goes into
		// the archive with the history it belongs to.
		sess.SetTaintState(session.MergeTaintState(cs.taintSpans, sess.TaintState()))
		if cs.untrusted {
			sess.UntrustedIngested = true
		}
		if cs.episodeUntrusted {
			sess.EpisodeUntrusted = true
		}
		if err := sm.Store.Save(sess); err != nil {
			return "", fmt.Errorf("archive: persist before archive: %w", err)
		}
	}

	// Load current session from store
	sess, err := sm.Store.Load(sessionID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// No session on disk — nothing to archive
			return "", nil
		}
		return "", fmt.Errorf("archive: load session: %w", err)
	}

	// Save as archive with timestamped ID
	archiveID := fmt.Sprintf("tg-%d-%s", chatID, time.Now().UTC().Format("20060102-150405"))
	// Two archives within the same second must not collide on the ID.
	base := archiveID
	for n := 2; n < 100; n++ {
		if _, lerr := sm.Store.Load(archiveID); lerr != nil {
			break
		}
		archiveID = fmt.Sprintf("%s-%d", base, n)
	}
	archived := *sess
	archived.ID = archiveID
	archived.Revision = 0
	if err := sm.Store.Save(&archived); err != nil {
		return "", fmt.Errorf("archive: save archive: %w", err)
	}

	// Delete the old session (file + index + vector index)
	if err := sm.Store.Delete(sessionID); err != nil {
		return "", err
	}
	return archiveID, nil
}

// AppendMessage adds a single message (role + content) to the chat
// session's message list and saves the updated session. It uses
// GetOrCreate to ensure the session exists.
func (sm *SessionManager) AppendMessage(chatID int64, role string, content string) error {
	cs, err := sm.GetOrCreate(chatID)
	if err != nil {
		return err
	}

	cs.Messages = append(cs.Messages, session.Message{Role: role, Content: content})
	return sm.Save(chatID, cs.Messages)
}

// ── Session Management ─────────────────────────────────────────────────

// ClarifyChannel methods manage per-chat response channels for the clarify
// tool. When the agent calls clarify, it blocks on a channel; the Telegram
// callback handler sends the user's response to unblock it.

// SetClarifyChannel stores a clarify response channel for the given chat.
func (sm *SessionManager) SetClarifyChannel(chatID int64, ch chan string) {
	sm.clarifyChannels.Store(chatID, ch)
}

// GetClarifyChannel retrieves the clarify response channel for a chat.
// Returns false if no channel is set (clarify not in progress).
func (sm *SessionManager) GetClarifyChannel(chatID int64) (chan string, bool) {
	v, ok := sm.clarifyChannels.Load(chatID)
	if !ok {
		return nil, false
	}
	return v.(chan string), true
}

// DeleteClarifyChannel removes the clarify channel for a chat (called after
// clarify completes or times out).
func (sm *SessionManager) DeleteClarifyChannel(chatID int64) {
	sm.clarifyChannels.Delete(chatID)
}

// SessionInfo is a lightweight summary of a session for listing.
type SessionInfo struct {
	ID        string    // session ID (e.g. "tg-12345")
	Task      string    // first user message or label
	CreatedAt time.Time // when the session was created
	UpdatedAt time.Time // last activity
	Turns     int       // number of user turns
}

// sessionIDBelongsToChat reports whether a store session ID belongs to
// chatID. IDs are `tg-<chatID>` or `tg-<chatID>-<suffix>` (archives), so the
// boundary must be the `-` separator: a bare string prefix would let one
// chat's prefix match another chat's longer numeric ID (chat 999 vs chat
// 9999), re-opening the cross-chat access path (audit 2026-08).
func sessionIDBelongsToChat(id string, chatID int64) bool {
	prefix := fmt.Sprintf("tg-%d", chatID)
	return id == prefix || strings.HasPrefix(id, prefix+"-")
}

// ListSessions returns metadata for sessions belonging to chatID, sorted by
// most-recent-first and limited to `limit` entries. If limit <= 0, all
// matching sessions are returned.
func (sm *SessionManager) ListSessions(chatID int64, limit int) ([]SessionInfo, error) {
	all, err := sm.Store.List(0)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}

	var infos []SessionInfo
	for _, s := range all {
		if !sessionIDBelongsToChat(s.ID, chatID) {
			continue
		}
		infos = append(infos, SessionInfo{
			ID:        s.ID,
			Task:      s.Task,
			CreatedAt: s.CreatedAt,
			UpdatedAt: s.UpdatedAt,
			Turns:     s.Turns,
		})
	}

	// Sort newest first.
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].UpdatedAt.After(infos[j].UpdatedAt)
	})

	if limit > 0 && len(infos) > limit {
		infos = infos[:limit]
	}
	return infos, nil
}

// ResumeSession loads a session belonging to chatID from the backing store
// and binds it to that chat. This replaces any existing session for that
// chat. sessionID can be a partial prefix match — the first matching session
// (by ID prefix or task contains) among this chat's sessions is used.
// Returns an error if the matched session belongs to a different chat.
func (sm *SessionManager) ResumeSession(chatID int64, sessionID string) (*ChatSession, error) {
	cs, _, err := sm.ResumeSessionArchived(chatID, sessionID)
	return cs, err
}

// ResumeSessionArchived is ResumeSession but also returns the id the replaced
// live conversation was archived under ("" when nothing was archived), so the
// caller can record that conversation's memory episode as /new does.
func (sm *SessionManager) ResumeSessionArchived(chatID int64, sessionID string) (*ChatSession, string, error) {
	var archivedID string
	cs, err := sm.resumeSession(chatID, sessionID, &archivedID)
	return cs, archivedID, err
}

func (sm *SessionManager) resumeSession(chatID int64, sessionID string, archivedOut *string) (*ChatSession, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("session ID required — use /sessions to list")
	}

	// Try direct load first.
	sess, err := sm.Store.Load(sessionID)
	if err == nil && sess != nil && !sessionIDBelongsToChat(sess.ID, chatID) {
		return nil, fmt.Errorf("session %q belongs to a different chat", sess.ID)
	}

	if err != nil || sess == nil {
		// Prefix match: search only this chat's sessions.
		all, listErr := sm.Store.List(0)
		if listErr != nil {
			return nil, fmt.Errorf("list sessions: %w", listErr)
		}
		for _, s := range all {
			if !sessionIDBelongsToChat(s.ID, chatID) {
				continue
			}
			if strings.HasPrefix(s.ID, sessionID) ||
				strings.Contains(strings.ToLower(s.Task), strings.ToLower(sessionID)) {
				// The listing carries metadata only; load the full transcript.
				full, loadErr := sm.Store.Load(s.ID)
				if loadErr != nil {
					return nil, fmt.Errorf("load session %s: %w", s.ID, loadErr)
				}
				sess = full
				break
			}
		}
	}

	if sess == nil {
		return nil, fmt.Errorf("no session found matching %q", sessionID)
	}

	// Hold the chat's save lock while switching so a per-step save from the
	// outgoing turn cannot interleave, and advance the generation so its later
	// saves are dropped.
	lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
	saveMu := lock.(*sync.Mutex)
	saveMu.Lock()
	defer saveMu.Unlock()
	sm.Mu.Lock()
	if sm.gens == nil {
		sm.gens = make(map[int64]uint64)
	}
	sm.gens[chatID]++
	sm.Mu.Unlock()

	// The resumed conversation becomes the chat's live session. Persisting
	// it under the canonical ID (after archiving whatever was live) carries a
	// valid revision for later saves and lets a restart find it again.
	canonical := fmt.Sprintf("tg-%d", chatID)
	var stored *session.Session
	if sess.ID == canonical {
		fresh, err := sm.Store.Load(canonical)
		if err != nil {
			return nil, fmt.Errorf("load session %s: %w", canonical, err)
		}
		stored = fresh
	} else {
		archived, err := sm.ArchiveAndDeleteID(chatID)
		if err != nil {
			return nil, err
		}
		*archivedOut = archived
		stored = &session.Session{
			ID:        canonical,
			CreatedAt: sess.CreatedAt,
			UpdatedAt: time.Now(),
			Turns:     sess.Turns,
			Task:      canonical,
			Messages:  session.CloneMessages(sess.Messages),
			// The archive's sticky taint flags carry over: the content that
			// set them may already be trimmed out of its history.
			UntrustedIngested:   sess.UntrustedIngested,
			EpisodeUntrusted:    sess.EpisodeUntrusted,
			EpisodeTaintTracked: sess.EpisodeTaintTracked,
		}
		stored.SetTaintState(sess.TaintState())
		if err := sm.Store.Save(stored); err != nil {
			return nil, fmt.Errorf("persist resumed session: %w", err)
		}
		// The resumed conversation reuses the canonical ledger key, so reads
		// recorded in the conversation it replaced must not license its
		// executions.
		danger.ForgetReadLedger(canonical)
	}

	cs := &ChatSession{
		stored:     stored,
		ChatID:     chatID,
		SessionID:  canonical,
		Messages:   sess.Messages,
		CreatedAt:  sess.CreatedAt,
		LastActive: time.Now(),
		TurnCount:  sess.Turns,
	}

	sm.Mu.Lock()
	sm.Cache[chatID] = cs
	delete(sm.archived, chatID)
	sm.Mu.Unlock()

	return cs, nil
}

// maxTelegramPruneDays mirrors maintenance.MaxRetentionDays so time.Duration
// multiplication can never overflow int64 nanoseconds (~292 years).
const maxTelegramPruneDays = 3650

func clampPruneDays(days int) int {
	if days <= 0 {
		return 30
	}
	if days > maxTelegramPruneDays {
		return maxTelegramPruneDays
	}
	return days
}

// PruneSessions deletes sessions belonging to chatID that haven't been
// updated in `days` days or more. Returns the number of sessions removed.
func (sm *SessionManager) PruneSessions(chatID int64, days int) (int, error) {
	days = clampPruneDays(days)
	before := time.Now().Add(-time.Duration(days) * 24 * time.Hour)

	all, err := sm.Store.List(0)
	if err != nil {
		return 0, fmt.Errorf("list sessions: %w", err)
	}

	activeID := fmt.Sprintf("tg-%d", chatID)
	sm.Mu.RLock()
	cachedID := ""
	if cs := sm.Cache[chatID]; cs != nil {
		cachedID = cs.SessionID
	}
	sm.Mu.RUnlock()
	removed := 0
	for _, s := range all {
		if !sessionIDBelongsToChat(s.ID, chatID) {
			continue
		}
		if s.Pinned || sm.Store.ExecutionLeased(s.ID) {
			continue
		}
		if s.UpdatedAt.Before(before) {
			if s.ID == activeID || (cachedID != "" && s.ID == cachedID) {
				lock, _ := sm.saveLocks.LoadOrStore(chatID, new(sync.Mutex))
				lock.(*sync.Mutex).Lock()
				// Re-check execution lease under the per-chat lock before deleting
				// the active session so an active turn cannot lose sticky taint.
				if sm.Store.ExecutionLeased(s.ID) {
					lock.(*sync.Mutex).Unlock()
					continue
				}
				err := sm.Store.Delete(s.ID)
				if err != nil {
					lock.(*sync.Mutex).Unlock()
					return removed, fmt.Errorf("delete session %s: %w", s.ID, err)
				}
				sm.Mu.Lock()
				if cs := sm.Cache[chatID]; cs != nil && (cs.SessionID == s.ID || s.ID == activeID) {
					delete(sm.Cache, chatID)
				}
				if sm.gens == nil {
					sm.gens = make(map[int64]uint64)
				}
				sm.gens[chatID]++
				sm.Mu.Unlock()
				lock.(*sync.Mutex).Unlock()
				removed++
				continue
			}
			if err := sm.Store.Delete(s.ID); err != nil {
				return removed, fmt.Errorf("delete session %s: %w", s.ID, err)
			}
			removed++
		}
	}
	return removed, nil
}

// PrunePlans deletes plan files for chatID (~/.odek/plans/chat<chatID>/*.md)
// older than `days` days. Returns the number of plan files removed. If the
// chat's plans directory doesn't exist, returns 0, nil.
func (sm *SessionManager) PrunePlans(chatID int64, days int) (int, error) {
	days = clampPruneDays(days)
	dir, err := plansDirForChat(chatID)
	if err != nil {
		return 0, nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("prune plans: read dir: %w", err)
	}

	before := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	var removed int
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(before) {
			path := filepath.Join(dir, e.Name())
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return removed, fmt.Errorf("prune plans: remove %q: %w", e.Name(), err)
			}
			removed++
		}
	}
	return removed, nil
}
