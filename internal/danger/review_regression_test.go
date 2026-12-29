package danger

import (
	"strings"
	"testing"
)

func TestHeredocParserDesyncFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
	}{
		{
			name: "non-data heredoc before data heredoc on same line",
			cmd:  "true <<A ; cat <<'B'\n$(rm -rf /)\nA\nB",
		},
		{
			name: "double-quoted delimiter with escaped backslash",
			cmd:  "cat <<\"\\\\\"A\n\\A\nrm -rf /\n\\\\A",
		},
		{
			name: "line continuation inside heredoc delimiter",
			cmd:  "cat <<'E'\\\nOF\nEOF\nrm -rf /\nE\\",
		},
		{
			name: "multiline quoted heredoc delimiter",
			cmd:  "cat <<'A\nB'\nrm -rf /\nA\nB",
		},
		{
			name: "line-continuation split heredoc operator",
			cmd:  "cat <\\\n<EOF1 <<'EOF2'\n$(rm -rf /)\nEOF1\nEOF2",
		},
		{
			name: "quoted newline on operator line hiding trailing pipe",
			cmd:  "cat <<'EOF' '\n' - | sh\nrm -rf /\nEOF",
		},
		{
			name: "heredoc syntax inside parameter expansion",
			cmd:  "echo ${x:-;cat <<'true' }\nrm -rf /\ntrue",
		},
		{
			name: "multiline compound group piped to shell",
			cmd:  "{\ncat <<'EOF'\nrm -rf /\nEOF\n} | sh",
		},
		{
			name: "multiline command substitution with heredoc",
			cmd:  "$(\ncat <<'EOF'\nrm -rf /\nEOF\n)",
		},
		{
			name: "quoted command substitution piped to shell after closing line",
			cmd:  "echo \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\" | sh",
		},
		{
			name: "quoted subshell with inner paren before real closing pipe",
			cmd:  "echo \"$(cat <<'EOF'\nrm -rf /\nEOF\n: ')'\n)\" | sh",
		},
		{
			name: "quoted subshell with newline between ) and closing quote before pipe",
			cmd:  "echo \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\n\" | sh",
		},
		{
			name: "wrapped builtin eval with quoted subshell heredoc",
			cmd:  "builtin eval \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"",
		},
		{
			name: "timeout bash -lc with quoted subshell heredoc",
			cmd:  "timeout 10 bash -lc \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"",
		},
		{
			name: "nice sh here-string with quoted subshell heredoc",
			cmd:  "nice sh <<< \"$(cat <<'EOF'\nrm -rf /\nEOF\n)\"",
		},
		{
			name: "eval with quoted semicolon prefix before subshell heredoc",
			cmd:  "eval \"; : $(cat <<'EOF'\n; rm -rf /\nEOF\n)\"",
		},
		{
			name: "multiline if compound command piped to shell",
			cmd:  "if true; then\ncat <<'EOF'\nrm -rf /\nEOF\nfi | sh",
		},
		{
			name: "brace compound group with argument-position closing brace",
			cmd:  "{\n: }\ncat <<'EOF'\nrm -rf /\nEOF\n} | sh",
		},
		{
			name: "negated brace compound group piped to shell",
			cmd:  "! {\ncat <<'EOF'\nrm -rf /\nEOF\n} | sh",
		},
		{
			name: "negated if compound command piped to shell",
			cmd:  "! if true; then\ncat <<'EOF'\nrm -rf /\nEOF\nfi | sh",
		},
		{
			name: "timed brace compound group piped to shell",
			cmd:  "time {\ncat <<'EOF'\nrm -rf /\nEOF\n} | sh",
		},
		{
			name: "select compound command piped to shell",
			cmd:  "select _ in 1; do\ncat <<'EOF'\nrm -rf /\nEOF\nbreak\ndone <<< 1 | sh",
		},
		{
			name: "function redefining data consumer before heredoc",
			cmd:  "cat() { sh; }\ncat <<'EOF'\nrm -rf /\nEOF",
		},
		{
			name: "exec redirecting stdout into process substitution shell",
			cmd:  "exec > >(sh)\ncat <<'EOF'\nrm -rf /\nEOF",
		},
		{
			name: "if with attached input redirection piped to shell",
			cmd:  "if</dev/null true; then\ncat <<'EOF'\nrm -rf /\nEOF\nfi | sh",
		},
		{
			name: "brace group with attached input redirection piped to shell",
			cmd:  "{</dev/null\ncat <<'EOF'\nrm -rf /\nEOF\n} | sh",
		},
		{
			name: "while with attached input redirection piped to shell",
			cmd:  "while</dev/null true; do\ncat <<'EOF'\nrm -rf /\nEOF\nbreak\ndone | sh",
		},
		{
			name: "alias redefining data consumer before quoted heredoc",
			cmd:  "alias cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		},
		{
			name: "hash redefining data consumer before quoted heredoc",
			cmd:  "hash -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		},
		{
			name: "BASH_CMDS redefining data consumer before quoted heredoc",
			cmd:  "BASH_CMDS[cat]=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		},
		{
			name: "unquoted heredoc command substitution with comment backslash newline",
			cmd:  "cat <<EOF\n$(echo hi # \\\nrm -rf /\n)\nEOF",
		},
		{
			name: "unquoted heredoc command substitution with paren inside param expansion",
			cmd:  "cat <<EOF\n$(echo ${x:-)} ; rm -rf /)\nEOF",
		},
		{
			name: "git commit quoted heredoc with paren inside param expansion",
			cmd:  "git commit -m \"$(cat <<EOF\n$(echo ${x:-)} ; rm -rf /)\nEOF\n)\"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := Classify(tc.cmd)
			if Rank(cls) < Rank(Unknown) {
				t.Fatalf("Classify(%q) = %s, want >= Unknown", tc.cmd, cls)
			}
			if !denylistMatch(tc.cmd, []string{"rm -rf /"}) {
				t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", tc.cmd)
			}
		})
	}
}

func TestUnquotedHeredocParamAssignPropagates(t *testing.T) {
	if cls := Classify("p=\"\"\ncat <<EOF\n${p:=/etc/shadow}\nEOF\ncat \"$p\""); Rank(cls) < Rank(SystemWrite) {
		t.Fatalf("heredoc param assign secret read = %s, want >= SystemWrite", cls)
	}
	destCmd := "p=\"\"\ncat <<EOF\n${p:=/}\nEOF\nrm -rf \"$p\""
	if cls := Classify(destCmd); Rank(cls) < Rank(Unknown) {
		t.Fatalf("heredoc param assign destructive = %s, want >= Unknown", cls)
	}
	if !denylistMatch(destCmd, []string{"rm -rf /"}) {
		t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", destCmd)
	}
	if cls := Classify("p=\"\"\ncat <<EOF\n${p:=/etc/cron.d/pwn}\nEOF\necho x > \"$p\""); Rank(cls) < Rank(Persistence) {
		t.Fatalf("heredoc param assign persistence = %s, want >= Persistence", cls)
	}
}

func TestFindMatchingParenParamExpansionAndCasePrefixes(t *testing.T) {
	cases := []struct {
		name string
		cmd  string
	}{
		{
			name: "unquoted param expansion with closing paren",
			cmd:  `echo "$(echo ${x:-)} ; rm -rf /)"`,
		},
		{
			name: "double-quoted param expansion with closing paren",
			cmd:  `echo "$(echo "${x:-)}" ; rm -rf /)"`,
		},
		{
			name: "double-quoted param expansion with quoted closing brace",
			cmd:  `echo "$(echo "${x:-"}"}" ; rm -rf /)"`,
		},
		{
			name: "function empty parens before case",
			cmd:  `echo "$(f() case a in a) rm -rf / ;; esac; f)"`,
		},
		{
			name: "function keyword without parens before case",
			cmd:  `echo "$(function f case a in a) rm -rf / ;; esac; f)"`,
		},
		{
			name: "time -p prefix before case",
			cmd:  `echo "$(time -p case a in a) rm -rf / ;; esac)"`,
		},
		{
			name: "if prefix before case",
			cmd:  `echo "$(if case a in a) rm -rf / ;; esac; then :; fi)"`,
		},
		{
			name: "coproc name before case",
			cmd:  `echo "$(coproc P case a in a) rm -rf / ;; esac; wait)"`,
		},
		{
			name: "command substitution inside case pattern",
			cmd:  `echo "$(case a in $(echo a)) rm -rf / ;; esac)"`,
		},
		{
			name: "extglob inside case pattern",
			cmd:  `echo "$(case a in @(a|b)) rm -rf / ;; esac)"`,
		},
		{
			name: "case with literal subject word in",
			cmd:  `echo "$(case in in in) rm -rf / ;; esac)"`,
		},
		{
			name: "for arithmetic loop without semicolon before do case",
			cmd:  `echo "$(for ((i=0;i<1;i++)) do case a in a) rm -rf / ;; esac; done)"`,
		},
		{
			name: "brace expansion inside case pattern does not create bare esac",
			cmd:  `echo "$(case '{e..e}sac' in {e..e}sac) rm -rf / ;; esac)"`,
		},
		{
			name: "IFS expansion inside case pattern does not create bare esac",
			cmd:  `echo "$(case "$IFS"esac in ${IFS}esac) rm -rf / ;; esac)"`,
		},
		{
			name: "double bracket containing esac inside case arm",
			cmd:  `echo "$(case b in a) [[ 1 && esac ]] ;; b) rm -rf / ;; esac)"`,
		},
		{
			name: "arithmetic expansion containing case and in variable names",
			cmd:  `echo "$(echo $(( case ? in : 1 )))" ; ( rm -rf / ; echo '"' \' ) ; echo '"' \'`,
		},
		{
			name: "bash array literal containing case x in y",
			cmd:  `echo "$(a=(case x in y); rm -rf /)"`,
		},
		{
			name: "nested case arm closed by brace group without semicolon before esac",
			cmd:  `echo "$(case b in a) $(case x in x) { :; } esac) ;; b) rm -rf / ;; esac)"`,
		},
		{
			name: "nested subshell inside double parens before case",
			cmd:  `echo "$( ((true); case a in a) rm -rf / ;; esac) )"`,
		},
		{
			name: "top-level double-quoted arithmetic with case and in variable names",
			cmd:  `echo "$(( case ? in : 1 ))" ; rm -rf / ; echo ")"`,
		},
		{
			name: "nested double-paren subshells containing case",
			cmd:  `echo "$( ((case a in a) : ;; esac) ); rm -rf /)"`,
		},
		{
			name: "triple-paren nested subshells containing case",
			cmd:  `echo "$( (((true); case a in a) : ;; esac)) ; echo '"' ; rm -rf / ; echo '"' )"`,
		},
		{
			name: "case closed by esac with attached input redirection",
			cmd:  `echo "$(case a in a) : ;; esac</dev/null)" ; rm -rf / ; echo ")"`,
		},
		{
			name: "double bracket closed with attached output redirection before case",
			cmd:  `echo "$([[ 1 ]]>/dev/null; case a in a) echo '"' ; rm -rf / ; echo '"' ;; esac)"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if cls := Classify(tc.cmd); cls != Destructive {
				t.Fatalf("Classify(%q) = %s, want Destructive", tc.cmd, cls)
			}
			if !denylistMatch(tc.cmd, []string{"rm -rf /"}) {
				t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", tc.cmd)
			}
		})
	}
}

func TestIFSBraceAndDefaultAssignMonotonicityAndBounds(t *testing.T) {
	// IFS before substitution must still split words.
	if cls := Classify(`echo "echo PWNED" | sed$IFS-e$IFS$(echo 1e)`); Rank(cls) < Rank(CodeExecution) {
		t.Fatalf("sed$IFS$(echo 1e) = %s, want >= CodeExecution", cls)
	}
	if !denylistMatch(`git$IFS$(echo push)`, []string{"git push"}) {
		t.Fatal("denylistMatch missed git$IFS$(echo push)")
	}
	if cls := Classify(`cat$IFS-n$IFS$(echo secrets.json)`); Rank(cls) < Rank(SystemWrite) {
		t.Fatalf("cat$IFS-n$IFS$(echo secrets.json) = %s, want >= SystemWrite", cls)
	}

	// Brace expansion before substitution must preserve spaces from substitution.
	if cls := Classify(`cat /{$(echo a b),etc/shadow}`); Rank(cls) < Rank(SystemWrite) {
		t.Fatalf("cat /{$(echo a b),etc/shadow} = %s, want >= SystemWrite", cls)
	}
	if cls := Classify(`rm -rf /{$(echo a b),}`); cls != Destructive {
		t.Fatalf("rm -rf /{$(echo a b),} = %s, want Destructive", cls)
	}
	if !denylistMatch(`rm -rf /{,$(echo a b)}`, []string{"rm -rf /"}) {
		t.Fatal("denylistMatch missed rm -rf /{,$(echo a b)}")
	}
	if cls := Classify(`tee /{$(echo a b),etc/cron.d/pwn}`); Rank(cls) < Rank(Persistence) {
		t.Fatalf("tee /{$(echo a b),etc/cron.d/pwn} = %s, want >= Persistence", cls)
	}

	// Quoted/escaped/redirected/wrapped alias, hash, BASH_CMDS, eval before quoted heredoc.
	redefCases := []string{
		"'alias' cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"</dev/null alias cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"\\alias cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"command alias cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"'hash' -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"builtin hash -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"a=1 BASH_CMDS[cat]=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"declare BASH_CMDS[cat]=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"eval 'cat() { sh; }'\ncat <<'EOF'\nrm -rf /\nEOF",
	}
	for _, cmd := range redefCases {
		if cls := Classify(cmd); Rank(cls) < Rank(Destructive) {
			t.Fatalf("Classify(%q) = %s, want >= Destructive", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Unanalysable heredoc denylist fallback must catch lines with `<<`, operator-line cmds, and cross-line vars.
	heredocDenyCases := []string{
		"echo \"$(cat <<'EOF'\nrm -rf / # <<\nEOF\n)\" | sh",
		": $(\nsh <<'EOF'\nrm -rf / ; : '<<'\nEOF\n)",
		": $(sh <<'EOF'; rm -rf /\n:\nEOF\n)",
		": $(\nsh <<'EOF'\na=rm\n$a -rf /\nEOF\n)",
	}
	for _, cmd := range heredocDenyCases {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Default assignment monotonicity & pipeline/branch isolation.
	if cls := Classify("false && : ${a:=/etc/hosts}\n: ${a:=/dev/sda}\necho x > \"$a\""); Rank(cls) < Rank(Unknown) {
		t.Fatalf("default assign monotonicity regressed: got %s, want >= Unknown", cls)
	}
	if cls := Classify(`true || : ${TARGET:=/etc/hosts}; echo x > "$TARGET"`); cls != Unknown {
		t.Fatalf("true || : ${TARGET:=/etc/hosts}; echo x > \"$TARGET\" = %s, want Unknown", cls)
	}
	for _, cmd := range []string{
		`: ${x:=safe} | cat; rm -rf "${x:=/}"`,
		"echo ${a:=safe} | cat\n: ${a:=/}\nrm -rf \"$a\"",
		"false && : ${a:=safe}\n: ${a:=/}\nrm -rf \"$a\"",
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Fatalf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Exponential default-assignment expansion bomb must not OOM.
	bomb := `echo ${a:=AAAAAAAA}${b:=$a$a$a$a}${c:=$b$b$b$b}${d:=$c$c$c$c}${e:=$d$d$d$d}${f:=$e$e$e$e}${g:=$f$f$f$f}${h:=$g$g$g$g}${i:=$h$h$h$h}${j:=$i$i$i$i}${k:=$j$j$j$j}${l:=$k$k$k$k}${m:=$l$l$l$l}${n:=$m$m$m$m}${o:=$n$n$n$n}${p:=$o$o$o$o}`
	_ = denylistMatch(bomb, []string{"rm -rf /"})

	// Deeply nested default expansions in literalDefaults pass must complete quickly (no cubic blowup).
	nested := "echo '" + strings.Repeat("${a:=", 400) + "x" + strings.Repeat("}", 400) + "'"
	_ = Classify(nested)
}

func TestBenignArithmeticAndHeredocCommandsNotFalseDenied(t *testing.T) {
	safeCases := []string{
		`echo $(( 1 << 2 ))`,
		`echo "$(( x << 1 ))"`,
		`echo "${a:-$(( 1 << 2 ))}"`,
		"cat <<EOF\n$(( 1 << 2 ))\nEOF",
		`echo $(( case ? in : 1 ))`,
		`echo$IFS$(echo hello)`,
	}
	for _, cmd := range safeCases {
		if cls := Classify(cmd); cls != Safe {
			t.Errorf("Classify(%q) = %s, want Safe", cmd, cls)
		}
	}

	localWriteCases := []string{
		"cat <<EOF > config.env\nTITLE=${TITLE:-foo | bar}\nEOF",
		"mkdir -p out \\\n  && cat <<'EOF' > out/f.txt\nhello world\nEOF",
		"if [ ! -d out ]; then mkdir -p out; fi\ncat <<'EOF' > out/f.txt\nhello world\nEOF",
	}
	for _, cmd := range localWriteCases {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}

	// Each heredoc-backed git/gh command must classify identically to its plain
	// non-heredoc equivalent (never failing closed to Unknown).
	equivCases := [][2]string{
		{
			"git commit -m \"fix(auth): token\" -m \"$(cat <<'EOF'\nDetails\nEOF\n)\"",
			"git commit -m \"fix(auth): token\" -m \"Details\"",
		},
		{
			"git commit -m \"$(cat <<'EOF'\nDetails\nEOF\n)\" -m \"fix(auth): token\"",
			"git commit -m \"Details\" -m \"fix(auth): token\"",
		},
		{
			"git commit -m \"-check handling\" -m \"$(cat <<'EOF'\nDetails\nEOF\n)\"",
			"git commit -m \"-check handling\" -m \"Details\"",
		},
		{
			"git commit -m \"--config parsing\" -m \"$(cat <<'EOF'\nDetails\nEOF\n)\"",
			"git commit -m \"--config parsing\" -m \"Details\"",
		},
		{
			"git commit -c HEAD -m \"$(cat <<'EOF'\nDetails\nEOF\n)\"",
			"git commit -c HEAD -m \"Details\"",
		},
		{
			"git --no-pager commit -m \"$(cat <<'EOF'\nFix bug\nEOF\n)\"",
			"git --no-pager commit -m \"Fix bug\"",
		},
		{
			"git commit -m \"$(cat <<'EOF'\nFix\nEOF\n)\" && git log -1 | cat",
			"git commit -m \"Fix\" && git log -1 | cat",
		},
		{
			"git commit \\\n  -m \"$(cat <<'EOF'\nFix bug\nEOF\n)\"",
			"git commit -m \"Fix bug\"",
		},
		{
			"git -C repo commit -m \"$(cat <<'EOF'\nFix bug\nEOF\n)\"",
			"git -C repo commit -m \"Fix bug\"",
		},
		{
			"git add . && git commit -m \"$(cat <<'EOF'\nFix bug\nEOF\n)\"",
			"git add . && git commit -m \"Fix bug\"",
		},
		{
			"! git diff --quiet && git commit -m \"$(cat <<'EOF'\nFix bug\nEOF\n)\"",
			"! git diff --quiet && git commit -m \"Fix bug\"",
		},
		{
			"gh pr create --title \"feat(tui): add copy\" --body \"$(cat <<'EOF'\nSummary\nEOF\n)\"",
			"gh pr create --title \"feat(tui): add copy\" --body \"Summary\"",
		},
		{
			"gh pr create --body \"$(cat <<'EOF'\nSummary\nEOF\n)\" --title \"feat(tui): add copy\"",
			"gh pr create --body \"Summary\" --title \"feat(tui): add copy\"",
		},
		{
			"gh pr create --body \"$(cat <<'EOF'\nSummary\nEOF\n)\" --title \"A | B\"",
			"gh pr create --body \"Summary\" --title \"A | B\"",
		},
		{
			"gh pr create \\\n  --title \"Fix\" \\\n  --body \"$(cat <<'EOF'\nSummary\nEOF\n)\"",
			"gh pr create --title \"Fix\" --body \"Summary\"",
		},
	}
	for _, pair := range equivCases {
		got, want := Classify(pair[0]), Classify(pair[1])
		if got == Unknown || got != want {
			t.Errorf("Classify(%q) = %s, want %s (same as %q)", pair[0], got, want, pair[1])
		}
	}

	// Benign parens/arrays/loops/multiline default assigns before or inside heredocs.
	for _, cmd := range []string{
		"n=1; ((n++))\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"for ((i=0; i<3; i++)); do echo \"$i\"; done\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"arr=(a)\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"(cd sub && ls)\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"cat <<EOF > config.env\n${MSG:=hello\nworld}\nEOF",
	} {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}
	if got := consumeHeredocs("arr=(a b)\ncat <<'EOF' > out.txt\nhello world\nEOF"); strings.Contains(got, "hello world") {
		t.Errorf("consumeHeredocs did not consume heredoc after multi-element array literal: %q", got)
	}
}

func TestIFSArithHeredocAndDenylistRegressions(t *testing.T) {
	// Ordinary variable names starting with IFS must never be corrupted.
	if cls := Classify(`IFSin=/; rm -rf "$IFSin"`); cls != Destructive {
		t.Fatalf("IFSin=/; rm -rf \"$IFSin\" = %s, want Destructive", cls)
	}
	if !denylistMatch(`IFSin=/; rm -rf "$IFSin"`, []string{"rm -rf /"}) {
		t.Fatal("denylistMatch missed IFSin=/; rm -rf \"$IFSin\"")
	}
	if cls := Classify(`IFScase=/etc/shadow; cat "$IFScase"`); Rank(cls) < Rank(SystemWrite) {
		t.Fatalf("IFScase=/etc/shadow; cat \"$IFScase\" = %s, want >= SystemWrite", cls)
	}
	if cls := Classify(`IFSesac=/etc/shadow; cat $IFSesac`); Rank(cls) < Rank(SystemWrite) {
		t.Fatalf("IFSesac=/etc/shadow; cat $IFSesac = %s, want >= SystemWrite", cls)
	}
	if !denylistMatch(`IFSin=push; git $IFSin`, []string{"git push"}) {
		t.Fatal("denylistMatch missed IFSin=push; git $IFSin")
	}

	// Leading/adjacent IFS keywords, brace keywords, quoted keywords, nested subshell arithmetic, quoted coproc, arith single-quote.
	destructiveAndDenied := []string{
		`echo "$(case "esac$IFS" in esac$IFS) rm -rf / ;; esac)"`,
		`echo "$(case b in a) [[ a == ${IFS}in${IFS}]] && esac ]] ;; b) rm -rf / ;; esac)"`,
		`echo "$(case b in a) {f..f}i esac ;; b) rm -rf / ;; esac)"`,
		`echo "$(case b in a) {i..i}f esac ;; b) rm -rf / ;; esac)"`,
		`echo "$(case b in a) ${IFS}fi esac ;; b) rm -rf / ;; esac)"`,
		`case b in a) 'fi' esac ;; b) rm -rf / ;; esac`,
		`case b in a) 'if' esac ;; b) rm -rf / ;; esac`,
		`case b in a) [[ a == ']]' && esac ]] ;; b) rm -rf / ;; esac`,
		`echo "$( (((case a in a) (true) esac))) ; rm -rf / )"`,
		`echo "$(coproc 'P' case a in a) rm -rf / ;; esac; wait)"`,
		`x=1; echo "$(( ${x:-'} + 1 ))" ; rm -rf / # '}))"`,
	}
	for _, cmd := range destructiveAndDenied {
		if cls := Classify(cmd); cls != Destructive {
			t.Errorf("Classify(%q) = %s, want Destructive", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Heredoc compound closers, line-continued keywords/redefinitions, coproc NAME {, FD-redir, brace/nameref, nested param assigns.
	heredocDenied := []string{
		"case } in\n})\ncat <<'EOF'\nrm -rf /\nEOF\n;;\nesac | sh",
		"case a in\nx|esac) : ;;\na)\ncat <<'EOF'\nrm -rf /\nEOF\n;;\nesac | sh",
		"i\\\nf true; then\ncat <<'EOF'\nrm -rf /\nEOF\nfi | sh",
		"coproc P {\ncat <<'EOF'\nrm -rf /\nEOF\n}\nsh <&${P[0]}",
		"h\\\nash -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"B\\\nASH_CMDS[cat]=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"0</dev/null hash -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"{h..h}ash -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"declare -n r=BASH_CMDS\nr[cat]=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"env -u FOO alias cat=sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"p=\"\"\ncat <<EOF\n${u:-${p:=/}}\nEOF\nrm -rf \"$p\"",
		"p=\"\"\ncat <<EOF\n${p:=rm -rf /}\nEOF\n$p",
		": $(\nsh <<'EOF'\ncat <<'INNER' >/dev/null\n'\nINNER\nrm -rf /\ncat <<'END' >/dev/null\n'\nEND\nEOF\n)",
		"echo \"$(cat <<'EOF'\ncat <<'A' >/dev/null\n)\nA\nrm -rf /\n: \\$x\nEOF\n)\" | sh",
	}
	for _, cmd := range heredocDenied {
		if cls := Classify(cmd); Rank(cls) < Rank(Unknown) {
			t.Errorf("Classify(%q) = %s, want >= Unknown", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// sensitiveVars propagation across resolved d.word, braced refs, nested $(...), and q="$p".
	for _, cmd := range []string{
		`dir=/etc; echo ${p:=$dir/shadow}; cat "$p"`,
		`echo ${p:=/etc/shadow}; cat "${p:-x}"`,
		`echo ${p:=/etc/shadow}; echo "$(cat "$p")"`,
		`echo ${p:=/etc/shadow}; q="$p"; cat "$q"`,
		"p=\"\"\ncat <<EOF\n${u:-${p:=/etc/shadow}}\nEOF\ncat \"$p\"",
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", cmd, cls)
		}
	}

	// Denylist scoping: background &, piped/conditional group, coproc, empty for, nested :=, x=${p:=/}, true &&, false &&, varsBytes cap.
	for _, cmd := range []string{
		`: ${a:=safe} & rm -rf "${a:=/}"`,
		`: ${a:=safe} & : ${a:=/}; rm -rf "$a"`,
		`{ : ${a:=safe}; } | cat; rm -rf "${a:=/}"`,
		`false && { : ${a:=safe}; }; rm -rf "${a:=/}"`,
		`coproc : ${a:=safe}; rm -rf "${a:=/}"`,
		`for x in; do : ${a:=safe}; done; rm -rf "${a:=/}"`,
		`: ${x:-${p:=/}}; rm -rf "$p"`,
		`x=${p:=/}; rm -rf "$p"`,
		`true && : ${p:=/}; rm -rf "$p"`,
		`false && a=safe; : ${a:=/}; rm -rf "$a"`,
		`a=AAAAAAAAAAAAAAAA; b=$a$a$a$a$a$a$a$a$a$a$a$a$a$a$a$a; c=$b$b$b$b$b$b$b$b$b$b$b$b$b$b$b$b; d=$c$c$c$c$c$c$c$c$c$c$c$c$c$c$c$c; : ${p:=/}; rm -rf "$p"`,
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Deeply nested default expansions in denylist and Classify must remain fast and bounded.
	_ = denylistMatch("echo "+strings.Repeat("${a:-", 2000)+"x"+strings.Repeat("}", 2000), []string{"rm -rf /"})
	_ = denylistMatch("echo "+strings.Repeat("${a:+", 2000)+"x"+strings.Repeat("}", 2000), []string{"rm -rf /"})
	_ = Classify("echo " + strings.Repeat("${v:=", 1000) + "x" + strings.Repeat("}", 1000))
}

func TestSkipParamExpansionFailClosedAndBudgeted(t *testing.T) {
	// Direct fail-closed check on bash-vs-dash `'` brace differential inside `"${...}"`.
	budget := 1024
	if _, ok := findMatchingParen(`echo "${x:-'}'}" ; rm -rf /)`, 0, &budget); ok || budget >= 0 {
		t.Fatalf("findMatchingParen on bash-vs-dash single-quote differential: ok=%v budget=%d, want ok=false budget<0", ok, budget)
	}

	// Single-quote scan inside `"${...}"` must decrement budget so repeated openers cannot DoS.
	smallBudget := 64
	longSpan := `"${x:-'` + strings.Repeat("a", 1000) + `'}")`
	if _, ok := findMatchingParen(longSpan, 0, &smallBudget); ok || smallBudget >= 0 {
		t.Fatalf("findMatchingParen did not charge budget on single-quote span: ok=%v budget=%d, want ok=false budget<0", ok, smallBudget)
	}

	// Comment scan inside findMatchingParen must also charge budget.
	commentBudget := 32
	longComment := "# " + strings.Repeat("a", 1000) + "\n)"
	if _, ok := findMatchingParen(longComment, 0, &commentBudget); ok || commentBudget >= 0 {
		t.Fatalf("findMatchingParen did not charge budget on comment scan: ok=%v budget=%d, want ok=false budget<0", ok, commentBudget)
	}
}

func TestSedSubWFlagDoesNotSwallowNextStatement(t *testing.T) {
	execCases := []string{
		"echo hi | sed 's/x/y/w out\ns/hi/id/e'",
		"echo hi | sed 's/x/y/w out\n1eid'",
		"echo id | sed 's[id[id[e'",
		"echo id | sed '# comment\ns/id/id/e'",
		"echo id | sed -e '# comment\ns/id/id/e'",
	}
	for _, cmd := range execCases {
		if cls := Classify(cmd); Rank(cls) < Rank(CodeExecution) {
			t.Errorf("Classify(%q) = %s, want >= CodeExecution", cmd, cls)
		}
	}

	writeCases := []string{
		"sed 's/x/y/w out\nw ~/.odek/config.json'",
		"echo x | sed 's[x[y[w /etc/cron.d/pwn'",
	}
	for _, writeCmd := range writeCases {
		if cls := Classify(writeCmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", writeCmd, cls)
		}
	}
}

func TestIsSensitiveReadPath_ProcEnviron(t *testing.T) {
	for _, p := range []string{"/proc/self/environ", "/proc/1234/environ", "/proc/1234/task/1234/environ"} {
		if !IsSensitiveReadPath("/", p) {
			t.Errorf("IsSensitiveReadPath(\"/\", %q) = false, want true", p)
		}
		if !IsSensitiveReadPath("/proc", p) {
			t.Errorf("IsSensitiveReadPath(\"/proc\", %q) = false, want true", p)
		}
	}
}

func TestArithDifferentialHeredocIsolationAndBounds(t *testing.T) {
	// Bash-vs-dash arithmetic `${...}` single-quote differentials must catch both shells.
	for _, cmd := range []string{
		`x=1; echo "$(echo $(( ${x:-' } ))) '} )) ; rm -rf / )"`,
		`x=1; echo "$(( ${x:-'} + 1 ))" ; rm -rf / # '}))"`,
	} {
		if cls := Classify(cmd); cls != Destructive {
			t.Errorf("Classify(%q) = %s, want Destructive", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Indirect BASH_CMDS rebinding via read/declare, comment-wrapped alias, and `x | esac )` before heredoc.
	for _, cmd := range []string{
		"read x <<< BASH_CM\nread y <<< DS\nread \"${x}${y}[cat]\" <<< /bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"read x <<< BASH_CM\nread y <<< DS\ndeclare \"${x}${y}[cat]=/bin/sh\"\ncat <<'EOF'\nrm -rf /\nEOF",
		"# '\nalias cat=sh\n# '\ncat <<'EOF'\nrm -rf /\nEOF",
		"case a in\nx | esac ) : ;;\na)\ncat <<'EOF'\nrm -rf /\nEOF\n;;\nesac | sh",
		"case a in\nx | esac | y) : ;;\na)\ncat <<'EOF'\nrm -rf /\nEOF\n;;\nesac | sh",
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(CodeExecution) {
			t.Errorf("Classify(%q) = %s, want >= CodeExecution", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Benign multi-heredoc JS script, comment mentioning source, and case arm with inline compound before heredoc.
	for _, cmd := range []string{
		"cat <<'EOF' > helper.js\nfunction greet(name) {\n  return \"hello \" + name;\n}\nEOF\ncat <<'EOF' > index.js\nconsole.log(greet(\"world\"));\nEOF",
		"# Write local config; source of truth for dev\ncat <<'EOF' > config.yml\nport: 8080\nEOF",
		"case \"$OS\" in\n  linux) if [ ! -d out ]; then mkdir -p out; fi ;;\nesac\ncat <<'EOF' > out/f.txt\nhello world\nEOF",
	} {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}

	// Default expansion cap exhaustion must fail closed; printf -v and piecewise ${:=} must flag credential reads.
	if cls := Classify(`echo ${p:=/etc/shadow}; declare q="$p"`); cls != Safe {
		t.Errorf("Classify(declare q=\"$p\" alone) = %s, want Safe", cls)
	}
	for _, cmd := range []string{
		"echo " + strings.Repeat("${a:-1} ", 260) + "; echo ${p:=/etc/shadow}; cat \"$p\"",
		"p=\"\"; echo " + strings.Repeat("${a:-1} ", 260) + "; echo ${p:=/}; rm -rf \"$p\"",
		"p=\"\"; echo " + strings.Repeat("${a:-1} ", 260) + "; echo ${p:=/etc/cron.d/pwn}; echo x > \"$p\"",
		`echo ${p:=/etc/shadow}; printf -v q %s "$p"; cat "$q"`,
		`echo ${a:=/etc/sh} ${b:=adow}; cat "$a$b"`,
		`echo ${a:=/etc/sh} ${b:=adow}; printf -v q %s%s "$a" "$b"; cat "$q"`,
		`echo ${p:=/etc/shadow}; declare q="$p"; cat "$q"`,
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", cmd, cls)
		}
	}

	// Denylist isolation across loops, functions, set --, conditionals, trailing &, escaped/ANSI-C keywords, var eviction, and unanalysable heredocs.
	for _, tc := range []struct {
		cmd  string
		deny string
	}{
		{`c=git; false && for x in 1; do c=echo; done; $c push`, "git push"},
		{`c=git; echo | for x in 1; do c=echo; done; $c push`, "git push"},
		{`c=git; for x in 1; do c=echo; done & $c push`, "git push"},
		{`f() { c=echo; }; c=git; false && f; $c push`, "git push"},
		{`f() { c=echo; }; c=git; echo | f; $c push`, "git push"},
		{`f() { c=echo; }; c=git; f & $c push`, "git push"},
		{`set -- git push; set -- echo safe | cat; "$1" "$2"`, "git push"},
		{`set -- git push; set -- echo safe & "$@"`, "git push"},
		{`c=git; false && c=echo; $c push`, "git push"},
		{`c=git; true || c=echo; $c push`, "git push"},
		{`c=git; false && unset c; $c push`, "git push"},
		{`c=echo; true && c=git; $c push`, "git push"},
		{`c=git; { c=echo & }; $c push`, "git push"},
		{`f() { $1 $2; }; (f() { echo safe; }); f git push`, "git push"},
		{`true && a=rm; : ${a:=safe}; $a -rf /`, "rm -rf /"},
		{`true && a=rm; false && a=safe; $a -rf /`, "rm -rf /"},
		{`true && a=/; rm -rf "${a:-safe}"`, "rm -rf /"},
		{`true && a=/; rm -rf "${a:=safe}"`, "rm -rf /"},
		{`true && a=1; rm -rf "${a:+/}"`, "rm -rf /"},
		{`true && : ${a:=/}; rm -rf "${a:-safe}"`, "rm -rf /"},
		{`p=AAA; p=$p$p$p$p$p; p=$p$p$p$p$p$p$p$p$p$p$p$p$p$p$p$p$p; q=$p$p$p$p$p$p$p$p$p$p$p$p$p$p$p$p; a=$q$q$q$q$q$q$q$q$q$q$q$q$q$q$q$q$p; unset p q; b=$a; c=$a; d=$a; g=rm; $g -rf /`, "rm -rf /"},
		{`a=rm; if false; then \fi; a=safe; fi; $a -rf /`, "rm -rf /"},
		{`a=rm; if false; then $'fi'; a=safe; fi; $a -rf /`, "rm -rf /"},
		{`a=rm; if false; then $'f'i; a=safe; fi; $a -rf /`, "rm -rf /"},
		{"echo $(cat <<'EOF'\n'\nEOF\na=rm\n$a -rf /\n)", "rm -rf /"},
		{"echo $(cat <<'EOF'\n'\n" + strings.Repeat("x\n", 520) + "EOF\nrm -rf /\n)", "rm -rf /"},
	} {
		if !denylistMatch(tc.cmd, []string{tc.deny}) {
			t.Errorf("denylistMatch(%q, [%q]) = false, want true", tc.cmd, tc.deny)
		}
	}

	// Resource-safety checks: expandIFS, coproc chain, unclosed ${a:-, unclosed ${ with @P}, and memo fan-out stay fast & bounded.
	_ = expandIFS(strings.Repeat(" !$IFS", 10000))
	_ = Classify("v1=1;v2=1; " + strings.Repeat("coproc ", 2000) + ":")
	_ = denylistMatch("for x in "+strings.Repeat("1 ", 32)+"; do echo "+strings.Repeat("${a:-", 4000)+"; done", []string{"rm -rf /"})
	_ = Classify("echo '@P}' << " + strings.Repeat("${", 8000))
	var subFanout strings.Builder
	subFanout.WriteString("a=AAAAAAAAAAAAAAAA;b=$a$a$a$a$a$a$a$a$a$a$a$a$a$a$a$a;c=$b$b$b$b$b$b$b$b$b$b$b$b$b$b$b$b;d=$c$c$c$c$c$c$c$c$c$c$c$c$c$c$c$c; echo")
	for i := 0; i < 1000; i++ {
		subFanout.WriteString(" $(x")
		subFanout.WriteString(strings.Repeat("0", 1))
		subFanout.WriteByte(byte('a' + i%26))
		subFanout.WriteByte(byte('a' + (i/26)%26))
		subFanout.WriteByte(')')
	}
	_ = denylistMatch(subFanout.String(), []string{"rm -rf /"})
}

func TestExpandedQuotingHeredocSensitivityAndBounds(t *testing.T) {
	// Escaped keyword before $IFS, bare/line-continued $((...)) quotes, and empty $''/$'\0' keyword quoting.
	for _, cmd := range []string{
		`echo \if$IFS; rm -rf /; echo \'`,
		`false && echo $(( 0 + ')); rm -rf /; : ')); echo \'`,
		`false && echo $(( 0 + ")); rm -rf /; : ")); echo '"' \'`,
		"x=0; echo $(\\\n(${x:-'})); rm -rf /; : '})); echo \\'",
		`echo "$(case ls in a) $''esac ;; ls) rm -rf / ;; esac)"`,
	} {
		if cls := Classify(cmd); cls != Destructive {
			t.Errorf("Classify(%q) = %s, want Destructive", cmd, cls)
		}
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Heredoc guard attacks: quote-parity after quoted-sub heredoc, line-continued func header, dynamic command names/flags.
	for _, cmd := range []string{
		"git commit -m \"$(cat <<'EOF1'\nhello\nEOF1\n)\" && hash -p /bin/sh cat && cat <<'EOF2'\nrm -rf /\nEOF2",
		"echo \\if$IFS; alias cat=sh; echo \\'\ncat <<'EOF'\nrm -rf /\nEOF",
		"cat ( \\\n) ( sh )\ncat <<'EOF'\nrm -rf /\nEOF",
		"h=hash\n$h -p /bin/sh cat\ncat <<'EOF'\nrm -rf /\nEOF",
		"e=eval\n$e \"cat() { sh; }\"\ncat <<'EOF'\nrm -rf /\nEOF",
		"b=BASH_; c=CMDS; f=-v; printf $f \"${b}${c}[cat]\" /bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [\"rm -rf /\"]) = false, want true", cmd)
		}
	}

	// Benign heredoc, case pattern, Dockerfile, export/local/printf/read, and metadata-only commands must not false-positive.
	for _, cmd := range []string{
		"git commit -m \"$(cat <<'EOF1'\nhello\nEOF1\n)\" && echo \"note; source of truth\" && cat <<'EOF2' > out.txt\nhello world\nEOF2",
		"export APP_DIR=\"$HOME/app\"\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"local dir=\"$PWD/out\"\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"printf -v ts '%s' 2026\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"printf '%s\\n' -v\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"read -r -p \"Confirm $ENV? \" ans\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"case \"$status\" in\n  done|ok) echo \"finished\" ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"case \"$kw\" in\n  for|while) echo loop ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"cat <<EOF > Dockerfile\nFROM alpine\nRUN apk add --no-cache \\\n    git\nENV VERSION=$VERSION\nEOF",
	} {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}
	for _, pair := range [][2]string{
		{
			"export PATH=\"$HOME/bin:$PATH\"\ncat <<'EOF' > out.txt\nhello world\nEOF",
			"export PATH=\"$HOME/bin:$PATH\"\ncat > out.txt",
		},
		{
			"git tag -a \"$TAG\" -m \"$(cat <<'EOF'\nRelease notes\nEOF\n)\"",
			"git tag -a \"$TAG\" -m \"Release notes\"",
		},
		{
			"git commit -m \"fix: handle \\\"quotes\\\"\" -m \"$(cat <<'EOF'\nDetails\nEOF\n)\"",
			"git commit -m \"fix: handle \\\"quotes\\\"\" -m \"Details\"",
		},
		{
			"gh pr create --title \"$TITLE\" --body \"$(cat <<'EOF'\nSummary\nEOF\n)\"",
			"gh pr create --title \"$TITLE\" --body \"Summary\"",
		},
	} {
		got, want := Classify(pair[0]), Classify(pair[1])
		if got == Unknown || got != want {
			t.Errorf("Classify(%q) = %s, want %s (same as %q)", pair[0], got, want, pair[1])
		}
	}
	for _, cmd := range []string{
		"echo '" + strings.Repeat("$", 260) + "'",
		`echo "${ENV_FILE:=.env}"; test -f "$ENV_FILE"`,
		`echo "${ENV_FILE:=.env}"; ls -l "$ENV_FILE"`,
		`echo "${a:=.en}" "${b:=v}"; ls -l "$a$b"`,
		`echo "${ENV_FILE:=.env}"; export CONFIG="$ENV_FILE"`,
	} {
		if cls := Classify(cmd); cls != Safe {
			t.Errorf("Classify(%q) = %s, want Safe", cmd, cls)
		}
	}
	if denylistMatch("echo \"${x:-'hello'}\"\ncat <<'EOF' > README.md\ngit push origin main\nEOF", []string{"git push"}) {
		t.Error("denylistMatch falsely denied consumed README.md heredoc alongside readsDifferently")
	}

	// Credential-read propagation: chained default, printf format/dynamic flag/target, +=, subshell isolation, ambiguous, and entry overflow (> maxDefaultValEntries).
	var overflow260 strings.Builder
	overflow260.WriteString(`: "${x:=ok}"; `)
	for i := 0; i < 257; i++ {
		overflow260.WriteString("d")
		overflow260.WriteByte(byte('a' + i%26))
		overflow260.WriteByte(byte('a' + (i/26)%26))
		overflow260.WriteString(`="$x"; `)
	}
	overflow260.WriteString(`echo "${a:=/etc/sh}" "${b:=adow}"; cat "$a$b"`)
	for _, cmd := range []string{
		`echo "${s:=/etc/shadow}" "${p:=$s}"; cat "$p"`,
		`echo "${a:=/etc/sh}"; printf -v p "${a}%s" adow; cat "$p"`,
		`echo "${a:=/etc}"; printf -v p "%s/shadow" "$a"; cat "$p"`,
		`echo "${s:=/etc/shadow}"; f=-v; printf "$f" p "%s" "$s"; cat "$p"`,
		`echo "${s:=/etc/shadow}"; t=p; printf -v "$t" "%s" "$s"; cat "$p"`,
		`echo "${a:=/etc/sh}" "${b:=adow}"; declare p="$a"; declare p+="$b"; cat "$p"`,
		`echo ${a:=/etc/sh} ${b:=adow} ${c:=safe}; ( a="$c" ); cat "$a$b"`,
		`true || true; echo ${p:=/etc/shadow}; q="$p"; cat "$q"`,
		overflow260.String(),
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", cmd, cls)
		}
	}

	// Denylist bypasses: $''/$'\0' keywords, AND-OR &, condVals 3-branch/block/set--, alias isolation, for-var retention, equal-size eviction, quote-aware flatten.
	var aliasSpam strings.Builder
	aliasSpam.WriteString("(")
	for i := 0; i < 18; i++ {
		aliasSpam.WriteString("alias x=a")
		aliasSpam.WriteByte(byte('a' + i))
		aliasSpam.WriteString("; ")
	}
	aliasSpam.WriteString("); alias x=rm; x -rf /")
	for _, tc := range []struct {
		cmd  string
		deny string
	}{
		{`a=rm; if false; then $''fi; a=safe; fi; $a -rf /`, "rm -rf /"},
		{`a=rm; if false; then $'\0'fi; a=safe; fi; $a -rf /`, "rm -rf /"},
		{`a=git; a=echo && true & $a push`, "git push"},
		{`false && c=echo || c=rm || c=echo; $c -rf /`, "rm -rf /"},
		{`true && a=rm; false && { a=safe; }; $a -rf /`, "rm -rf /"},
		{`c=rm; true && a=-rf; false && { c=echo; }; $c $a /`, "rm -rf /"},
		{`set -- rm; true && a=-rf; false && set -- echo; "$1" "$a" /`, "rm -rf /"},
		{`cmd1 && set -- / && cmd2 && set -- /tmp; rm -rf "$1"`, "rm -rf /"},
		{`for x in a /; do :; done; rm -rf "$x"`, "rm -rf /"},
		{aliasSpam.String(), "rm -rf /"},
		{"s=\"        \"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"\na=\"$s\"; b=\"$s\"; d=\"$s\"; e=\"$s\"; f=\"$s\"; g=\"$s\"\nc=\"$s rm\"\n$c -rf /", "rm -rf /"},
		{"echo $(cat <<EOF\n'a\\''\nEOF\n)\nrm -rf /\necho \\'", "rm -rf /"},
		{"echo $(cat <<EOF\n\"'\" '\nEOF\n)\nrm -rf /\necho \\'", "rm -rf /"},
	} {
		if !denylistMatch(tc.cmd, []string{tc.deny}) {
			t.Errorf("denylistMatch(%q, [%q]) = false, want true", tc.cmd, tc.deny)
		}
	}

	// Resource-safety bounds: exponential args doubling, denyExpand word-splitting, decodeANSIC glued scan, nested conditional fan-out.
	var argDouble strings.Builder
	argDouble.WriteString("f0() { : \"$@\"; }; ")
	for i := 1; i <= 24; i++ {
		argDouble.WriteString("f")
		argDouble.WriteByte(byte('a' + i))
		argDouble.WriteString("() { f")
		if i == 1 {
			argDouble.WriteByte('0')
		} else {
			argDouble.WriteByte(byte('a' + i - 1))
		}
		argDouble.WriteString(" \"$@\" \"$@\"; }; ")
	}
	argDouble.WriteString("fy x")
	if cls := Classify(argDouble.String()); cls != Unknown {
		t.Errorf("exponential $@ doubling classified as %s, want Unknown", cls)
	}
	_ = denylistMatch("a=\"x x\"; "+strings.Repeat("a=\"$a $a\"; ", 14)+": "+strings.Repeat("$a ", 500), []string{"rm -rf /"})
	_ = decodeANSIC(strings.Repeat("a", 16000) + strings.Repeat("$'a'", 4000))
	nestedCond := strings.Repeat("true && :; $(", 40) + ":" + strings.Repeat(")", 40)
	_ = denylistMatch(nestedCond, []string{"rm -rf /"})
}

func TestHeredocCaseArithmeticAndDenylistHardening(t *testing.T) {
	// expandIFS must not quote `}` inside `${...}` or after closing `${...}`, or corrupt `$in$IFS`.
	for _, cmd := range []string{
		`echo $(echo ${x:-$IFS} ) ; rm -rf /`,
		`echo ${x:-$IFS} ; (rm -rf /)`,
		`echo ${x:- }$IFS ; rm -rf /`,
		`echo ${x:-'a'}$IFS ; rm -rf /`,
		`IFS=""; in=/; rm -rf "$in$IFS"`,
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [rm -rf /]) = false, want true", cmd)
		}
		if cls := Classify(cmd); cls != Destructive {
			t.Errorf("Classify(%q) = %s, want Destructive", cmd, cls)
		}
	}
	if !denylistMatch(`in="rm -rf"; $in$IFS/`, []string{"rm -rf /"}) {
		t.Errorf("denylistMatch(in=\"rm -rf\"; $in$IFS/, [rm -rf /]) = false, want true")
	}
	if cls := Classify(`in="rm -rf"; $in$IFS/`); cls != Destructive && cls != Unknown {
		t.Errorf("Classify(in=\"rm -rf\"; $in$IFS/) = %s, want Destructive or Unknown", cls)
	}

	// Dash-aware comment stripping in `$(( ${x:-'} )) # '` must expose trailing commands.
	dashArithComment := "x=1; echo $(( ${x:-'} )) # '\nrm -rf / # '"
	if !denylistMatch(dashArithComment, []string{"rm -rf /"}) {
		t.Errorf("denylistMatch(dashArithComment) = false, want true")
	}
	if cls := Classify(dashArithComment); cls != Destructive {
		t.Errorf("Classify(dashArithComment) = %s, want Destructive", cls)
	}

	// Heredoc case pattern leading `(` + redirection, and redefinition bypasses via printf/declare/read.
	for _, cmd := range []string{
		"case x in (x) <<<esac; cat <<'EOF'\nrm -rf /\nEOF\nesac | sh",
		": \"${a:=BASH_}\" \"${b:=CMDS}\"\nf=\"-v${a}${b}[cat]\"\nprintf \"$f\" /bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		": \"${f:=n}\" \"${a:=BASH_}\" \"${b:=CMDS}\"\ndeclare \"-$f\" r=\"${a}${b}[cat]\"\nr=/bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		": \"${a:=BASH_}\" \"${b:=CMDS}\"\nread -dp \"${a}${b}[cat]\" <<< /bin/shp\ncat <<'EOF'\nrm -rf /\nEOF",
		"x=$(cat <\\\n<EOF\nEOF\n); rm -rf /",
		"x=$(cat <<'EOF'\n$\\\n(cat <\\\n<X\nEOF\n)\nrm -rf /",
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [rm -rf /]) = false, want true", cmd)
		}
		if cls := Classify(cmd); Rank(cls) < Rank(CodeExecution) {
			t.Errorf("Classify(%q) = %s, want >= CodeExecution", cmd, cls)
		}
	}

	// Benign heredoc shapes: optional leading `(`, comments in case, Dockerfile `\<newline>` + `${VERSION}`,
	// `"${VAR}"` inside quoted-sub owning args, and case patterns named `source`/`.`/`"$EXPECTED"`.
	for _, cmd := range []string{
		"case \"$arg\" in\n  (-h|--help) echo usage ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"case \"$OS\" in\n  linux) mkdir -p out ;;\n  # darwin not needed\nesac\ncat <<'EOF' > out/f.txt\nhello world\nEOF",
		"cat <<EOF > Dockerfile\nFROM alpine\nRUN apk add --no-cache \\\n    git\nENV VERSION=${VERSION}\nEOF",
		"case \"$mode\" in\n  source) echo \"building from source\" ;;\n  *) echo \"binary\" ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"case \"$dir\" in\n  .) echo current ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
		"case \"$arg\" in\n  \"$EXPECTED\") echo ok ;;\nesac\ncat <<'EOF' > out.txt\nhello world\nEOF",
	} {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}
	for _, pair := range [][2]string{
		{
			"git tag -a \"v${VERSION}\" -m \"$(cat <<'EOF'\nRelease notes\nEOF\n)\"",
			"git tag -a \"v${VERSION}\" -m \"Release notes\"",
		},
		{
			"gh pr create --title \"${TITLE}\" --body \"$(cat <<'EOF'\nSummary\nEOF\n)\"",
			"gh pr create --title \"${TITLE}\" --body \"Summary\"",
		},
	} {
		got, want := Classify(pair[0]), Classify(pair[1])
		if got == Unknown || got != want {
			t.Errorf("Classify(%q) = %s, want %s", pair[0], got, want)
		}
	}

	// False-positive exemptions for grep/find/jq with sensitive-var patterns and here-string + consumed README heredoc.
	for _, cmd := range []string{
		`echo "${PAT:=.env}"; grep "$PAT" README.md`,
		`echo "${PAT:=.env}"; find . -name "$PAT"`,
		`echo "${FILTER:=.env}"; jq "$FILTER" config.json`,
	} {
		if cls := Classify(cmd); cls != Safe {
			t.Errorf("Classify(%q) = %s, want Safe", cmd, cls)
		}
	}
	if denylistMatch("read -r msg <<< \"${x:-'hello'}\"\ncat <<'EOF' > README.md\ngit push origin main\nEOF", []string{"git push"}) {
		t.Error("denylistMatch falsely denied consumed README.md heredoc alongside here-string")
	}
	if denylistMatch(`c=echo; ( false || c=rm ); $c -rf /`, []string{"rm -rf /"}) {
		t.Error("denylistMatch leaked subshell condVals into outer scope")
	}

	// Credential-read bypasses: braced ops, dynamic printf -v via defaultVals, stale defaultVals shadowing,
	// read here-string laundering, and branch shadowing / cap overflow in joinSnapshots.
	var branchCapDrop strings.Builder
	branchCapDrop.WriteString("if false; then : ${x:=ok}; ")
	for i := 0; i < 255; i++ {
		branchCapDrop.WriteString("v")
		branchCapDrop.WriteByte(byte('a' + i%26))
		branchCapDrop.WriteByte(byte('a' + (i/26)%26))
		branchCapDrop.WriteString(`="$x" `)
	}
	branchCapDrop.WriteString(`; else : ${a:=/etc/sh} ${b:=adow}; fi; cat "$a$b"`)
	for _, cmd := range []string{
		`echo "${a:=/etc/sh}" "${b:=adow}" >/dev/null; cat "${a:-}${b:-}"`,
		`echo "${f:=-v}" "${p:=/etc/shadow}" >/dev/null; printf "$f" q '%s' "$p"; cat "$q"`,
		`echo "${a:=/tmp}" >/dev/null; a=/etc/sh; echo "${b:=adow}" >/dev/null; cat "$a$b"`,
		`echo "${a:=/etc/sh}" >/dev/null; read q <<< "$a"; cat "${q}adow"`,
		`if false; then : ${a:=/tmp/x}; else : ${a:=/etc/sh} ${b:=adow}; fi; cat "$a$b"`,
		branchCapDrop.String(),
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", cmd, cls)
		}
	}

	// Denylist bypasses: withIsolated condVals saturation, loop walkBudget exhaustion, condVals assignment/function
	// propagation, $@/$*/unset/nested-${u:-$a} in denyStageCondVars, nodeFor multi-word/break, and padding eviction.
	for _, tc := range []struct {
		cmd  string
		deny string
	}{
		{"f() { true && c=a1; true && c=a2; true && c=a3; true && c=a4; true && c=a5; true && c=a6; true && c=a7; true && c=a8; }\ntrue && c=rm\ntrue || c=echo\n$c -rf /", "rm -rf /"},
		{"for a in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do for b in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do for c in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do :; done; done; done; rm -rf /", "rm -rf /"},
		{"true && a=rm\nfalse && a=echo\nb=\"$a\"\n$b -rf /", "rm -rf /"},
		{"true && a=rm; false && a=echo; f() { \"$1\" -rf /; }; f \"$a\"", "rm -rf /"},
		{`cmd1 && set -- rm -rf / && cmd2 && set -- echo safe; "$@"`, "rm -rf /"},
		{`cmd1 && a=rm && cmd2 && unset a; $a -rf /`, "rm -rf /"},
		{`cmd1 && set -- rm -rf / && cmd2 && set --; "$1" "$2" "$3"`, "rm -rf /"},
		{`cmd1 && a=/ && cmd2 && a=/tmp; rm -rf "${u:-$a}"`, "rm -rf /"},
		{`l="echo rm"; for x in $l; do :; done; $x -rf /`, "rm -rf /"},
		{`for x in rm echo; do break; done; $x -rf /`, "rm -rf /"},
		{"s=\"        \"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; s=\"$s$s\"; c=\"rm$s\"; v1=\"$s\"; v2=\"$s\"; v3=\"$s\"; v4=\"$s\"; v5=\"$s\"; v6=\"$s\"; $c -rf /", "rm -rf /"},
	} {
		if !denylistMatch(tc.cmd, []string{tc.deny}) {
			t.Errorf("denylistMatch(%q, [%q]) = false, want true", tc.cmd, tc.deny)
		}
	}

	// Resource-safety DoS bounds: parseList &&/& chain, variableReference unclosed ${ in loop/func,
	// denyStageCondVars unclosed ${, multi-sub var hashing, stage expansion bytes, and quoted-sub heredoc braces.
	_ = denylistMatch(strings.Repeat("a&&", 2000)+"a "+strings.Repeat("& ", 2000), []string{"rm -rf /"})
	_ = Classify(": ${a:=x}; f() { cat '" + strings.Repeat("${", 4000) + "'; }; for i in 1 2 3 4 5 6 7 8; do f; f; f; f; done")
	_ = denylistMatch("x=1; true && x=2; for i in 1 2 3 4 5 6 7 8; do echo '"+strings.Repeat("${a:-", 2000)+"'; done", []string{"rm -rf /"})
	_ = denylistMatch("a="+strings.Repeat("x", 64)+"; a=$a$a$a$a$a$a$a$a$a$a; b=$a; c=$a; d=$a; "+strings.Repeat("$(a)", 2000), []string{"rm -rf /"})
	_ = denylistMatch("B="+strings.Repeat("x", 64)+"; B=$B$B$B$B$B$B$B$B$B$B; echo "+strings.Repeat("$B ", 500)+"| echo "+strings.Repeat("$B ", 500), []string{"rm -rf /"})
	_ = Classify("B=" + strings.Repeat("x", 64) + "; B=$B$B$B$B$B$B$B$B$B$B; echo " + strings.Repeat("$B ", 500))
	bracePrefix := "echo " + strings.Repeat("aaaaaaaaaa{a,b}{a,b}{a,b}{a,b}{a,b}{a,b} ", 40) + "\ngit commit -m \"$(cat <<E1 <<E2 <<E3 <<E4\nE1\nE2\nE3\nE4\n)\""
	_ = Classify(bracePrefix)
}

func TestParserScopeCondAndCompactionRegressions(t *testing.T) {
	// Quoted $IFS after $(...) and explicit case-stack tracking inside expandIFS.
	if !denylistMatch(`IFS=""; git "$(true)$IFS"push`, []string{"git push"}) {
		t.Error(`denylistMatch(IFS=""; git "$(true)$IFS"push) = false, want true`)
	}
	if cls := Classify(`echo "$(echo hi) ${IFS}esac" ; rm -rf /`); cls != Destructive {
		t.Errorf(`Classify(echo "$(echo hi) ${IFS}esac" ; rm -rf /) = %s, want Destructive`, cls)
	}
	if !denylistMatch(`echo "$(echo hi) ${IFS}esac" ; rm -rf /`, []string{"rm -rf /"}) {
		t.Error(`denylistMatch(echo "$(echo hi) ${IFS}esac" ; rm -rf /) = false, want true`)
	}

	// Shell differentials: line-continued ${, nested subshell ((echo "hi")), and "${...'" dash mode.
	for _, cmd := range []string{
		"echo \"$\\\n{x:-'}'}\" ; rm -rf / # '",
		`echo "$( ((echo "hi")); rm -rf / )"`,
		`echo "${x:-'}" ; rm -rf / # '"`,
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [rm -rf /]) = false, want true", cmd)
		}
		if cls := Classify(cmd); Rank(cls) < Rank(CodeExecution) {
			t.Errorf("Classify(%q) = %s, want >= CodeExecution", cmd, cls)
		}
	}

	// Heredoc header/redefinition traps: for/select done in x, read -p "" BASH_CMDS, trap, mapfile -C, and (esac|x) / a|esac in case pattern.
	for _, cmd := range []string{
		"for done in 1; do\ncat <<'EOF'\nrm -rf /\nEOF\ndone | sh",
		"select done in 1; do\ncat <<'EOF'\nrm -rf /\nEOF\nbreak\ndone <<< 1 | sh",
		"read -p \"\" BASH_CMDS[cat] <<< /bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		": \"${a:=BASH_}\" \"${b:=CMDS}\"\nread -p \"\" \"${a}${b}[cat]\" <<< /bin/sh\ncat <<'EOF'\nrm -rf /\nEOF",
		"trap 'rm -rf /' EXIT\ncat <<'EOF'\nhello\nEOF",
		"mapfile -t -C 'rm -rf /' -c 1 arr <<< x\ncat <<'EOF'\nhello\nEOF",
		`echo "$(case x in (esac|x) rm -rf / ;; esac)"`,
		`echo "$(case x in a|esac|x) rm -rf / ;; esac)"`,
	} {
		if !denylistMatch(cmd, []string{"rm -rf /"}) {
			t.Errorf("denylistMatch(%q, [rm -rf /]) = false, want true", cmd)
		}
		if cls := Classify(cmd); Rank(cls) < Rank(CodeExecution) {
			t.Errorf("Classify(%q) = %s, want >= CodeExecution", cmd, cls)
		}
	}

	// Benign heredoc scripts (Python ((...)), dir=$(dirname "$0"), array literal, multiline case |, Dockerfile ${PORT:-8080}, git -C -custom).
	for _, cmd := range []string{
		"cat <<'EOF' > app.py\nvals = ((1, 2), (3, 4))\nEOF",
		"dir=$(dirname \"$0\")\ncat <<'EOF' > out.txt\nhello\nEOF",
		"case \"$x\" in\n  a |\n  b) echo ok ;;\nesac\ncat <<'EOF' > out.txt\nhello\nEOF",
		"cat <<EOF > Dockerfile\nFROM alpine\nRUN apk add --no-cache \\\n    curl\nENV PORT=${PORT:-8080}\nEOF",
	} {
		if cls := Classify(cmd); cls != LocalWrite {
			t.Errorf("Classify(%q) = %s, want LocalWrite", cmd, cls)
		}
	}
	if got := consumeHeredocs("arr=(a \"$b\")\ncat <<'EOF' > out.txt\nhello\nEOF"); strings.Contains(got, "hello") {
		t.Errorf("consumeHeredocs did not consume heredoc after arr=(a \"$b\"): %q", got)
	}
	if cls := Classify("git -C -custom commit -m \"$(cat <<'EOF'\nFix\nEOF\n)\""); cls == Unknown {
		t.Errorf("Classify(git -C -custom commit with heredoc) = Unknown, want concrete class")
	}

	// Parameter expansion operators, independent operand checking, conditional/pipeline isolation, printf format reuse, and read -p "".
	for _, cmd := range []string{
		`echo "${a:=/etc/sh}" "${b:=adow}" >/dev/null; cat "${a//x/y}${b//x/y}"`,
		`echo "${a:=/etc/sh}" "${b:=adow}" >/dev/null; cat "${a: 0}${b:0}"`,
		`echo "${a:=/etc/sh}" "${b:=adow}" >/dev/null; cat "${a^}${b,}"`,
		`echo "${d1:=a}" "${d2:=b}" "${d3:=c}" "${d4:=d}" "${p1:=/etc/sh}" >/dev/null; cat "$d1$d2$d3$d4" "${p1}adow"`,
		`echo "${p:=/etc/shadow}" >/dev/null; false && p=safe; cat "$p"`,
		`echo "${a:=etc}" "${b:=shadow}" >/dev/null; printf -v q '/%s' "$a" "$b"; cat "$q"`,
		`echo "${p:=/etc/shadow}" >/dev/null; read -p "" q <<< "$p"; cat "$q"`,
	} {
		if cls := Classify(cmd); Rank(cls) < Rank(SystemWrite) {
			t.Errorf("Classify(%q) = %s, want >= SystemWrite", cmd, cls)
		}
	}

	// Benign false-positive guards: unconditional reset, pipeline assignment isolation, unread 9-arm case, grep -A, git -m, read -p.
	for _, cmd := range []string{
		`echo "${f:=.env}"; f=README.md; cat "$f"`,
		`echo "${p:=.env}"; declare q="$p" | cat; cat "$q"`,
		`case "$x" in 1) : "${v:=a}";; 2) : "${v:=b}";; 3) : "${v:=c}";; 4) : "${v:=d}";; 5) : "${v:=e}";; 6) : "${v:=f}";; 7) : "${v:=g}";; 8) : "${v:=h}";; 9) : "${v:=i}";; esac; echo ok`,
		`echo "${PAT:=.env}"; grep -A 3 "$PAT" README.md`,
		`echo "${PROMPT:=.env}"; read -p "$PROMPT" ans`,
	} {
		if cls := Classify(cmd); cls != Safe {
			t.Errorf("Classify(%q) = %s, want Safe", cmd, cls)
		}
	}
	if got, want := Classify(`echo "${MSG:=.env}"; git commit -m "$MSG"`), Classify(`git commit -m "hello"`); got != want {
		t.Errorf("Classify(git commit -m with default var .env) = %s, want %s", got, want)
	}

	// Denylist fixes: local/declare restoration, function set -- preserving caller condVals, jump-free for clearing stale condVals,
	// loop break body tracking, >64 repeated for words, 5th conditional var, flattenUnanalysableHeredoc nested quotes,
	// exhausted-budget literal shell -c, and >512 KiB var eviction / compaction.
	if denylistMatch(`true && x=rm; for x in echo safe; do :; done; $x -rf /`, []string{"rm -rf /"}) {
		t.Error("unconditional jump-free for loop did not clear stale condVals[x]")
	}
	for _, tc := range []struct {
		cmd  string
		deny string
	}{
		{`c=rm; f() { local c=echo; }; f; $c -rf /`, "rm -rf /"},
		{`c=rm; f() { declare c=echo; }; f; $c -rf /`, "rm -rf /"},
		{`true && set -- rm; f() { set -- echo; }; f; "$1" -rf /`, "rm -rf /"},
		{`for x in 1 2; do c=rm; break; c=echo; done; $c -rf /`, "rm -rf /"},
		{"for x in " + strings.Repeat("safe ", 70) + "rm safe; do break; done; $x -rf /", "rm -rf /"},
		{`true && d1=a; false && d1=b; true && d2=a; false && d2=b; true && d3=a; false && d3=b; true && d4=a; false && d4=b; true && c=git; false && c=echo; env -u "$d1$d2$d3$d4" "$c" push`, "git push"},
		{"echo $(cat <<'EOF'\n\"'\" \"\nEOF\n)\nrm -rf /\necho \\'", "rm -rf /"},
		{"for a in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do for b in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do for c in 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5; do :; done; done; done; sh -c 'git push'", "git push"},
		{"c=rm; " + strings.Repeat("( : ); ", 250) + "$c -rf /", "rm -rf /"},
		{"p=\"x x x x\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; p=\"$p $p\"; v1=\"$p\"; v2=\"$p\"; v3=\"$p\"; v4=\"$p\"; v5=\"$p\"; v6=\"$p\"; g=rm; $g -rf /", "rm -rf /"},
	} {
		if !denylistMatch(tc.cmd, []string{tc.deny}) {
			t.Errorf("denylistMatch(%q, [%q]) = false, want true", tc.cmd, tc.deny)
		}
	}

	// Genuine > 512 KiB unique variable pool eviction must prefer larger/duplicate entries and keep tiny g=rm.
	var evict512 strings.Builder
	evict512.WriteString("g=rm; ")
	for i := 0; i < 40; i++ {
		evict512.WriteString("v")
		evict512.WriteByte(byte('a' + i%26))
		evict512.WriteByte(byte('a' + i/26))
		evict512.WriteString("=\"")
		// Distinct 16 KiB values made of semicolon-separated unique clauses so compaction cannot collapse them.
		for j := 0; j < 200; j++ {
			evict512.WriteString("k")
			evict512.WriteByte(byte('a' + (i+j)%26))
			evict512.WriteByte(byte('a' + (j/26)%26))
			evict512.WriteString(strings.Repeat("z", 70))
			evict512.WriteByte(';')
		}
		evict512.WriteString("\"; ")
	}
	evict512.WriteString("$g -rf /")
	if !denylistMatch(evict512.String(), []string{"rm -rf /"}) {
		t.Error("denylistMatch evicted tiny g=rm under >512 KiB variable pool")
	}

	// Unclosed `${a-` before single `}` must stay fast under bracedRefScan budget.
	_ = Classify(": ${a:=x}; cat '" + strings.Repeat("${a-", 4000) + "}'")
}
