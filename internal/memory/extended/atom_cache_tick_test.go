package extended

import (
	"bytes"
	"os"
	"testing"
	"time"
)

// pinFileSettle sets fileSettle for one test. Tests about cache hits on files
// they have just written pin it to 0 so those files count as settled.
func pinFileSettle(t *testing.T, d time.Duration) {
	t.Helper()
	old := fileSettle
	fileSettle = d
	t.Cleanup(func() { fileSettle = old })
}

// tickRewrite stands in for a coarse file clock: after a rewrite by another
// store or process inside one clock tick, the file keeps the mtime it had.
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

// An atom rewritten through another AtomStore (an operator command beside a
// running daemon) inside one clock tick keeps its chunk mtime; the chunk
// cache must not keep serving the old text.
func TestRED_AtomChunkCache_SameTickRewriteIsSeen(t *testing.T) {
	// The forced-equal mtime must stay unsettled however slow the runner is.
	pinFileSettle(t, time.Hour)
	dir := t.TempDir()
	a := NewAtomStore(dir)
	b := NewAtomStore(dir)
	const id = "20260101-chunktickmmmmmm"
	if err := a.Add(testAtom(id, "first text"), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.chunkText(id); err != nil || got != "first text" {
		t.Fatalf("setup: chunkText = %q, %v", got, err)
	}
	tickRewrite(t, a.chunkPath(id), func() {
		if err := b.Add(testAtom(id, "fresh text"), 0); err != nil {
			t.Fatal(err)
		}
	})
	got, err := a.chunkText(id)
	if err != nil {
		t.Fatal(err)
	}
	if got != "fresh text" {
		t.Fatalf("chunkText = %q after a same-tick rewrite, want %q", got, "fresh text")
	}
}

// atoms.json carries each atom's source class, which decides its trust. A
// same-length rewrite inside one tick (user_said and file_read are both nine
// bytes) keeps size and mtime; a metadata cache filled by reading another
// writer's file must not keep serving the old class.
func TestRED_AtomMetaCache_SameTickSameSizeRewriteIsSeen(t *testing.T) {
	// The forced-equal mtime must stay unsettled however slow the runner is.
	pinFileSettle(t, time.Hour)
	dir := t.TempDir()
	a := NewAtomStore(dir)
	const id = "20260101-metatickmmmmmmm"
	atom := testAtom(id, "the user likes tabs")
	atom.SourceClass = SourceUserSaid
	if err := NewAtomStore(dir).Add(atom, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.List(); err != nil || len(got) != 1 || got[0].SourceClass != SourceUserSaid {
		t.Fatalf("setup: List = %+v, %v", got, err)
	}
	tickRewrite(t, a.atomsFile, func() {
		data, err := os.ReadFile(a.atomsFile)
		if err != nil {
			t.Fatal(err)
		}
		swapped := bytes.Replace(data, []byte(`"`+SourceUserSaid+`"`), []byte(`"`+SourceFileRead+`"`), 1)
		if bytes.Equal(swapped, data) || len(swapped) != len(data) {
			t.Fatal("setup: rewrite must change the bytes and keep the length")
		}
		if err := os.WriteFile(a.atomsFile, swapped, 0600); err != nil {
			t.Fatal(err)
		}
	})
	got, err := a.List()
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if got[0].SourceClass != SourceFileRead {
		t.Fatalf("List served source class %q after a same-size same-tick rewrite, want %q", got[0].SourceClass, SourceFileRead)
	}
}

// renameInWithMtime stands in for an atomic writer that wrote its temp file
// before the cache settled and renamed it into place after: the new file
// arrives carrying the old, settled mtime.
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

// settledPast is an hour ago with a non-zero nanosecond part, so the
// atoms.json cache's whole-second guard does not mask the test.
func settledPast() time.Time {
	return time.Now().Add(-time.Hour).Truncate(time.Second).Add(123456789)
}

func TestRED_AtomChunkCache_RenamedInChunkWithSettledMtimeIsSeen(t *testing.T) {
	dir := t.TempDir()
	a := NewAtomStore(dir)
	const id = "20260101-chunkrenamemmmm"
	if err := a.Add(testAtom(id, "first text"), 0); err != nil {
		t.Fatal(err)
	}
	path := a.chunkPath(id)
	old := settledPast()
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if got, err := a.chunkText(id); err != nil || got != "first text" {
		t.Fatalf("setup: chunkText = %q, %v", got, err)
	}
	if c := a.chunkCache[id]; !c.settled {
		t.Fatal("setup: an hour-old chunk should be cached as settled")
	}
	renameInWithMtime(t, path, []byte("fresh text"), old)
	if got, err := a.chunkText(id); err != nil || got != "fresh text" {
		t.Fatalf("chunkText = %q, %v after a renamed-in chunk kept the settled mtime, want %q", got, err, "fresh text")
	}
}

func TestRED_AtomMetaCache_RenamedInFileWithSettledMtimeIsSeen(t *testing.T) {
	dir := t.TempDir()
	a := NewAtomStore(dir)
	const id = "20260101-metarenamemmmmm"
	atom := testAtom(id, "the user likes tabs")
	atom.SourceClass = SourceUserSaid
	if err := a.Add(atom, 0); err != nil {
		t.Fatal(err)
	}
	old := settledPast()
	if err := os.Chtimes(a.atomsFile, old, old); err != nil {
		t.Fatal(err)
	}
	if got, err := a.List(); err != nil || len(got) != 1 || got[0].SourceClass != SourceUserSaid {
		t.Fatalf("setup: List = %+v, %v", got, err)
	}
	if c := a.metaCache; c == nil || !c.settled {
		t.Fatal("setup: an hour-old atoms.json should be cached as settled")
	}
	data, err := os.ReadFile(a.atomsFile)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Replace(data, []byte(`"`+SourceUserSaid+`"`), []byte(`"`+SourceFileRead+`"`), 1)
	renameInWithMtime(t, a.atomsFile, swapped, old)
	got, err := a.List()
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if got[0].SourceClass != SourceFileRead {
		t.Fatalf("List served source class %q after a renamed-in atoms.json kept the settled mtime, want %q", got[0].SourceClass, SourceFileRead)
	}
}

// A missing or unreadable chunk is an error and is never cached.
func TestAtomChunkCache_MissingOrUnreadableChunkIsAnError(t *testing.T) {
	a := NewAtomStore(t.TempDir())
	const id = "20260101-chunkerrormmmmm"
	if _, err := a.chunkText(id); err == nil {
		t.Fatal("chunkText of a missing chunk must fail")
	}
	if err := os.MkdirAll(a.chunkPath(id), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.chunkText(id); err == nil {
		t.Fatal("chunkText of an unreadable chunk must fail")
	}
	if _, ok := a.chunkCache[id]; ok {
		t.Fatal("a failed read must not be cached")
	}
}

// The settle rule must not turn the caches off: with the real window, an
// hour-old chunk and atoms.json are served from memory until they change.
func TestAtomCaches_SettledStampsAreServed(t *testing.T) {
	dir := t.TempDir()
	a := NewAtomStore(dir)
	const id = "20260101-settledhitmmmmm"
	if err := a.Add(testAtom(id, "first text"), 0); err != nil {
		t.Fatal(err)
	}
	old := settledPast()
	for _, p := range []string{a.chunkPath(id), a.atomsFile} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.List(); err != nil {
		t.Fatal(err)
	}
	parses := a.atomsParses.Load()
	a.chunkCacheMu.Lock()
	entry := a.chunkCache[id]
	entry.text = "CACHED"
	a.chunkCache[id] = entry
	a.chunkCacheMu.Unlock()

	got, err := a.List()
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if got[0].Text != "CACHED" {
		t.Fatalf("List text = %q, want the settled chunk cache to be served", got[0].Text)
	}
	if n := a.atomsParses.Load() - parses; n != 0 {
		t.Fatalf("List re-parsed a settled atoms.json %d times, want 0", n)
	}
}

// Extraction adds atoms in bursts, and the Gets that follow each Add (dedup,
// association checks) land inside the settle window. They must not re-parse
// atoms.json each time: what the store wrote itself, under the store lock,
// is what is on disk.
func TestRED_AtomMetaCache_OwnWriteServesGetsInsideTheWindow(t *testing.T) {
	pinFileSettle(t, time.Hour) // nothing settles during the test
	a := NewAtomStore(t.TempDir())
	const id = "20260101-ownwritemmmmmmm"
	if err := a.Add(testAtom(id, "the user likes tabs"), 0); err != nil {
		t.Fatal(err)
	}
	before := a.atomsParses.Load()
	for i := 0; i < 5; i++ {
		if _, err := a.Get(id); err != nil {
			t.Fatal(err)
		}
	}
	if n := a.atomsParses.Load() - before; n > 1 {
		t.Fatalf("5 Gets after an Add parsed atoms.json %d times, want at most 1", n)
	}
}

// The store's own write is trusted only while atoms.json is still that file:
// another writer's rename brings a different file even when it carries the
// same mtime and size.
func TestAtomMetaCache_OwnWriteYieldsToARenamedInFile(t *testing.T) {
	pinFileSettle(t, time.Hour)
	a := NewAtomStore(t.TempDir())
	const id = "20260101-ownrenamemmmmmm"
	atom := testAtom(id, "the user likes tabs")
	atom.SourceClass = SourceUserSaid
	if err := a.Add(atom, 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(a.atomsFile)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.atomsFile)
	if err != nil {
		t.Fatal(err)
	}
	swapped := bytes.Replace(data, []byte(`"`+SourceUserSaid+`"`), []byte(`"`+SourceFileRead+`"`), 1)
	renameInWithMtime(t, a.atomsFile, swapped, info.ModTime())
	got, err := a.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.SourceClass != SourceFileRead {
		t.Fatalf("Get served source class %q after a renamed-in atoms.json, want %q", got.SourceClass, SourceFileRead)
	}
}

// A store's own write is no exemption either: a same-length change that
// keeps the file's identity, size and mtime (an in-place edit, or a second
// rename in the same tick that recycles the freed inode) must be seen.
func TestRED_AtomMetaCache_OwnWriteThenSameStampChangeIsSeen(t *testing.T) {
	pinFileSettle(t, time.Hour)
	a := NewAtomStore(t.TempDir())
	const id = "20260101-ownstampmmmmmmm"
	atom := testAtom(id, "the user likes tabs")
	atom.SourceClass = SourceUserSaid
	if err := a.Add(atom, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := a.Get(id); err != nil || got.SourceClass != SourceUserSaid {
		t.Fatalf("setup: Get = %+v, %v", got, err)
	}
	tickRewrite(t, a.atomsFile, func() {
		data, err := os.ReadFile(a.atomsFile)
		if err != nil {
			t.Fatal(err)
		}
		swapped := bytes.Replace(data, []byte(`"`+SourceUserSaid+`"`), []byte(`"`+SourceFileRead+`"`), 1)
		if err := os.WriteFile(a.atomsFile, swapped, 0600); err != nil {
			t.Fatal(err)
		}
	})
	got, err := a.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.SourceClass != SourceFileRead {
		t.Fatalf("Get served source class %q after a same-stamp change following the store's own write, want %q", got.SourceClass, SourceFileRead)
	}
}
