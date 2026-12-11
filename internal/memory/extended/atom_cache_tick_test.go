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
// bytes) keeps size and mtime; the metadata cache must not keep serving the
// old class.
func TestRED_AtomMetaCache_SameTickSameSizeRewriteIsSeen(t *testing.T) {
	dir := t.TempDir()
	a := NewAtomStore(dir)
	const id = "20260101-metatickmmmmmmm"
	atom := testAtom(id, "the user likes tabs")
	atom.SourceClass = SourceUserSaid
	if err := a.Add(atom, 0); err != nil {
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
