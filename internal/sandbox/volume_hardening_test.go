package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSanitizeVolumeMount_DanglingSymlinkAndReadonlyAndOptions(t *testing.T) {
	workdir := t.TempDir()

	// 1. Dangling ancestor symlink must be rejected.
	if err := os.Symlink("/nonexistent/host/target", filepath.Join(workdir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if got, ok := sanitizeVolumeMount("dangling/sub:/mnt", workdir); ok {
		t.Fatalf("dangling ancestor symlink was accepted: %q", got)
	}

	// 2. Disallowed mount propagation options and relative container dests must be rejected.
	if err := os.MkdirAll(filepath.Join(workdir, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"data:/mnt:rw,rshared",
		"data:/mnt:shared",
		"data:relative/dest:ro",
		"data:/mnt/../escape:ro",
		"data:/mnt:ro:extra",
	} {
		if got, ok := sanitizeVolumeMount(bad, workdir); ok {
			t.Fatalf("malformed/disallowed mount %q was accepted as %q", bad, got)
		}
	}

	// 3. Readonly sandbox forces :ro and strips :rw on extra volumes.
	got, ok := sanitizeVolumeMountWithReadonly("data:/mnt:rw,cached", workdir, true)
	if !ok {
		t.Fatal("expected valid volume mount under readonly sandbox to be accepted as ro")
	}
	if strings.Contains(got, ":rw") || !strings.HasSuffix(got, ":cached,ro") {
		t.Fatalf("readonly mount = %q, want :cached,ro suffix without rw", got)
	}
}
