package extended

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/BackendStack21/odek/internal/flock"
	"hash/maphash"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/fsatomic"
	"github.com/BackendStack21/odek/internal/session"
)

// atomMeta is the on-disk metadata record for a trusted atom. The atom text
// lives in a separate chunk file so metadata updates (pin, context) do not
// rewrite the full atom.
type atomMeta struct {
	ID          string      `json:"id"`
	SourceClass string      `json:"source_class"`
	Type        string      `json:"type"`
	CreatedAt   time.Time   `json:"created_at"`
	Context     AtomContext `json:"context,omitempty"`
	Pin         bool        `json:"pin,omitempty"`
	Confidence  float32     `json:"confidence,omitempty"`
}

// AtomStore persists MemoryAtoms to disk. Atom text is stored in
// extended/chunks/<id>.md; metadata is kept in extended/atoms.json.
// Operations are serialized by a per-instance RWMutex; instances sharing a
// directory also coordinate via the per-directory lock returned by dirLock.
type AtomStore struct {
	dir       string
	chunksDir string
	atomsFile string
	mu        sync.RWMutex
	// chunk cache: atom ID → (chunk stamp when loaded, text). Recall queries
	// List() every atom; the cache turns each repeated read into one Stat.
	// Like the episode index cache, it trusts only a settled stamp.
	chunkCache   map[string]chunkCacheEntry
	chunkCacheMu sync.Mutex

	// metaCache holds the parsed atoms.json used by List and Get. It is
	// served on the file's stamp (identity, size, settled nanosecond mtime,
	// see observeFile), which a rewrite cannot keep; inside the settle window
	// the file is re-read and the parse reused only for the same bytes.
	// saveAtomsLocked replaces it with what it wrote. atomsParses counts
	// parses (tests).
	metaCache   *metaCacheEntry
	metaCacheMu sync.Mutex
	atomsParses atomic.Int64
}

type metaCacheEntry struct {
	info    os.FileInfo // stat of atoms.json when loaded (file identity)
	size    int64
	mod     time.Time
	settled bool // mod was settled when observed (see observeFile)
	// sum and n identify the bytes metas was parsed from (or written as).
	// While the stamp is not settled, a read re-reads atoms.json and reuses
	// metas only when the bytes are the same, so the reads that follow a
	// burst of writes skip the parse without trusting any stamp.
	sum   uint64
	n     int
	metas []atomMeta
}

// atomsSumSeed keys the content sums of atoms.json for this process.
var atomsSumSeed = maphash.MakeSeed()

type chunkCacheEntry struct {
	info    os.FileInfo // stat of the chunk when loaded (file identity)
	mtime   time.Time
	size    int64
	settled bool // mtime was settled when observed (see observeFile)
	text    string
}

// sameFileStamp reports whether info describes the same file (device and
// inode), with the same mtime and size, as a cached stat.
func sameFileStamp(cached, info os.FileInfo) bool {
	return cached != nil && os.SameFile(cached, info) &&
		info.ModTime().Equal(cached.ModTime()) && info.Size() == cached.Size()
}

// fileSettle is how much older than the moment it was observed a file's
// mtime must be before a cache relies on it. File clocks tick coarsely (ext4,
// tmpfs: a few ms; HFS+, ext3: 1 s; FAT: 2 s), so another store or process
// that rewrites a chunk or atoms.json inside one tick can leave mtime, size
// and (in place, or with a recycled inode) inode exactly as they were.
var fileSettle = 3 * time.Second // a var only so tests can pin the window

// observeFile stats path and reports whether its mtime was settled: older
// than fileSettle at a moment taken before the stat. A write after that
// moment gets an mtime no earlier than one clock tick before it, so a settled
// mtime on the same file (device and inode, see sameFileStamp) that is still
// equal on a later stat proves the file was not written since. The file
// identity is what covers rename: a file renamed into place keeps the mtime
// its temp file was written with, which may predate the observation, but it
// is a different file, because the temp file existed beside the old one. The
// rule assumes a local file clock that does not step back across the window.
// An unsettled mtime may be shared by a same-tick rewrite.
func observeFile(path string) (os.FileInfo, bool, error) {
	at := time.Now()
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	return info, info.ModTime().Before(at.Add(-fileSettle)), nil
}

// NewAtomStore creates an AtomStore rooted at dir (e.g. ~/.odek/memory/extended).
func NewAtomStore(dir string) *AtomStore {
	return &AtomStore{
		dir:       dir,
		chunksDir: filepath.Join(dir, "chunks"),
		atomsFile: filepath.Join(dir, "atoms.json"),
	}
}

// Add persists a new atom. The atom ID is validated for path safety and the
// text is capped to maxChars.
func (s *AtomStore) Add(atom MemoryAtom, maxChars int) error {
	if err := session.ValidateSessionID(atom.ID); err != nil {
		return fmt.Errorf("extended store: invalid atom id: %w", err)
	}
	if atom.Text == "" {
		return fmt.Errorf("extended store: empty text")
	}
	if maxChars > 0 && len(atom.Text) > maxChars {
		atom.Text = atom.Text[:maxChars]
		// Back off to the last rune boundary so truncation cannot split a
		// multi-byte UTF-8 character.
		for len(atom.Text) > 0 && !utf8.ValidString(atom.Text) {
			atom.Text = atom.Text[:len(atom.Text)-1]
		}
	}

	lock := dirLock(s.dir)
	lock.Lock()
	defer lock.Unlock()
	release, err := s.lockFile()
	if err != nil {
		return err
	}
	defer release()

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.chunksDir, 0700); err != nil {
		return fmt.Errorf("extended store: mkdir chunks: %w", err)
	}

	metas, err := s.loadAtomsLocked()
	if err != nil {
		return err
	}

	// Write chunk file.
	chunkPath := s.chunkPath(atom.ID)
	if err := fsatomic.WriteFile(chunkPath, []byte(atom.Text), 0600); err != nil {
		return fmt.Errorf("extended store: write chunk: %w", err)
	}

	// Update or append metadata.
	meta := atomMeta{
		ID:          atom.ID,
		SourceClass: atom.SourceClass,
		Type:        atom.Type,
		CreatedAt:   atom.CreatedAt,
		Context:     atom.Context,
		Pin:         atom.Pin,
		Confidence:  atom.Confidence,
	}
	replaced := false
	for i, m := range metas {
		if m.ID == atom.ID {
			metas[i] = meta
			replaced = true
			break
		}
	}
	if !replaced {
		metas = append(metas, meta)
	}

	if err := s.saveAtomsLocked(metas); err != nil {
		return err
	}
	return nil
}

// Get loads an atom by ID.
// ErrAtomNotFound is wrapped by Get when no atom has the requested id.
var ErrAtomNotFound = errors.New("atom not found")

// Get returns the atom with the given id.
func (s *AtomStore) Get(id string) (MemoryAtom, error) {
	if err := session.ValidateSessionID(id); err != nil {
		return MemoryAtom{}, fmt.Errorf("extended store: invalid atom id: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	metas, err := s.loadAtomsCachedLocked()
	if err != nil {
		return MemoryAtom{}, err
	}
	var meta atomMeta
	found := false
	for _, m := range metas {
		if m.ID == id {
			meta = m
			found = true
			break
		}
	}
	if !found {
		return MemoryAtom{}, fmt.Errorf("extended store: atom %s not found: %w", id, ErrAtomNotFound)
	}

	text, err := os.ReadFile(s.chunkPath(id))
	if err != nil {
		return MemoryAtom{}, fmt.Errorf("extended store: read chunk %s: %w", id, err)
	}

	return MemoryAtom{
		ID:          meta.ID,
		Text:        string(text),
		SourceClass: meta.SourceClass,
		Type:        meta.Type,
		CreatedAt:   meta.CreatedAt,
		Context:     meta.Context,
		Pin:         meta.Pin,
		Confidence:  meta.Confidence,
	}, nil
}

// Remove deletes an atom by ID.
func (s *AtomStore) Remove(id string) error {
	if err := session.ValidateSessionID(id); err != nil {
		return fmt.Errorf("extended store: invalid atom id: %w", err)
	}

	lock := dirLock(s.dir)
	lock.Lock()
	defer lock.Unlock()
	release, err := s.lockFile()
	if err != nil {
		return err
	}
	defer release()

	s.mu.Lock()
	defer s.mu.Unlock()

	metas, err := s.loadAtomsLocked()
	if err != nil {
		return err
	}
	filtered := make([]atomMeta, 0, len(metas))
	for _, m := range metas {
		if m.ID != id {
			filtered = append(filtered, m)
		}
	}
	// Drop the cache entry so a recreated atom with a coincidentally equal
	// mtime cannot serve stale text.
	s.chunkCacheMu.Lock()
	delete(s.chunkCache, id)
	s.chunkCacheMu.Unlock()
	if len(filtered) == len(metas) {
		return fmt.Errorf("extended store: atom %s not found", id)
	}

	if err := os.Remove(s.chunkPath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("extended store: remove chunk %s: %w", id, err)
	}
	if err := s.saveAtomsLocked(filtered); err != nil {
		return err
	}
	return nil
}

// List returns all persisted atoms sorted by CreatedAt descending.
func (s *AtomStore) List() ([]MemoryAtom, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	metas, err := s.loadAtomsCachedLocked()
	if err != nil {
		return nil, err
	}

	atoms := make([]MemoryAtom, 0, len(metas))
	for _, meta := range metas {
		text, err := s.chunkText(meta.ID)
		if err != nil {
			continue
		}
		atoms = append(atoms, MemoryAtom{
			ID:          meta.ID,
			Text:        string(text),
			SourceClass: meta.SourceClass,
			Type:        meta.Type,
			CreatedAt:   meta.CreatedAt,
			Context:     meta.Context,
			Pin:         meta.Pin,
			Confidence:  meta.Confidence,
		})
	}
	sort.Slice(atoms, func(i, j int) bool {
		return atoms[i].CreatedAt.After(atoms[j].CreatedAt)
	})
	return atoms, nil
}

// Pin sets or clears the Pin flag on an atom.
func (s *AtomStore) Pin(id string, pin bool) error {
	if err := session.ValidateSessionID(id); err != nil {
		return fmt.Errorf("extended store: invalid atom id: %w", err)
	}

	lock := dirLock(s.dir)
	lock.Lock()
	defer lock.Unlock()
	release, err := s.lockFile()
	if err != nil {
		return err
	}
	defer release()

	s.mu.Lock()
	defer s.mu.Unlock()

	metas, err := s.loadAtomsLocked()
	if err != nil {
		return err
	}
	found := false
	for i, m := range metas {
		if m.ID == id {
			metas[i].Pin = pin
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("extended store: atom %s not found", id)
	}
	return s.saveAtomsLocked(metas)
}

// Size returns the total on-disk size of the trusted atom store in bytes
// (chunks + atoms.json).
func (s *AtomStore) Size() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sizeLocked()
}

// AtomSize returns the estimated on-disk bytes for a single atom: its chunk
// file plus its proportional share of atoms.json.
func (s *AtomStore) AtomSize(id string) (int64, error) {
	if err := session.ValidateSessionID(id); err != nil {
		return 0, fmt.Errorf("extended store: invalid atom id: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	metas, err := s.loadAtomsCachedLocked()
	if err != nil {
		return 0, err
	}
	if len(metas) == 0 {
		return 0, fmt.Errorf("extended store: atom %s not found", id)
	}

	var meta atomMeta
	found := false
	for _, m := range metas {
		if m.ID == id {
			meta = m
			found = true
			break
		}
	}
	if !found {
		return 0, fmt.Errorf("extended store: atom %s not found", id)
	}

	info, err := os.Stat(s.chunkPath(meta.ID))
	if err != nil {
		return 0, fmt.Errorf("extended store: stat chunk %s: %w", id, err)
	}
	chunkSize := info.Size()

	atomsJSONSize, err := s.atomsJSONSizeLocked()
	if err != nil {
		return 0, err
	}
	share := atomsJSONSize / int64(len(metas))

	return chunkSize + share, nil
}

// AtomSizes returns AtomSize for every stored atom from a single read of the
// metadata and a single stat of atoms.json. An atom whose chunk cannot be
// statted is left out of the map.
func (s *AtomStore) AtomSizes() (map[string]int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	metas, err := s.loadAtomsCachedLocked()
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(metas))
	if len(metas) == 0 {
		return out, nil
	}
	atomsJSONSize, err := s.atomsJSONSizeLocked()
	if err != nil {
		return nil, err
	}
	share := atomsJSONSize / int64(len(metas))
	for _, m := range metas {
		if session.ValidateSessionID(m.ID) != nil {
			continue
		}
		info, err := os.Stat(s.chunkPath(m.ID))
		if err != nil {
			continue
		}
		out[m.ID] = info.Size() + share
	}
	return out, nil
}

// Refresh reloads the store from disk. It is a no-op now that all reads go
// straight to disk, but it remains the extension point for future caching.
func (s *AtomStore) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nil
}

// loadAtomsCachedLocked is loadAtomsLocked for read-only callers: the parsed
// result is reused while atoms.json is unchanged on disk. The returned slice
// is shared and must not be modified. Caller must hold s.mu (read or write).
// A filesystem with whole-second mtimes never serves from the cache.
func (s *AtomStore) loadAtomsCachedLocked() ([]atomMeta, error) {
	info, settled, err := observeFile(s.atomsFile)
	if err != nil {
		return s.loadAtomsLocked()
	}
	s.metaCacheMu.Lock()
	c := s.metaCache
	s.metaCacheMu.Unlock()
	// The settle rule alone already makes a whole-second mtime safe; the
	// Nanosecond guard is the older, stricter rule and is kept so such
	// filesystems keep re-reading as before.
	if c != nil && c.settled && sameFileStamp(c.info, info) && c.mod.Nanosecond() != 0 {
		return c.metas, nil
	}
	data, err := readAtomsFile(s.atomsFile)
	if err != nil {
		return nil, err
	}
	sum := maphash.Bytes(atomsSumSeed, data)
	var metas []atomMeta
	if c != nil && c.n == len(data) && c.sum == sum {
		metas = c.metas // the same bytes: no parse
	} else if metas, err = s.parseAtoms(data); err != nil {
		return nil, err
	}
	s.metaCacheMu.Lock()
	s.metaCache = &metaCacheEntry{info: info, size: info.Size(), mod: info.ModTime(), settled: settled, sum: sum, n: len(data), metas: metas}
	s.metaCacheMu.Unlock()
	return metas, nil
}

// loadAtomsLocked reads atoms.json. Caller must hold s.mu (read or write).
func (s *AtomStore) loadAtomsLocked() ([]atomMeta, error) {
	data, err := readAtomsFile(s.atomsFile)
	if err != nil {
		s.atomsParses.Add(1)
		return nil, err
	}
	return s.parseAtoms(data)
}

// readAtomsFile reads atoms.json; a missing file reads as empty.
func readAtomsFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("extended store: read atoms.json: %w", err)
	}
	return data, nil
}

// parseAtoms parses the bytes of atoms.json; empty bytes hold no atoms.
func (s *AtomStore) parseAtoms(data []byte) ([]atomMeta, error) {
	s.atomsParses.Add(1)
	if len(data) == 0 {
		return nil, nil
	}
	var metas []atomMeta
	if err := json.Unmarshal(data, &metas); err != nil {
		return nil, fmt.Errorf("extended store: parse atoms.json: %w", err)
	}
	return metas, nil
}

// saveAtomsLocked writes atoms.json atomically. Caller must hold s.mu and the
// dirLock.
func (s *AtomStore) saveAtomsLocked(metas []atomMeta) error {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return fmt.Errorf("extended store: mkdir: %w", err)
	}
	data, err := json.MarshalIndent(metas, "", "  ")
	if err != nil {
		return fmt.Errorf("extended store: marshal atoms.json: %w", err)
	}
	s.metaCacheMu.Lock()
	s.metaCache = nil
	s.metaCacheMu.Unlock()
	if err := fsatomic.WriteFile(s.atomsFile, data, 0600); err != nil {
		return fmt.Errorf("extended store: write atoms.json: %w", err)
	}
	// Keep what was just written, with its content sum, so the reads that
	// follow a burst of writes (dedup and association checks during
	// extraction) find the same bytes and skip the parse. The stamp is fresh,
	// so it is never trusted by itself (settled is false).
	if info, err := os.Stat(s.atomsFile); err == nil {
		s.metaCacheMu.Lock()
		s.metaCache = &metaCacheEntry{info: info, size: info.Size(), mod: info.ModTime(),
			sum: maphash.Bytes(atomsSumSeed, data), n: len(data), metas: append([]atomMeta(nil), metas...)}
		s.metaCacheMu.Unlock()
	}
	return nil
}

// atomsJSONSizeLocked returns the size of atoms.json. Caller must hold s.mu.
func (s *AtomStore) atomsJSONSizeLocked() (int64, error) {
	info, err := os.Stat(s.atomsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("extended store: stat atoms.json: %w", err)
	}
	return info.Size(), nil
}

// sizeLocked returns total trusted store size. Caller must hold s.mu.
func (s *AtomStore) sizeLocked() (int64, error) {
	var total int64
	if err := filepath.Walk(s.chunksDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	}); err != nil && !os.IsNotExist(err) {
		return 0, fmt.Errorf("extended store: walk chunks: %w", err)
	}
	size, err := s.atomsJSONSizeLocked()
	if err != nil {
		return 0, err
	}
	total += size
	return total, nil
}

// lockFile takes the cross-process advisory lock on atoms.json. The
// in-process dirLock serialises goroutines of one process; an operator
// command (prune, triage, forget) runs beside a serve or Telegram daemon
// that adds atoms, and two processes doing read-modify-write on atoms.json
// would otherwise lose each other's updates.
func (s *AtomStore) lockFile() (func(), error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, fmt.Errorf("extended store: mkdir: %w", err)
	}
	return flock.Lock(filepath.Join(s.dir, "atoms.lock"))
}

func (s *AtomStore) chunkPath(id string) string {
	return filepath.Join(s.chunksDir, id+".md")
}

// chunkText reads an atom chunk through the stat-keyed cache: a repeated
// List (each recall query) costs one Stat per unchanged atom instead of a
// full file read. A cached chunk is served only while it is the same file
// with the same size and settled mtime (see observeFile), so external edits
// are picked up even inside one clock tick or through a rename.
func (s *AtomStore) chunkText(id string) (string, error) {
	path := s.chunkPath(id)
	info, settled, err := observeFile(path)
	if err != nil {
		return "", err
	}
	s.chunkCacheMu.Lock()
	if c, ok := s.chunkCache[id]; ok && c.settled && sameFileStamp(c.info, info) {
		s.chunkCacheMu.Unlock()
		return c.text, nil
	}
	s.chunkCacheMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	text := string(data)
	s.chunkCacheMu.Lock()
	if s.chunkCache == nil {
		s.chunkCache = make(map[string]chunkCacheEntry)
	}
	// Bound the cache: atom stores hold a bounded atom population, but the
	// cache must never grow past the store itself. Past the cap the cache
	// resets wholesale — cheaper than eviction bookkeeping for a
	// warm-up-sized cache.
	if len(s.chunkCache) >= 4096 {
		s.chunkCache = make(map[string]chunkCacheEntry)
	}
	s.chunkCache[id] = chunkCacheEntry{info: info, mtime: info.ModTime(), size: info.Size(), settled: settled, text: text}
	s.chunkCacheMu.Unlock()
	return text, nil
}

// dirLocks serializes mutations across AtomStore instances that share the same
// directory, mirroring the pattern used by the legacy fact store.
var (
	dirLocksMu sync.Mutex
	dirLocks   = map[string]*sync.Mutex{}
)

func dirLock(dir string) *sync.Mutex {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	dirLocksMu.Lock()
	defer dirLocksMu.Unlock()
	mu := dirLocks[abs]
	if mu == nil {
		mu = &sync.Mutex{}
		dirLocks[abs] = mu
	}
	return mu
}
