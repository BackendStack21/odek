//go:build unix

package artifact

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestValidateRejectsFIFOWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe.out")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := Validate(Ref{
			Schema:    SchemaArtifactRef,
			ID:        "fifo-1",
			URI:       "file://" + fifo,
			MediaType: "text/plain",
			SHA256:    "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		}, []string{root})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Validate accepted a FIFO; want non-regular rejection")
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("Validate error = %v, want non-regular file rejection", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Validate blocked on FIFO")
	}
}
