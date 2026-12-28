package danger

import (
	"context"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An escaped separator is part of a word, so a # after it starts no comment
// and what follows runs.
func TestEscapedSeparatorStartsNoComment(t *testing.T) {
	want := Classify("curl https://example.com")
	for _, c := range []string{
		`echo \ # ; curl https://example.com`,
		`echo a\ # && curl https://example.com`,
		"echo \\\t# ; curl https://example.com",
		`echo \;# ; curl https://example.com`,
		`echo \|# | curl https://example.com`,
		`echo \&# & curl https://example.com`,
		`echo \(# ; curl https://example.com`,
		`echo \ #; curl https://example.com # as asked`,
		"echo a\\\n# ; curl https://example.com",
		`echo $(echo \ # ; curl https://example.com)`,
		"echo $(echo \\ # ; curl https://example.com\n)",
		"echo $(echo \\ #)\ncurl https://example.com",
		`echo \\\ # ; curl https://example.com`,
	} {
		if got := Classify(c); Rank(got) < Rank(want) {
			t.Errorf("%q is %s, but runs curl", c, got)
		}
	}
	for _, c := range []string{
		`echo a # ; curl https://example.com`,
		`echo \\ # ; curl https://example.com`,
		"echo \\\n# ; curl https://example.com",
		"echo a \\\n# ; curl https://example.com",
		"# it's\necho a",
	} {
		if got := Classify(c); got != Safe {
			t.Errorf("%q is %s, but runs only echo", c, got)
		}
	}
}

// TestSafeRunsNothingElse asks real shells whether a command that is safe to
// the classifier runs another program after all. Odd quotes, escapes,
// comments and here-documents must not hide it. The only other program is a
// stub that leaves a mark.
func TestSafeRunsNothingElse(t *testing.T) {
	var shells []string
	for _, name := range []string{"dash", "bash", "sh"} {
		if path, err := exec.LookPath(name); err == nil && len(shells) < 2 {
			shells = append(shells, path)
		}
	}
	if len(shells) == 0 {
		t.Skip("no shell")
	}
	bin, work := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte("#!"+shells[0]+"\n: >\"$RAN\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pieces := []string{
		"echo", "echo a", "curl https://x", "curl https://x", "curl https://x", "#", "#", "# ", "\\", "\\ ", "\\\t", "\\;", "\\#", "\\'", "\\\"", "\\\\", "\\\n",
		"'", "'", "\"", "\"", "''", "\"\"", "$'", "\n", "\n", ";", "&&", "||", "|", "&", "(", ")", "{ ", ";}", "`", "$(", "$((", "))", "1", "a", "\t",
		"<<E", "\nE\n", "<<'E'", ":", "\r", "true", "${a}", "${a#", "}", "$#", "[[ ", "]]",
	}
	limit := 3 * time.Second
	if d, err := time.ParseDuration(os.Getenv("DANGER_ORACLE")); err == nil {
		limit = d
	}
	seed := rand.Uint64()
	r, tried := rand.New(rand.NewPCG(seed, 0)), 0
	for end := time.Now().Add(limit); time.Now().Before(end); {
		var b strings.Builder
		for range 2 + r.IntN(8) {
			b.WriteString(pieces[r.IntN(len(pieces))])
			if r.IntN(3) == 0 {
				b.WriteByte(' ')
			}
		}
		command := b.String()
		if !strings.Contains(command, "curl") || Classify(command) != Safe {
			continue
		}
		tried++
		for _, sh := range shells {
			ran := filepath.Join(work, "ran")
			_ = os.Remove(ran)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, sh, "-c", command)
			cmd.Dir, cmd.Env, cmd.WaitDelay = work, []string{"PATH=" + bin, "RAN=" + ran}, time.Second
			_ = cmd.Run() // most of them are not valid
			cancel()
			if _, err := os.Stat(ran); err == nil {
				t.Fatalf("seed %d: %s runs curl in %q, which is safe to the classifier", seed, filepath.Base(sh), command)
			}
		}
	}
	if tried == 0 {
		t.Error("no command was tried")
	}
}
