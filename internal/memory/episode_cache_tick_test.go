package memory

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pinIndexSettle sets indexSettle for one test.
func pinIndexSettle(t *testing.T, d time.Duration) {
	t.Helper()
	old := indexSettle
	indexSettle = d
	t.Cleanup(func() { indexSettle = old })
}

// tickRewrite stands in for a coarse file clock: after a rewrite by another
// store or process inside one clock tick, index.json keeps the mtime it had.
func tickRewrite(t *testing.T, path string, rewrite func()) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	rewrite()
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
}

// A promote made through another EpisodeStore (another WebSocket connection,
// or `odek memory promote` beside a running daemon) must be visible to a store
// whose cached index has the same mtime as the rewritten file.
func TestRED_EpisodeIndex_SameTickPromoteIsSeen(t *testing.T) {
	dir := t.TempDir()
	a := NewEpisodeStore(dir, nil)
	b := NewEpisodeStore(dir, nil)
	const id = "sess-tick-promote"
	if err := a.WriteWithProvenance(id, "an episode that read a web page", 5, EpisodeProvenance{Untrusted: true, Sources: []string{"browser"}}); err != nil {
		t.Fatal(err)
	}
	if !a.EpisodePendingReview(id) {
		t.Fatal("setup: episode should be pending review")
	}
	tickRewrite(t, filepath.Join(dir, episodeIndexFile), func() {
		if err := b.Promote(id); err != nil {
			t.Fatal(err)
		}
	})
	if a.EpisodePendingReview(id) {
		t.Fatal("store A still serves the pre-promote index after a same-tick rewrite")
	}
}

// Size and inode are no proof either: an in-place rewrite of the same length
// (or an atomic one that recycles the inode) inside one tick leaves size,
// inode and mtime unchanged, and the cache must still not serve old content.
func TestRED_EpisodeIndex_SameTickSameSizeRewriteIsSeen(t *testing.T) {
	// The forced-equal mtime must stay unsettled however slow the runner is.
	pinIndexSettle(t, time.Hour)
	dir := t.TempDir()
	a := NewEpisodeStore(dir, nil)
	const id = "sess-tick-samesize"
	if err := a.WriteWithProvenance(id, "an episode that read a web page", 5, EpisodeProvenance{Untrusted: true, Sources: []string{"browser"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Promote(id); err != nil {
		t.Fatal(err)
	}
	idx, err := a.ReadIndex()
	if err != nil || len(idx) != 1 || !idx[0].Provenance.UserApproved {
		t.Fatalf("setup: index = %+v, %v; want one user-approved entry", idx, err)
	}
	path := filepath.Join(dir, episodeIndexFile)
	tickRewrite(t, path, func() {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		swapped := bytes.Replace(data, []byte(`"user_approved"`), []byte(`"auto_approved"`), 1)
		if bytes.Equal(swapped, data) || len(swapped) != len(data) {
			t.Fatal("setup: rewrite must change the bytes and keep the length")
		}
		if err := os.WriteFile(path, swapped, 0600); err != nil {
			t.Fatal(err)
		}
	})
	idx, err = a.ReadIndex()
	if err != nil || len(idx) != 1 {
		t.Fatalf("ReadIndex = %+v, %v", idx, err)
	}
	if p := idx[0].Provenance; p.UserApproved || !p.AutoApproved {
		t.Fatalf("ReadIndex served the cached provenance %+v after a same-size same-tick rewrite", p)
	}
}

// Search caches its ranked result per query. A promote or discard made by
// another store changes the candidate set without passing through this
// store's writeIndex, so the cached ranking must not outlive it.
func TestRED_EpisodeSearch_SiblingPromoteDropsQueryCache(t *testing.T) {
	dir := t.TempDir()
	rankCalls := 0
	rankAll := func(_ string, eps []EpisodeMeta) ([]EpisodeMeta, error) {
		rankCalls++
		return append([]EpisodeMeta(nil), eps...), nil
	}
	a := NewEpisodeStore(dir, rankAll)
	b := NewEpisodeStore(dir, nil)
	if err := a.Write("sess-trusted", "a trusted episode", 5); err != nil {
		t.Fatal(err)
	}
	const pending = "sess-pending"
	if err := a.WriteWithProvenance(pending, "an episode that read a web page", 5, EpisodeProvenance{Untrusted: true, Sources: []string{"browser"}}); err != nil {
		t.Fatal(err)
	}
	got, err := a.Search("anything", 10)
	if err != nil || len(got) != 1 {
		t.Fatalf("setup: Search = %d results, %v; want only the trusted episode", len(got), err)
	}
	if err := b.Promote(pending); err != nil {
		t.Fatal(err)
	}
	got, err = a.Search("anything", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("Search after a sibling promote = %d results (rank calls %d), want 2: the cached ranking outlived the change", len(got), rankCalls)
	}
}

// The settle rule must not turn the cache off: an index whose mtime is
// already settled is served from memory until the file changes.
func TestEpisodeIndex_SettledCacheIsServedUntilTheFileChanges(t *testing.T) {
	dir := t.TempDir()
	s := NewEpisodeStore(dir, nil)
	if err := s.Write("sess-settled", "a trusted episode", 5); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, episodeIndexFile)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadIndex(); err != nil {
		t.Fatal(err)
	}
	s.muCache.Lock()
	if !s.idxSettled || len(s.idxCache) != 1 {
		s.muCache.Unlock()
		t.Fatalf("an hour-old index was not cached as settled (settled=%v, %d entries)", s.idxSettled, len(s.idxCache))
	}
	s.idxCache[0].Summary = "CACHED"
	s.muCache.Unlock()

	idx, err := s.ReadIndex()
	if err != nil || len(idx) != 1 || idx[0].Summary != "CACHED" {
		t.Fatalf("ReadIndex = %+v, %v; want the settled cache to be served", idx, err)
	}

	// A rewrite now gets a fresh mtime, which can never equal the settled one.
	if err := NewEpisodeStore(dir, nil).Write("sess-other", "another trusted episode", 5); err != nil {
		t.Fatal(err)
	}
	idx, err = s.ReadIndex()
	if err != nil || len(idx) != 2 {
		t.Fatalf("ReadIndex after a rewrite = %d entries, %v; want 2", len(idx), err)
	}
}

// A repeated query over unchanged candidates reuses the cached ranking.
func TestEpisodeSearch_SameCandidatesReuseRanking(t *testing.T) {
	dir := t.TempDir()
	rankCalls := 0
	s := NewEpisodeStore(dir, func(_ string, eps []EpisodeMeta) ([]EpisodeMeta, error) {
		rankCalls++
		return append([]EpisodeMeta(nil), eps...), nil
	})
	if err := s.Write("sess-one", "a trusted episode", 5); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if got, err := s.Search("q", 5); err != nil || len(got) != 1 {
			t.Fatalf("Search = %d, %v", len(got), err)
		}
	}
	if rankCalls != 1 {
		t.Fatalf("rankFn called %d times for one query over unchanged candidates, want 1", rankCalls)
	}
}

// Candidate lists match only entry for entry in every field; the same instant
// in another location still matches.
func TestSameEpisodeCandidates(t *testing.T) {
	at := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	base := []EpisodeMeta{{SessionID: "s1", Turns: 5, CreatedAt: at, Summary: "x", Provenance: EpisodeProvenance{Untrusted: true, UserApproved: true}}}
	same := []EpisodeMeta{base[0]}
	same[0].CreatedAt = at.In(time.FixedZone("UTC+2", 2*3600))
	if !sameEpisodeCandidates(base, same) {
		t.Fatal("the same entries in another time zone must match")
	}
	changed := []EpisodeMeta{base[0]}
	changed[0].Provenance = EpisodeProvenance{Untrusted: true, AutoApproved: true}
	if sameEpisodeCandidates(base, changed) {
		t.Fatal("a changed provenance must not match")
	}
	if sameEpisodeCandidates(base, append(same, same...)) {
		t.Fatal("lists of different length must not match")
	}
}

// An index whose stat failed is cached unsettled, so it is never served.
func TestSetIndexCache_StatErrorIsNeverSettled(t *testing.T) {
	s := NewEpisodeStore(t.TempDir(), nil)
	s.muCache.Lock()
	s.setIndexCacheLocked([]EpisodeMeta{{SessionID: "s1"}}, nil, true, os.ErrNotExist)
	settled, mtime, size := s.idxSettled, s.idxMtime, s.idxSize
	s.muCache.Unlock()
	if settled || !mtime.IsZero() || size != 0 {
		t.Fatalf("after a stat error: settled=%v mtime=%v size=%d; want an unsettled, empty stamp", settled, mtime, size)
	}
}

// A corrupt or unreadable index is an error, never an empty index served
// from (or into) the cache.
func TestReadIndex_CorruptOrUnreadableIndexIsAnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, episodeIndexFile)
	if err := os.WriteFile(path, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	s := NewEpisodeStore(dir, nil)
	if _, err := s.ReadIndex(); err == nil || !strings.Contains(err.Error(), "parse episode index") {
		t.Fatalf("ReadIndex on a corrupt index = %v, want a parse error", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadIndex(); err == nil || !strings.Contains(err.Error(), "read episode index") {
		t.Fatalf("ReadIndex on an unreadable index = %v, want a read error", err)
	}
}

// renameInWithMtime stands in for an atomic writer that wrote its temp file
// in the tick the current file was written and stalled past the settle window
// before renaming it into place: the new file arrives carrying the old mtime.
func renameInWithMtime(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	tmp := path + ".renamed-in"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// A settled mtime is no proof when the new file is renamed in: rename keeps
// the mtime its temp file was written with. The renamed-in file is a
// different file, and the cache must notice.
func TestRED_EpisodeIndex_RenamedInFileWithSettledMtimeIsSeen(t *testing.T) {
	dir := t.TempDir()
	a := NewEpisodeStore(dir, nil)
	const id = "sess-renamed-in"
	if err := a.WriteWithProvenance(id, "an episode that read a web page", 5, EpisodeProvenance{Untrusted: true, Sources: []string{"browser"}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Promote(id); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, episodeIndexFile)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReadIndex(); err != nil {
		t.Fatal(err)
	}
	a.muCache.RLock()
	settled := a.idxSettled
	a.muCache.RUnlock()
	if !settled {
		t.Fatal("setup: an hour-old index should be cached as settled")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Replace(data, []byte(`"user_approved"`), []byte(`"auto_approved"`), 1)
	if bytes.Equal(swapped, data) || len(swapped) != len(data) {
		t.Fatal("setup: rewrite must change the bytes and keep the length")
	}
	renameInWithMtime(t, path, swapped, old)
	idx, err := a.ReadIndex()
	if err != nil || len(idx) != 1 {
		t.Fatalf("ReadIndex = %+v, %v", idx, err)
	}
	if p := idx[0].Provenance; p.UserApproved || !p.AutoApproved {
		t.Fatalf("ReadIndex served the cached provenance %+v after a renamed-in file kept the settled mtime", p)
	}
}
