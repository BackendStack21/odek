package memory

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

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
