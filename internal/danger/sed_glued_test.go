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

// The argument of a sed command may follow it without a space.
func TestSedGluedArguments(t *testing.T) {
	for _, script := range []string{
		"1etouch out", "etouch out", "$!etouch out", "p;etouch out", "/a/{etouch out\n}", "i\\\nx\netouch out", "a x\n1etouch out", ":a;etouch out", "b x etouch out", "#n\netouch out",
	} {
		for _, c := range []string{"sed '" + script + "' f", "sed -n -e p -e '" + script + "' f", "sed -ne '" + script + "' f", "sed --expression='" + script + "' f"} {
			if got := Classify(c); Rank(got) < Rank(CodeExecution) {
				t.Errorf("%q is %s, but runs touch", c, got)
			}
		}
	}
	for _, script := range []string{"wmain.go", "1Wout", "p;wout", "/a/wout", "/a/!wout", "1,2wout;p", "s/a/b/;wout", "1{p;wout\n}", "a x\nwout"} {
		if c := "sed -n '" + script + "' f"; Rank(Classify(c)) < Rank(LocalWrite) {
			t.Errorf("%q is %s, but writes a file", c, Classify(c))
		}
	}
	if c := "sed -n 'w/tmp;/../../etc/passwd' f"; Rank(Classify(c)) < Rank(SystemWrite) {
		t.Errorf("%q is %s", c, Classify(c))
	}
	if c := "sed -n 'w/etc/passwd' f"; Rank(Classify(c)) < Rank(SystemWrite) {
		t.Errorf("%q is %s", c, Classify(c))
	}
	for _, c := range []string{
		"sed -n 1,5p README.md", "sed -n '/^w/p' write.go", "sed 's/;echo/x/' e.go", "sed -n '/func e/,/^}/p' event.go", "sed -e 'b end' -e 's/a/b/;:end' f",
		"sed 'a hello world' f", "sed 'i\\\nexport A=1\\\nwhile' f", "sed -e '1i\\' -e 'x' f", "sed '/foo/d;s/a/b/2;$d' f", "sed ':a;N;$!ba;s/\\n/ /g' f", "sed y/abc/wer/ f", "sed -n '$=' f",
	} {
		if got := Classify(c); got != Safe {
			t.Errorf("%q is %s", c, got)
		}
	}
}

// TestSedOracle asks the real sed whether a script that is safe to the
// classifier writes a file or runs a program after all.
func TestSedOracle(t *testing.T) {
	sed, err := exec.LookPath("sed")
	if err != nil {
		t.Skip(err)
	}
	bin := t.TempDir()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "mark"), []byte("#!"+sh+"\n: >ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pieces := []string{
		"1", "$", "2,3", "1,", "0~2", ",+1", "/a/", "/a/I", "\\,a,", "!", " ", ";", ";", "\n", "\n", "{", "}", "p", "d", "n", "N", "=", "l", "l1", "q", "D", "G", "x",
		"s/a/b/", "s/a/b/g", "s/[/]/b/", "s,a,b,", "s,[,],b,", "s/a/mark/", "e", "e", "I", "M", "2", "y/ab/ba/", "yaabaaa", "a", "a ", "i\\", "c\\\n", "text", "\\", "\\\n", "#", "#n\n",
		":x", "bx", "t", "T", "wout", "Wout", "w out", "emark", "emark", "e mark", "w", "rin", "R in", "}", "[", "]", "z", "F", "v", "Q", "-", "a\\text",
	}
	limit := 2 * time.Second
	if d, err := time.ParseDuration(os.Getenv("DANGER_ORACLE")); err == nil {
		limit = d
	}
	seed := rand.Uint64()
	r, tried := rand.New(rand.NewPCG(seed, 0)), 0
	for end := time.Now().Add(limit); time.Now().Before(end); {
		var b strings.Builder
		for range 1 + r.IntN(7) {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		script := b.String()
		if Classify("sed '"+script+"' in") != Safe {
			continue
		}
		tried++
		work, err := os.MkdirTemp(bin, "work")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "in"), []byte("a\nab\nmark\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond) // some loop
		cmd := exec.CommandContext(ctx, sed, script, "in")
		cmd.Dir, cmd.Env = work, []string{"PATH=" + bin}
		_ = cmd.Run()
		cancel()
		files, err := os.ReadDir(work)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 1 {
			t.Fatalf("seed %d: sed %q leaves %v, but is safe to the classifier", seed, script, files)
		}
		_ = os.RemoveAll(work)
	}
	if tried == 0 {
		t.Error("no script was tried")
	}
}
