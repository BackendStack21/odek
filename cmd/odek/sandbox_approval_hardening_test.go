package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/sandbox"
)

func TestUnapprovedDockerfile_FailsClosedUnderDefaultSandbox(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("ODEK_APPROVE_PROJECT_SANDBOX", "")
	t.Setenv("ODEK_NO_SANDBOX", "")
	t.Setenv("ODEK_REQUIRE_SANDBOX", "")
	t.Setenv("HOME", t.TempDir())

	if err := os.WriteFile(filepath.Join(dir, sandbox.DockerfileName), []byte("FROM alpine:3.20\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := requireDockerfileBuildApproval()
	if !errors.Is(err, errSandboxConfig) {
		t.Fatalf("requireDockerfileBuildApproval() = %v, want wrapped errSandboxConfig", err)
	}

	// Under default-on (implicit) sandbox intent, ensureSandbox must fail
	// closed instead of silently degrading to unsandboxed host execution.
	resolved := config.ResolvedConfig{}
	_, _, _, err = ensureSandbox(resolved, nil, sandboxConfig{})
	if !errors.Is(err, errSandboxConfig) {
		t.Fatalf("ensureSandbox with unapproved Dockerfile = %v, want errSandboxConfig", err)
	}
}
