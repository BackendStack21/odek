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
		"<<E", "\nE\n", "<<'E'", ":", "\r", "true", "&>/dev/null", "$'\\'", "(($a ", "${a} ", "$(echo ", "`echo : ", ">/dev/null", ">&2", "$(true) ", "${a}", "${a#", "}", "$#", "[[ ", "]]",
		"${a:-", "${a# ", "\"${a#", "\"${a:-", "${#a}", "$[", "]", "((", "`: ", "`echo", "${IFS}", "{a,", ",#}", "{", "$((1", "eval ", "sh -c ",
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

// A # inside ${ } is text, a backtick body ends at the next backtick whatever
// is in between, and dash knows no $[ ].
func TestCommentsInsideExpansions(t *testing.T) {
	for _, c := range []string{
		"echo ${a:- #} ; curl https://x",
		"echo ${a# #} ; curl https://x",
		"echo ${a:- ${b:- #}} ; curl https://x",
		"echo \"${a:-\"x # \"}\" ; curl https://x",
		"echo \"${a#'\"'}\" ; curl https://x\n: \"'\"",
		"echo `echo \\\\ # ; curl https://x`",
		"echo `: # x` ; curl https://x",
		"echo `# a \\\ncurl https://x`",
		"echo $(echo `: #` ; curl https://x)",
		"echo $[;curl https://x;echo ]",
		"echo $(( 1 # 2 )) ; curl https://x",
	} {
		if got := Classify(c); Rank(got) < Rank(NetworkEgress) && got != Unknown {
			t.Errorf("%q is %s, but runs curl", c, got)
		}
	}
	for _, c := range []string{
		"echo ${#a} # ; curl https://x",
		"echo \"${a:-b}\" # it's ; curl https://x",
		"echo ${a#b} ${a##*/} # ; curl https://x",
		"echo $((16#ff)) $[1+2] # ; curl https://x",
		"echo `echo a # b` # ; curl https://x",
		"echo \"$(echo \"${a:-b}\")\" # ; curl https://x",
	} {
		if got := Classify(c); got != Safe {
			t.Errorf("%q is %s, but runs only echo", c, got)
		}
	}
}

// The output of a command substitution may be nothing, whatever it seems to
// say, and then the next word is the command.
func TestSubstitutionThatPrintsNothing(t *testing.T) {
	deny := &DangerousConfig{Denylist: []string{"curl"}}
	for _, c := range []string{
		"$(echo : >/dev/null) curl https://x",
		"$(echo echo 2>&1 >&2) curl https://x",
		"`echo : | true` curl https://x",
		"$(echo : & wait) curl https://x",
		"$(printf : >&2) curl https://x",
		"ls && $(echo echo | true) curl https://x",
		"$(true) curl https://x",
		"`echo :  ((`curl https://x",
		"`echo : '`curl https://x",
		"$(echo : ${x?}) curl https://x",
	} {
		if got := Classify(c); Rank(got) < Rank(NetworkEgress) && got != Unknown {
			t.Errorf("%q is %s, but runs curl", c, got)
		}
		if got := deny.ActionForCommand(c); got != Deny {
			t.Errorf("%q: %s, although curl is denied", c, got)
		}
	}
	for _, c := range []string{
		"x=$(echo a | tr a b); echo $x",
		"$(echo echo) curl",
		"echo \"$(echo a >/dev/null)\" curl; ls $(echo a; echo b)",
	} {
		if got := Classify(c); got != Safe {
			t.Errorf("%q is %s, but does no harm", c, got)
		}
	}
	// What an echo says still counts.
	if got := Classify("rm -rf $(echo / ; true)"); Rank(got) < Rank(Destructive) {
		t.Errorf("a wipe is %s", got)
	}
}

// The sh that runs a command is often dash, which knows less than bash.
func TestDashReadsItDifferently(t *testing.T) {
	deny := &DangerousConfig{Denylist: []string{"curl"}}
	for _, c := range []string{
		"echo a &>/dev/null curl https://x",
		"echo a &>> /dev/null curl https://x",
		"echo $'\\' ; curl https://x #'",
		"echo \"$(echo $'\\' ; curl https://x #'\n)\"",
		"(($(true) curl https://x))",
		"(($a $b curl https://x))",
		"((`true` curl https://x)) >/dev/null",
		"((1; $a curl https://x))",
		"(($a  >&2 curl https://x)) ;",
		"(( <<'E' curl https://x&)) ",
		"((<>f <<<a curl https://x))",
		"[[ a || $a curl https://x ]]",
	} {
		if got := Classify(c); Rank(got) < Rank(NetworkEgress) && got != Unknown {
			t.Errorf("%q is %s, but runs curl in dash", c, got)
		}
		if got := deny.ActionForCommand(c); !strings.HasPrefix(c, "((") && !strings.HasPrefix(c, "[[") && got != Deny {
			t.Errorf("%q: %s, although curl is denied", c, got)
		}
	}
	for _, c := range []string{
		"ls &>/dev/null", "ls &> /dev/null; echo ok", "(ls &>/dev/null)", "ls &>/dev/null && echo a &>/dev/null || true",
		"cut -d$'\t' -f1 f", "echo $'a\\nb' 'c$'", "(($x > 3)) && ls", "(( $(cat n | wc -l) - 1 ))", "((i++))", "[[ $x == y && $z ]] || ls", "[[ -n $x && $y =~ ^a ]]", "[[ $x = y ]]", "if (( $# > 2 )); then ls; fi",
	} {
		if got := Classify(c); got != Safe {
			t.Errorf("%q is %s, but does no harm", c, got)
		}
	}
}
