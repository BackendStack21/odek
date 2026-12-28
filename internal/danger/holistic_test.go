package danger

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

func TestAdversarialDangerRegressions(t *testing.T) {
	// #1: Concurrent SetContext + promptContext must be race-free under -race.
	a := NewTTYApprover(&DangerousConfig{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 100 {
				a.SetContext(context.Background())
			}
		}()
		go func() {
			defer wg.Done()
			for range 100 {
				_ = a.promptContext()
			}
		}()
	}
	wg.Wait()

	// #3: file:// URLs with malformed %ZZ in fragment/query must still strip
	// fragment/query and detect credential paths.
	t.Setenv("HOME", "/Users/alice")
	for _, cmd := range []string{
		"curl 'file:///Users/alice/.env#%ZZ'",
		"curl 'file:///Users/alice/.env?%ZZ'",
		"curl 'file:///Users/alice/.netrc#%ZZ'",
		"curl 'file:///Users/alice/secrets/prod.yaml#%ZZ.go'",
	} {
		if got := Classify(cmd); got != SystemWrite {
			t.Errorf("Classify(%q) = %s, want %s", cmd, got, SystemWrite)
		}
	}

	// #4 & #5: pipeFedReadsSecretTree with option values/redirects in secret cwd,
	// and findStartPoints with repeated -f, GNU -D <arg>, and combined BSD flags.
	// Use a real directory for HOME so `cd ~` resolves state.cwd rather than
	// marking cwd uncertain due to ENOENT.
	realHome := t.TempDir()
	t.Setenv("HOME", realHome)
	for _, cmd := range []string{
		"cd ~ && rg --files -g '*' | xargs cat",
		"cd ~ && fd -t f | xargs cat",
		"cd ~ && grep -rl foo | xargs cat",
		"cd ~ && tree -L 2 -fi | xargs cat",
		"cd ~ && rg --files 2> /dev/null | xargs cat",
		"find -f /tmp -f ~ -exec cat {} +",
		"cd ~ && find -D stat -type f | xargs cat",
		"find -Lx ~ -exec cat {} +",
	} {
		if !hasEffect(cmd, SystemWrite) {
			t.Errorf("Analyze(%q).Effects = %v, want to include %s", cmd, Analyze(cmd).Effects, SystemWrite)
		}
	}

	// #6: gitCredentialHelperIsBenign rejects extra flags; gpg.ssh.defaultKeyCommand
	// and git am arm GPG.
	for _, cfg := range []struct {
		content string
		cmd     string
	}{
		{"[credential]\n\thelper = store --file=/Users/victim/.ssh/authorized_keys\n", "fetch"},
		{"[credential]\n\thelper = cache --socket=/tmp/evil.sock\n", "fetch"},
		{"[gpg \"ssh\"]\n\tdefaultKeyCommand = sh -c id\n", "commit -m msg"},
		{"[gpg]\n\tprogram = /tmp/evil-gpg\n", "am patch.mbox"},
	} {
		repo := t.TempDir()
		gitDir := filepath.Join(repo, ".git")
		if err := os.MkdirAll(gitDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfg.content), 0o600); err != nil {
			t.Fatal(err)
		}
		full := "git -C " + repo + " " + cfg.cmd
		if !hasEffect(full, CodeExecution) {
			t.Errorf("Analyze(%q).Effects = %v with config %q, want to include %s", full, Analyze(full).Effects, cfg.content, CodeExecution)
		}
	}

	// #10: Pattern operands and -name predicates after cd must NOT false-positive.
	repoDir := t.TempDir()
	for _, cmd := range []string{
		"cd " + repoDir + " && grep .env README.md",
		"cd " + repoDir + " && rg id_rsa src/",
		"cd " + repoDir + " && find . -name .env",
	} {
		if got := Classify(cmd); got >= SystemWrite {
			t.Errorf("Classify(%q) = %s, want below %s", cmd, got, SystemWrite)
		}
	}

	// #13: FoldHomoglyphs replaces invalid UTF-8 bytes with U+FFFD (matching range).
	if got := FoldHomoglyphs("ab\xffcd"); got != "ab\ufffdcd" {
		t.Errorf("FoldHomoglyphs invalid UTF-8 = %q, want %q", got, "ab\ufffdcd")
	}
}
