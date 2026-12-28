package resource

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSessionResolverRefusesSymlinkAndNonSessionJSON(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real.json")
	if err := os.WriteFile(realPath, []byte(`{"id":"real","messages":[{"role":"user","content":"secret"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "alias.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}
	nonSessionPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(nonSessionPath, []byte(`{"api_key":"sk-secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	r := NewSessionResolver(dir)
	if _, err := r.Load(context.Background(), "alias"); err == nil {
		t.Fatal("SessionResolver.Load followed an in-dir symlink")
	}
	if _, err := r.Load(context.Background(), "config"); err == nil {
		t.Fatal("SessionResolver.Load accepted a non-session JSON object without an id")
	}
}
