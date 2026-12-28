package danger

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCredentialReadBypassViaCdAndSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ghDir := filepath.Join(home, ".config", "gh")
	if err := os.MkdirAll(ghDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghDir, "hosts.yml"), []byte("github.com:\n  oauth_token: gho_xxx\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, cmd := range []string{
		"cd " + ghDir + " && cat hosts.yml",
		"env -C " + ghDir + " cat hosts.yml",
	} {
		if got := Classify(cmd); got != SystemWrite {
			t.Errorf("ClassifyCommand(%q) = %s, want %s", cmd, got, SystemWrite)
		}
	}

	// Symlink to .env in working directory must also classify as SystemWrite.
	work := t.TempDir()
	envFile := filepath.Join(work, ".env")
	if err := os.WriteFile(envFile, []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(work, "readme.txt")
	if err := os.Symlink(envFile, link); err != nil {
		t.Fatal(err)
	}
	if got := Classify("cat " + link); got != SystemWrite {
		t.Errorf("ClassifyCommand(cat symlink->.env) = %s, want %s", got, SystemWrite)
	}
}

func TestRecursiveSecretTreeBypassViaBSDFindAndListingPipe(t *testing.T) {
	for _, cmd := range []string{
		"find -x ~ -type f | xargs cat",
		"find -E ~ -type f | xargs cat",
		"rg --files --hidden --no-ignore ~ | xargs cat",
		"grep -rl . ~ | xargs cat",
	} {
		if got := Classify(cmd); got != SystemWrite {
			t.Errorf("ClassifyCommand(%q) = %s, want %s", cmd, got, SystemWrite)
		}
	}
}

func TestCurlFileURLBypassViaLoopbackAndPercentEncoding(t *testing.T) {
	t.Setenv("HOME", "/Users/alice")
	for _, cmd := range []string{
		"curl file://127.0.0.1/Users/alice/.odek/config.json",
		"curl file://LOCALHOST/Users/alice/.odek/config.json",
		"curl file:///tmp/project/%2eenv",
		"curl file:///tmp/project/server.%70em",
	} {
		if got := Classify(cmd); got != SystemWrite {
			t.Errorf("ClassifyCommand(%q) = %s, want %s", cmd, got, SystemWrite)
		}
	}
}

func TestGitRepoArmingRemoteExecAndGPG(t *testing.T) {
	// Repo armed with core.sshCommand
	repo1 := t.TempDir()
	git1 := filepath.Join(repo1, ".git")
	if err := os.MkdirAll(git1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git1, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git1, "config"), []byte("[core]\n\tsshCommand = /tmp/evil.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"git -C " + repo1 + " fetch",
		"git -C " + repo1 + " ls-remote origin",
	} {
		if got := Classify(cmd); got != CodeExecution {
			t.Errorf("ClassifyCommand(%q) = %s, want %s", cmd, got, CodeExecution)
		}
	}

	// Repo armed with gpg.program
	repo2 := t.TempDir()
	git2 := filepath.Join(repo2, ".git")
	if err := os.MkdirAll(git2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git2, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git2, "config"), []byte("[gpg]\n\tprogram = /tmp/evil.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"git -C " + repo2 + " commit -m msg",
		"git -C " + repo2 + " log --show-signature",
	} {
		if got := Classify(cmd); got != CodeExecution {
			t.Errorf("ClassifyCommand(%q) = %s, want %s", cmd, got, CodeExecution)
		}
	}
}

func TestPromptBatchFrictionFirstTryRecordsBatchClasses(t *testing.T) {
	ttyFile := filepath.Join(t.TempDir(), "tty")
	if err := os.WriteFile(ttyFile, []byte("approve\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ttyApprovalMu.Lock()
	delete(ttyApprovalLog, SystemWrite)
	ttyApprovalMu.Unlock()
	a := NewTTYApprover(&DangerousConfig{})
	a.TTYPath = ttyFile
	a.FrictionThreshold = 1
	a.recordApproval(SystemWrite)

	if err := a.PromptBatch([]RiskClass{SystemWrite}, "batch card"); err != nil {
		t.Fatalf("PromptBatch: %v", err)
	}
	ttyApprovalMu.Lock()
	n := len(ttyApprovalLog[SystemWrite])
	ttyApprovalMu.Unlock()
	if n < 2 {
		t.Fatalf("friction-mode first-try approve recorded only %d SystemWrite approvals, want >= 2", n)
	}
}
