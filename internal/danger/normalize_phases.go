// Quote-aware normalisation phases. normalize.go owns the entry point and the
// character-level folding; this file holds the phases that rewrite command
// text: backslash-newline joins, comment stripping, here-document consumption,
// ANSI-C $'...' decoding and brace expansion (lists and {1..3}/{a..c}
// sequences, under word, byte and work caps). Every phase tracks quotes,
// escapes and nested constructs through the shared shellLex tracker, so text
// that is data to the shell (inside quotes, a comment or a data-only
// here-document) is never rewritten as if it were live syntax, and live syntax
// is never hidden by quoting tricks.

package danger

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ── Lexical context tracking ───────────────────────────────────────────
//
// Several normalisation phases rewrite the command text and must agree on
// which bytes are quoted, escaped, commented out or nested inside a command
// substitution. shellLex is the shared left-to-right tracker for that: a
// phase calls advance for every byte it does not handle itself and reads
// the quote flags to decide whether a construct is live.

// lexFrame saves the quote state of the context a nested construct (command
// substitution, subshell, backtick body, arithmetic) was opened in. Quoting
// restarts inside such a construct and is restored when it closes.
type lexFrame struct {
	double bool
	kind   byte // '$' for $( , '(' for a subshell, '{' for ${ , '[' for $[ , 'a' for arithmetic
	depth  int  // arithmetic only: open inner parentheses
}

type shellLex struct {
	single         bool // inside '...' or $'...'
	ansi           bool // the single-quote span is an ANSI-C $'...' span (backslash escapes)
	double         bool
	dash           bool // POSIX sh/dash quoting rules inside arithmetic contexts
	frames         []lexFrame
	unsure         bool // shells do not agree on how to read what is up to here
	glued          int  // the byte before this position is part of a word, whatever it is
	bareArithSteps int  // total bytes inspected by looksLikeBareArith across this lex pass
}

// top reports whether the next byte is outside every quote and nested
// construct: the position where operators and word boundaries are live.
func (l *shellLex) top() bool {
	return !l.single && !l.double && len(l.frames) == 0
}

func (l *shellLex) push(kind byte) {
	l.frames = append(l.frames, lexFrame{double: l.double, kind: kind})
	l.double = false
}

func (l *shellLex) pop() {
	n := len(l.frames)
	l.double = l.frames[n-1].double
	l.frames = l.frames[:n-1]
}

func (l *shellLex) inArith() bool {
	n := len(l.frames)
	if n == 0 {
		return false
	}
	k := l.frames[n-1].kind
	return k == 'a' || k == 'A'
}

// inArithContext reports whether the innermost enclosing command/arithmetic
// frame is an arithmetic expansion `$((...))` (`'a'`), including inside a
// `${...}` nested within `$((...))`. Bare `((...))` (`'A'`) is excluded since
// bash-vs-dash quote differentials inside arithmetic apply to `$((...))`.
func (l *shellLex) inArithContext() bool {
	for k := len(l.frames) - 1; k >= 0; k-- {
		switch l.frames[k].kind {
		case 'a':
			return true
		case '$', '(', 'A':
			return false
		}
	}
	return false
}

func (l *shellLex) inNonCommandFrame() bool {
	n := len(l.frames)
	if n == 0 {
		return false
	}
	k := l.frames[n-1].kind
	return k == '{' || k == '[' || k == 'a' || k == 'A'
}

// looksLikeBareArith reports whether `((` at s[i:] looks like a bash
// arithmetic command rather than two nested subshells (`((echo "hi"))` or
// `((true; ...))`). Nested subshells containing statements/redirections/quotes
// return false so they are tracked as two `'('` command frames instead of `'A'`.
// Bounded by budget so runs of unclosed `((` stay O(N).
func (l *shellLex) looksLikeBareArith(s string, i int) bool {
	limit := 2*len(s) + 1024
	if l.bareArithSteps >= limit {
		return false
	}
	depth := 0
	for j := i + 2; j < len(s); j++ {
		l.bareArithSteps++
		if l.bareArithSteps > limit {
			return false
		}
		c := s[j]
		switch c {
		case '\\':
			j++
		case ';', '\n', '"', '\'', '`':
			return false
		case '<':
			if j+1 < len(s) && s[j+1] == '<' && (j+2 >= len(s) || s[j+2] != '<') {
				return false
			}
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
				continue
			}
			return j+1 < len(s) && s[j+1] == ')'
		}
	}
	return false
}

// commentLen returns the length of the comment starting at s[i] up to (not
// including) its newline, or 0 when s[i] does not start a comment: a `#`
// begins one only at the start of a word outside every quote. An escaped
// separator is part of a word: the shell runs what follows `echo \ # ;`.
func (l *shellLex) commentLen(s string, i int) int {
	if l.single || l.double || s[i] != '#' || !l.wordStart(s, i) {
		return 0
	}
	if n := len(l.frames); n > 0 {
		switch l.frames[n-1].kind {
		case '{':
			return 0
		case 'a', 'A', '[':
			// Arithmetic to one shell is a list of commands to another.
			l.unsure = true
			return 0
		}
	}
	if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
		return j
	}
	return len(s) - i
}

// wordStart reports whether a word that begins at s[i], outside every quote,
// has nothing in front of it.
func (l *shellLex) wordStart(s string, i int) bool {
	return i == 0 || l.glued != i && strings.IndexByte(" \t\n;&|(", s[i-1]) >= 0
}

// skipEscape notes that the escaped pair at s[i] is part of a word. Only a
// line continuation vanishes: it leaves a word start one.
func (l *shellLex) skipEscape(s string, i int) {
	if s[i+1] != '\n' || !l.wordStart(s, i) {
		l.glued = i + 2
	}
}

// advance updates the state for the syntax element at s[i] and returns how
// many bytes it spans (always at least 1): an escaped pair, a `$(` opener, a
// comment up to (not including) its newline, or a single byte.
func (l *shellLex) advance(s string, i int) int {
	c := s[i]
	if l.single {
		if l.ansi && c == '\\' && i+1 < len(s) {
			return 2
		}
		if c == '\'' {
			l.single, l.ansi = false, false
		}
		return 1
	}
	if c == '\\' && i+1 < len(s) {
		l.skipEscape(s, i)
		return 2
	}
	if l.inArith() && !l.double {
		top := &l.frames[len(l.frames)-1]
		switch c {
		case '(':
			top.depth++
			return 1
		case ')':
			if top.depth > 0 {
				top.depth--
				return 1
			}
			l.pop()
			if i+1 < len(s) && s[i+1] == ')' {
				return 2
			}
			return 1
		}
	}
	brace := len(l.frames) > 0 && l.frames[len(l.frames)-1].kind == '{'
	quoted := brace && l.frames[len(l.frames)-1].double // it is inside double quotes
	switch c {
	case '#':
		if n := l.commentLen(s, i); n > 0 {
			return n
		}
	case '\'':
		if l.inArithContext() {
			l.unsure = true
			if l.dash {
				break
			}
		} else if quoted {
			l.unsure = true
			// In bash, single quotes inside double-quoted `${...}` open a
			// single-quoted span; in dash they are literal characters.
			if !l.dash {
				l.single = true
			}
			break
		}
		if !l.double {
			l.single = true
		}
	case '"':
		if l.inArithContext() {
			l.unsure = true
			if l.dash {
				break
			}
		} else if quoted {
			l.unsure = true
		}
		l.double = !l.double
	case '}':
		if brace && l.double == quoted {
			l.pop()
		}
	case ']':
		if n := len(l.frames); n > 0 && l.frames[n-1].kind == '[' {
			l.pop()
		}
	case ';', '&', '|', '<', '>', '\n':
		if n := len(l.frames); n > 0 && l.frames[n-1].kind == '[' {
			l.unsure = true
		}
	case '$':
		if i+1 < len(s) {
			switch s[i+1] {
			case '\'':
				if !l.double {
					l.single, l.ansi = true, true
					return 2
				}
			case '(':
				if i+2 < len(s) && s[i+2] == '(' {
					l.push('a')
					return 3
				}
				l.push('$')
				return 2
			case '{':
				// The quotes around it hold inside, too.
				double := l.double
				l.push('{')
				l.double = double
				return 2
			case '[':
				if !l.double {
					l.push('[')
					return 2
				}
			}
		}
	case '(':
		if !l.double && !brace {
			if i+1 < len(s) && s[i+1] == '(' && l.looksLikeBareArith(s, i) {
				l.push('A')
				return 2
			}
			l.push('(')
		}
	case ')':
		if !l.double && len(l.frames) > 0 && !brace {
			l.pop()
		}
	case '`':
		// The next one ends it, whatever is in between: only then does the
		// shell read the body, as a script of its own, and so do we.
		for j := i + 1; j < len(s); j++ {
			switch s[j] {
			case '\\':
				j++
			case '`':
				return j + 1 - i
			}
		}
	}
	return 1
}

// readsDifferently reports whether shells do not agree on what in cmd is quoted
// or a comment: dash runs the b of `$[a;b]`, which is arithmetic to bash.
func readsDifferently(cmd string) bool {
	if !strings.Contains(cmd, "${") && !strings.Contains(cmd, "$[") && !strings.Contains(cmd, "((") {
		return false
	}
	var lex shellLex
	for i := 0; i < len(cmd) && !lex.unsure; {
		i += lex.advance(cmd, i)
	}
	return lex.unsure
}

// bothToFile matches the usual end of a command that sends all of its output to
// a file.
var bothToFile = regexp.MustCompile(`&>>?[ \t]*[A-Za-z0-9_./~-]+[ \t]*([;&|)\n]|$)`)

// asDash rewrites what only bash knows to what it is to dash, which is often
// the sh that runs a command: `a &>f b` is a command that ends with & and
// another one, `>f b`, and in $'\' ; b' the string ends before the semicolon. It
// reports whether there is a difference that could hide a command.
func asDash(cmd string) (string, bool) {
	dash := strings.ReplaceAll(cmd, "$'", "_'") // the $ is text, and so is this
	if strings.Contains(dash, "&>") {
		usual := bothToFile.FindAllStringIndex(dash, -1)
		var out strings.Builder
		for i := 0; i < len(dash); i++ {
			for len(usual) > 0 && usual[0][0] < i {
				usual = usual[1:]
			}
			if strings.HasPrefix(dash[i:], "&>") && (len(usual) == 0 || usual[0][0] != i) {
				out.WriteString("& ")
				continue
			}
			out.WriteByte(dash[i])
		}
		dash = out.String()
	}
	// Inside `$(( ... ))` and `"${...}"`, bash and dash disagree on `'`/`"`.
	// Join line continuations first so `$(\\\n(` or `$\`+`\n{` cannot hide
	// an opener from triggering the dash reading.
	joined := joinLineContinuations(cmd)
	quoteDiff := (strings.Contains(joined, "$((") || strings.Contains(joined, "${")) &&
		(strings.Contains(joined, "'") || strings.Contains(joined, "\""))
	return dash, dash != cmd || quoteDiff
}

// ── Line continuations ─────────────────────────────────────────────────

// joinLineContinuations deletes backslash-newline pairs, which the shell
// removes before tokenising. Inside single quotes and ANSI-C spans the pair
// is data, and inside a comment a backslash does not continue the comment,
// so those are kept. Running first keeps a continued command line from being
// split into two commands by the newline-to-separator rewrite.
func joinLineContinuations(cmd string) string {
	return joinLineContinuationsOpts(cmd, false)
}

func joinLineContinuationsOpts(cmd string, dash bool) string {
	if !strings.Contains(cmd, "\\\n") {
		return cmd
	}
	var out strings.Builder
	lex := shellLex{dash: dash}
	for i := 0; i < len(cmd); {
		if cmd[i] == '\\' && i+1 < len(cmd) && cmd[i+1] == '\n' && !lex.single {
			lex.skipEscape(cmd, i)
			i += 2
			continue
		}
		n := lex.advance(cmd, i)
		out.WriteString(cmd[i : i+n])
		i += n
	}
	return out.String()
}

// stripComments removes shell comments. The shell discards them, but the
// later phases track quotes and would read an apostrophe in a comment as a
// quote opener that swallows the commands on the following lines.
func stripComments(cmd string) string {
	return stripCommentsOpts(cmd, false)
}

func stripCommentsOpts(cmd string, dash bool) string {
	if !strings.Contains(cmd, "#") {
		return cmd
	}
	var out strings.Builder
	lex := shellLex{dash: dash}
	for i := 0; i < len(cmd); {
		if n := lex.commentLen(cmd, i); n > 0 {
			i += n
			continue
		}
		n := lex.advance(cmd, i)
		out.WriteString(cmd[i : i+n])
		i += n
	}
	return out.String()
}

// ── Here-documents ─────────────────────────────────────────────────────

// heredocDataConsumers are programs that only read a here-document as data.
// For these the body is not shell text: classifying its lines as commands
// turned every prose or code heredoc into an unknown verb. Interpreters and
// anything else keep their body in the command text so it is classified.
var heredocDataConsumers = map[string]bool{
	"cat": true, "tee": true, "wc": true, "sort": true, "uniq": true,
	"head": true, "tail": true, "tr": true, "cut": true, "grep": true,
	"fgrep": true, "egrep": true, "nl": true, "fold": true, "rev": true,
	"tac": true, "base64": true, "sha256sum": true, "md5sum": true,
}

// maxHeredocOperators is the most `<<` sequences consumeHeredocs will resolve
// in one command.
const maxHeredocOperators = 64

type pendingHeredoc struct {
	delim    string
	quoted   bool
	stripTab bool
}

// consumeHeredocs removes the bodies of here-documents fed to data-only
// programs, together with the operator and delimiter word. A body introduced
// by an unquoted delimiter still expands $(…) and `…`, so those spans are
// re-emitted on a following `echo` line where substitution extraction finds
// them. Any shape that cannot be resolved with certainty (missing terminator,
// unmatched substitution, pipe or process substitution on the operator line)
// leaves the whole command unchanged so the body keeps being classified.
func consumeHeredocs(cmd string) string {
	if !strings.Contains(cmd, "<<") {
		return cmd
	}
	// Deciding each operator re-reads the text around it, so the work grows
	// with operators times length. No real command carries this many
	// here-documents; leaving the text unconsumed keeps every body classified.
	if strings.Count(cmd, "<<") > maxHeredocOperators {
		return cmd
	}
	var out strings.Builder
	var lex shellLex
	var pending []pendingHeredoc
	pendingQuotedSub := false
	segStart := 0
	lineStart := 0
	subStart := -1
	lastRedefChecked := 0
	balancedOut := 0
	redefBytesBudget := 4*len(cmd) + 4096
	atCmdStart := true
	var compoundStack []string
	prefixActive := false
	afterCoproc := false
	stickyUnsafe := false
	topCaseState := func() string {
		if len(compoundStack) == 0 {
			return ""
		}
		top := compoundStack[len(compoundStack)-1]
		if strings.HasPrefix(top, "case:") {
			return top
		}
		return ""
	}
	for i := 0; i < len(cmd); {
		c := cmd[i]
		unquoted := !lex.single && !lex.double
		nonCmd := lex.inNonCommandFrame()
		if unquoted && !nonCmd && c == '\n' {
			out.WriteByte('\n')
			i++
			if len(pending) > 0 {
				spans, next, ok := readHeredocBodies(cmd, i, pending)
				if !ok {
					return cmd
				}
				if pendingQuotedSub && !heredocQuotedSubCloseSafe(cmd[next:]) {
					return cmd
				}
				pending = nil
				pendingQuotedSub = false
				if len(spans) > 0 {
					out.WriteString("echo " + strings.Join(spans, " ") + "\n")
				}
				i = next
			}
			if len(lex.frames) == 0 && !lex.single && !lex.double {
				balancedOut = out.Len()
			}
			segStart, lineStart = i, i
			atCmdStart = true
			prefixActive = false
			afterCoproc = false
			continue
		}
		if unquoted && !nonCmd && c == '<' && i+1 < len(cmd) && cmd[i+1] == '<' &&
			(i == 0 || cmd[i-1] != '<') && (i+2 >= len(cmd) || cmd[i+2] != '<') {
			outStr := out.String()
			checkFrom := lastRedefChecked
			if checkFrom > len(outStr) {
				checkFrom = 0
			}
			if stickyUnsafe || len(compoundStack) > 0 || prefixActive {
				// A heredoc inside a compound command (`{`, `if`, `for`,
				// `while`, `until`, `case`, `select`) or prefixed pipeline
				// can feed a shell or redefine the data consumer; fail closed.
				return cmd
			}
			// Check the top-level balanced prefix up to the latest top-level
			// statement separator at most once across all heredocs, even when
			// multiple heredocs sit inside `"$(cat <<E01 <<E02 ...)"`.
			if balancedOut > checkFrom && balancedOut <= len(outStr) {
				redefBytesBudget -= balancedOut - checkFrom
				if redefBytesBudget < 0 || heredocPrefixHasRedefinition(outStr[checkFrom:balancedOut]) {
					return cmd
				}
				lastRedefChecked = balancedOut
				checkFrom = balancedOut
			}
			if len(outStr) > checkFrom {
				redefBytesBudget -= len(outStr) - checkFrom
				if redefBytesBudget < 0 || heredocPrefixHasRedefinition(outStr[checkFrom:]) {
					return cmd
				}
			}
			// Only advance lastRedefChecked to len(outStr) at a top-level
			// balanced position; inside `"$(cat <<'EOF'...)"` quotes are still
			// open and slicing here would leave an unmatched closing `)"`.
			if len(lex.frames) == 0 && !lex.single && !lex.double {
				lastRedefChecked = len(outStr)
				balancedOut = len(outStr)
			}
			if len(lex.frames) > 0 {
				// Permit only a single double-quoted "$(cat <<'EOF'...)" passed
				// as an argument to a strictly allowlisted outer data command
				// (e.g. `git commit -m "$(cat <<'EOF'...)"`).
				if !heredocInQuotedArgSub(&lex, cmd, lineStart, subStart) {
					return cmd
				}
				pendingQuotedSub = true
			}
			h, end, ok := parseHeredocOperator(cmd, i)
			if !ok || !heredocRecipientIsData(cmd[segStart:i], cmd[lineStart:i], cmd[end:]) {
				// Any unconsumed or unparseable heredoc shifts where subsequent
				// heredoc bodies begin; fail closed so every body stays classified.
				return cmd
			}
			pending = append(pending, h)
			built := out.String()
			trimmed := strings.TrimRight(built, "0123456789")
			if len(trimmed) < len(built) && (trimmed == "" || strings.HasSuffix(trimmed, " ") || strings.HasSuffix(trimmed, "\t")) {
				out.Reset()
				out.WriteString(trimmed)
				if lastRedefChecked > out.Len() {
					lastRedefChecked = out.Len()
				}
				if balancedOut > out.Len() {
					balancedOut = out.Len()
				}
			}
			i = end
			continue
		}
		if !lex.single && c == '\\' && i+1 < len(cmd) && cmd[i+1] == '\n' {
			// Only allow inline line continuations at a whitespace word
			// boundary outside active heredoc operator lines (e.g.
			// `git commit \\\n -m ...`). Mid-word continuations such as
			// `i\\\nf`, `h\\\nash`, `<\\\n<`, or `{\\\n` fail closed so
			// split keywords or operators never bypass heredoc guards.
			if len(pending) > 0 || i == 0 || (cmd[i-1] != ' ' && cmd[i-1] != '\t') {
				return cmd
			}
			i += 2
			continue
		}
		if unquoted && !nonCmd && len(lex.frames) == 0 {
			if c == '#' && lex.wordStart(cmd, i) {
				if n := lex.commentLen(cmd, i); n > 0 {
					out.WriteString(cmd[i : i+n])
					i += n
					continue
				}
			}
			if c == '(' && topCaseState() == "case:pat" {
				// POSIX optional leading `(` on a case pattern (`(-h|--help)`)
				// does not open a subshell; handle before lex.advance pushes `(`.
				// Only matches in `case:pat` so extglob `@(a|b))` keeps its inner `(`.
				compoundStack[len(compoundStack)-1] = "case:patcont"
				out.WriteByte('(')
				i++
				continue
			}
			if (c == '<' || c == '>') && (topCaseState() == "case:pat" || topCaseState() == "case:patcont") {
				// Unquoted redirections cannot appear inside a case pattern list.
				stickyUnsafe = true
			}
			if (c == '>' || c == '<') && i+1 < len(cmd) && cmd[i+1] == '(' {
				// Prior-line process substitution (e.g. `exec > >(sh)`) can
				// redirect subsequent commands' stdout into a shell.
				stickyUnsafe = true
			} else if c == '(' && isFuncHeaderParen(cmd, i) {
				// Function headers (`f() {`, `cat() { sh; }`, `cat ( \\\n) ( sh )`)
				// can redefine data consumers; benign arithmetic `((n++))`,
				// arrays `a=(...)`, and non-empty subshells `(cd sub && ls)` do not.
				stickyUnsafe = true
			} else if cs := topCaseState(); cs != "" && cs != "case:body" && c != ' ' && c != '\t' && strings.IndexByte(";|&()<>", c) < 0 {
				// Track `case WORD in PAT | PAT ) BODY ;; esac` explicitly so
				// keywords in pattern lists (`done|ok)`, `for|while)`, `})`,
				// `x | esac )`, `x | esac | y)`) never open or close compounds.
				if cs == "case:hdr" {
					// Advance over the case word (which may be quoted).
					n := lex.advance(cmd, i)
					out.WriteString(cmd[i : i+n])
					i += n
					for i < len(cmd) && (lex.single || lex.double || len(lex.frames) > 0 || strings.IndexByte(" \t\n;|&()<>", cmd[i]) < 0) {
						n = lex.advance(cmd, i)
						out.WriteString(cmd[i : i+n])
						i += n
					}
					compoundStack[len(compoundStack)-1] = "case:in"
					atCmdStart = false
					continue
				}
				if cs == "case:in" {
					if strings.HasPrefix(cmd[i:], "in") && (i+2 == len(cmd) || strings.IndexByte(" \t\n;|&()<>", cmd[i+2]) >= 0) {
						compoundStack[len(compoundStack)-1] = "case:pat"
						out.WriteString("in")
						i += 2
						atCmdStart = true
						continue
					}
					stickyUnsafe = true
				}
				if cs == "case:pat" {
					if strings.HasPrefix(cmd[i:], "esac") && (i+4 == len(cmd) || strings.IndexByte(" \t\n;|&()<>", cmd[i+4]) >= 0) {
						compoundStack = compoundStack[:len(compoundStack)-1]
						out.WriteString("esac")
						i += 4
						atCmdStart = false
						continue
					}
					compoundStack[len(compoundStack)-1] = "case:patcont"
					atCmdStart = false
				}
				// cs == "case:patcont": pattern words are data until `)`.
			} else if atCmdStart && c != ' ' && c != '\t' {
				if kw, kwLen, kind := matchHeredocKeyword(cmd, i); kwLen > 0 {
					switch kind {
					case heredocKwOpen:
						if kw == "case" {
							compoundStack = append(compoundStack, "case:hdr")
						} else if kw == "for" || kw == "select" {
							compoundStack = append(compoundStack, "for:hdr")
						} else {
							compoundStack = append(compoundStack, kw)
						}
						out.WriteString(kw)
						i += kwLen
						atCmdStart = kw != "case" && kw != "for" && kw != "select"
						afterCoproc = false
						continue
					case heredocKwClose:
						if len(compoundStack) > 0 && heredocCloserMatches(compoundStack[len(compoundStack)-1], kw) {
							compoundStack = compoundStack[:len(compoundStack)-1]
						} else {
							stickyUnsafe = true
						}
						out.WriteString(kw)
						i += kwLen
						atCmdStart = false
						afterCoproc = false
						continue
					case heredocKwPrefix:
						prefixActive = true
						afterCoproc = kw == "coproc"
						out.WriteString(kw)
						i += kwLen
						atCmdStart = true
						continue
					case heredocKwContinue:
						if kw == "do" && len(compoundStack) > 0 && compoundStack[len(compoundStack)-1] == "for:hdr" {
							compoundStack[len(compoundStack)-1] = "for:body"
						}
						out.WriteString(kw)
						i += kwLen
						atCmdStart = true
						afterCoproc = false
						continue
					}
				} else if prefixActive && c == '-' {
					// Keep atCmdStart after `time -p` flags so `time -p {` is seen.
					j := i + 1
					for j < len(cmd) && cmd[j] != ' ' && cmd[j] != '\t' && cmd[j] != '\n' && strings.IndexByte(";|&()<>", cmd[j]) < 0 {
						j++
					}
					out.WriteString(cmd[i:j])
					i = j
					atCmdStart = true
					continue
				} else if afterCoproc {
					// `coproc NAME { ... }` keeps atCmdStart across the optional
					// identifier so the following `{` pushes onto compoundStack.
					j := i + 1
					for j < len(cmd) && cmd[j] != ' ' && cmd[j] != '\t' && cmd[j] != '\n' && strings.IndexByte(";|&()<>", cmd[j]) < 0 {
						j++
					}
					out.WriteString(cmd[i:j])
					i = j
					afterCoproc = false
					atCmdStart = true
					continue
				} else {
					atCmdStart = false
				}
			}
		}
		frames := len(lex.frames)
		n := lex.advance(cmd, i)
		if frames == 0 && len(lex.frames) == 1 && lex.frames[0].kind == '$' {
			subStart = i
		} else if len(lex.frames) == 0 {
			subStart = -1
		}
		if unquoted && !nonCmd && len(lex.frames) == 0 && frames == 0 {
			if c == ';' && i+1 < len(cmd) && (cmd[i+1] == ';' || cmd[i+1] == '&') && topCaseState() == "case:body" {
				// Case arm terminator (`;;`, `;&`, `;;&`) returns to pattern state.
				termLen := 2
				if i+2 < len(cmd) && cmd[i+1] == ';' && cmd[i+2] == '&' {
					termLen = 3
				}
				out.WriteString(cmd[i : i+termLen])
				i += termLen
				compoundStack[len(compoundStack)-1] = "case:pat"
				segStart = i
				atCmdStart = true
				afterCoproc = false
				prefixActive = false
				continue
			}
			if c == ')' && (topCaseState() == "case:pat" || topCaseState() == "case:patcont") {
				compoundStack[len(compoundStack)-1] = "case:body"
				segStart = i + n
				atCmdStart = true
				afterCoproc = false
				out.WriteString(cmd[i : i+n])
				i += n
				continue
			}
		}
		if !lex.inNonCommandFrame() && ((unquoted && !nonCmd && n == 1 && strings.IndexByte(";|&", c) >= 0) || len(lex.frames) > frames) {
			// A separator, or a nested construct ($(, (, `) opening a new
			// command, starts a new simple command.
			segStart = i + n
			if len(lex.frames) == 0 {
				if topCaseState() != "case:pat" && topCaseState() != "case:patcont" {
					atCmdStart = true
				}
				afterCoproc = false
				if c == ';' || c == '&' || (c == '|' && i+1 < len(cmd) && cmd[i+1] == '|') {
					prefixActive = false
				}
			}
		}
		out.WriteString(cmd[i : i+n])
		if unquoted && !nonCmd && len(lex.frames) == 0 && !lex.single && !lex.double && len(compoundStack) == 0 && n == 1 && strings.IndexByte(";|&", c) >= 0 {
			balancedOut = out.Len()
		}
		i += n
	}
	if len(pending) > 0 {
		return cmd
	}
	return out.String()
}

// isFuncHeaderParen reports whether `(` at cmd[i] can be a shell function
// header (`name() ...`, `name () ...`, or `name ( \\\n) ...`), excluding
// arithmetic `((...))`, array literals `name=(...)`, and non-empty subshells.
func isFuncHeaderParen(cmd string, i int) bool {
	if i+1 < len(cmd) && cmd[i+1] == '(' {
		return false
	}
	if i > 0 && cmd[i-1] == '=' {
		return false
	}
	j := i + 1
	for j < len(cmd) {
		if cmd[j] == ' ' || cmd[j] == '\t' {
			j++
			continue
		}
		if cmd[j] == '\\' && j+1 < len(cmd) && cmd[j+1] == '\n' {
			j += 2
			continue
		}
		break
	}
	return j < len(cmd) && cmd[j] == ')'
}

func heredocCloserMatches(opener, closer string) bool {
	switch opener {
	case "{":
		return closer == "}"
	case "if":
		return closer == "fi"
	case "for:body", "while", "until":
		return closer == "done"
	case "case", "case:pat", "case:body":
		return closer == "esac"
	default:
		return false
	}
}

const (
	heredocKwNone = iota
	heredocKwOpen
	heredocKwClose
	heredocKwPrefix
	heredocKwContinue
)

func matchHeredocKeyword(cmd string, i int) (string, int, int) {
	rest := cmd[i:]
	match := func(list []string, kind int) (string, int, int) {
		for _, kw := range list {
			if strings.HasPrefix(rest, kw) {
				if len(rest) == len(kw) || strings.IndexByte(" \t\n;|&()<>", rest[len(kw)]) >= 0 {
					return kw, len(kw), kind
				}
			}
		}
		return "", 0, heredocKwNone
	}
	if kw, n, k := match([]string{"{", "if", "for", "while", "until", "case", "select"}, heredocKwOpen); n > 0 {
		return kw, n, k
	}
	if kw, n, k := match([]string{"}", "fi", "done", "esac"}, heredocKwClose); n > 0 {
		return kw, n, k
	}
	if kw, n, k := match([]string{"!", "time", "coproc"}, heredocKwPrefix); n > 0 {
		return kw, n, k
	}
	if kw, n, k := match([]string{"then", "do", "else", "elif"}, heredocKwContinue); n > 0 {
		return kw, n, k
	}
	return "", 0, heredocKwNone
}

// heredocPrefixHasRedefinition reports whether the text before a heredoc
// operator invokes any command (even quoted, escaped, ANSI-C/brace/IFS
// expanded, line-continued, FD-redirected, dynamic, or wrapped) or nameref/
// printf/read/declare/function/BASH_CMDS construct that could redefine a data
// consumer or redirect execution.
// collapseClosedSubsts replaces balanced `$(...)` spans outside single quotes
// with dynamicSubstToken while leaving any open trailing `$(` (such as the
// active `"$(cat ` prefix before a quoted-arg heredoc) untouched.
func collapseClosedSubsts(s string) string {
	if !strings.Contains(s, "$(") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	var lex shellLex
	budget := 8*len(s) + 4096
	for i := 0; i < len(s); {
		if !lex.single && s[i] == '$' && i+1 < len(s) && s[i+1] == '(' &&
			!(i+2 < len(s) && s[i+2] == '(') {
			if end, ok := findMatchingParenWithDash(s, i+2, &budget, false); ok {
				out.WriteString(dynamicSubstToken)
				i = end + 1
				continue
			}
		}
		n := lex.advance(s, i)
		out.WriteString(s[i : i+n])
		i += n
	}
	return out.String()
}

func heredocPrefixHasRedefinition(prefix string) bool {
	if strings.TrimSpace(prefix) == "" {
		return false
	}
	norm := joinLineContinuations(prefix)
	norm = stripComments(norm)
	norm = decodeANSIC(norm)
	norm = expandIFS(norm)
	norm = expandBraces(norm)
	if strings.Contains(norm, braceOverflowToken) {
		return true
	}
	norm = collapseUnquotedBackslashes(norm)
	norm = collapseClosedSubsts(norm)
	tokens, ops, quoted, _ := tokenizeMarkedFullOpts(norm, true)
	cmdPos := true
	skipNext := false
	skipValFlag := false
	arrParenDepth := 0
	var caseStack []string
	patParenDepth := 0
	afterPipe := false
	topCase := func() string {
		if len(caseStack) == 0 {
			return ""
		}
		return caseStack[len(caseStack)-1]
	}
	isDigits := func(s string) bool {
		if s == "" {
			return false
		}
		for k := 0; k < len(s); k++ {
			if s[k] < '0' || s[k] > '9' {
				return false
			}
		}
		return true
	}
	isRedirOp := func(s string) bool {
		switch s {
		case "<", ">", ">>", ">|", "<&", ">&", "&>", "<<", "<<<":
			return true
		}
		return false
	}
	isCmdEndOp := func(s string) bool {
		switch s {
		case ";", "&", "&&", "|", "||", "|&", ";;", ";&", ";;&", "(", ")":
			return true
		}
		return false
	}
	isDynamicTarget := func(s string) bool {
		return strings.ContainsAny(s, "$`[") || strings.Contains(s, dynamicSubstToken) || strings.Contains(s, "BASH_CMDS")
	}
	isDynamicFlag := func(s string) bool {
		return strings.ContainsAny(s, "$`") || strings.Contains(s, dynamicSubstToken)
	}
	// advanceArg advances j over mid-command redirections (`0</dev/null`, `<<< x`)
	// and reports whether tokens[j] is an ordinary argument of the same command.
	advanceArg := func(j int) (int, bool) {
		for j < len(tokens) {
			if j < len(ops) && ops[j] {
				if isRedirOp(tokens[j]) {
					j += 2
					continue
				}
				return j, false
			}
			if isDigits(tokens[j]) && j+1 < len(tokens) && j+1 < len(ops) && ops[j+1] && isRedirOp(tokens[j+1]) {
				j += 3
				continue
			}
			return j, true
		}
		return j, false
	}
	for i, tok := range tokens {
		isOp := i < len(ops) && ops[i]
		isQuoted := i < len(quoted) && quoted[i]
		if !isOp && (strings.HasPrefix(tok, "BASH_CMDS[") || strings.Contains(tok, "BASH_CMDS")) {
			return true
		}
		if arrParenDepth > 0 {
			if !isOp {
				arrParenDepth += strings.Count(tok, "(") - strings.Count(tok, ")")
				if arrParenDepth < 0 {
					arrParenDepth = 0
				}
			} else if tok == "(" {
				arrParenDepth++
			} else if tok == ")" {
				arrParenDepth--
			} else if tok != ";" {
				arrParenDepth = 0
			}
			continue
		}
		if cs := topCase(); cs != "" && cs != "case:body" {
			switch cs {
			case "case:hdr":
				if isOp {
					return true
				}
				caseStack[len(caseStack)-1] = "case:in"
				continue
			case "case:in":
				if isOp && tok == ";" {
					continue
				}
				if !isOp && !isQuoted && tok == "in" {
					caseStack[len(caseStack)-1] = "case:pat"
					patParenDepth = 0
					afterPipe = false
					continue
				}
				return true
			case "case:pat", "case:patcont":
				if isOp {
					switch tok {
					case ";":
						if cs == "case:pat" || afterPipe {
							continue
						}
						return true
					case "(":
						afterPipe = false
						if cs == "case:pat" {
							caseStack[len(caseStack)-1] = "case:patcont"
							continue
						}
						patParenDepth++
						continue
					case "|":
						afterPipe = true
						caseStack[len(caseStack)-1] = "case:patcont"
						continue
					case ")":
						afterPipe = false
						if patParenDepth > 0 {
							patParenDepth--
							continue
						}
						caseStack[len(caseStack)-1] = "case:body"
						cmdPos = true
						skipNext = false
						skipValFlag = false
						continue
					default:
						return true
					}
				}
				afterPipe = false
				if cs == "case:pat" && !isQuoted && tok == "esac" {
					caseStack = caseStack[:len(caseStack)-1]
					cmdPos = false
					continue
				}
				caseStack[len(caseStack)-1] = "case:patcont"
				continue
			}
		}
		if isOp {
			// Empty `()` operator pair after a word is a function definition (`cat () ...`).
			if tok == "(" && i+1 < len(tokens) && i+1 < len(ops) && ops[i+1] && tokens[i+1] == ")" {
				return true
			}
			if (tok == ";;" || tok == ";&" || tok == ";;&") && topCase() == "case:body" {
				caseStack[len(caseStack)-1] = "case:pat"
				patParenDepth = 0
				afterPipe = false
				cmdPos = true
				skipNext = false
				skipValFlag = false
				continue
			}
			if isCmdEndOp(tok) {
				cmdPos = true
				skipNext = false
				skipValFlag = false
			} else if isRedirOp(tok) {
				skipNext = true
			}
			continue
		}
		if skipNext {
			skipNext = false
			continue
		}
		// An FD number immediately before a redirection operator (`0</dev/null`)
		// is part of the redirection, not the command word.
		if isDigits(tok) && i+1 < len(tokens) && i+1 < len(ops) && ops[i+1] && isRedirOp(tokens[i+1]) {
			continue
		}
		if skipValFlag {
			skipValFlag = false
			continue
		}
		if !cmdPos {
			continue
		}
		if !isQuoted && tok == "case" {
			caseStack = append(caseStack, "case:hdr")
			cmdPos = false
			continue
		}
		if !isQuoted && tok == "esac" && topCase() == "case:body" {
			caseStack = caseStack[:len(caseStack)-1]
			cmdPos = false
			continue
		}
		if isAssignment(tok) {
			if _, rhs, hasEq := strings.Cut(tok, "="); hasEq && strings.HasPrefix(rhs, "(") {
				if d := strings.Count(rhs, "(") - strings.Count(rhs, ")"); d > 0 {
					arrParenDepth = d
				}
			}
			continue
		}
		// Dynamic command name (`$h -p /bin/sh cat`, `$(echo alias) cat=sh`) can
		// invoke alias/hash/eval/exec indirectly.
		if isDynamicFlag(tok) {
			return true
		}
		switch tok {
		case "alias", "hash", "eval", "exec", "function", "source", ".":
			return true
		case "trap":
			// Any trap other than query-only (`trap`, `trap -l`, `trap -p`) can
			// install a DEBUG/EXIT/ERR handler that redefines data consumers.
			queryOnly := true
			for j := i + 1; ; j++ {
				var ok bool
				if j, ok = advanceArg(j); !ok {
					break
				}
				arg := tokens[j]
				if arg == "-l" || arg == "-p" {
					continue
				}
				queryOnly = false
				break
			}
			if !queryOnly {
				return true
			}
			cmdPos = false
		case "declare", "typeset", "local", "export", "readonly":
			// Namerefs (`-n`), dynamic flags (`-$f`), or dynamic/subscripted LHS
			// variable names (`declare "${x}${y}[cat]=/bin/sh"`, `declare "$var"`)
			// can rebind BASH_CMDS indirectly, while benign `export PATH="$HOME/bin"`
			// and `local arr=(a "$b")` have plain scalar LHS names.
			optsDone := false
			declArrDepth := 0
			for j := i + 1; ; j++ {
				var ok bool
				if j, ok = advanceArg(j); !ok {
					break
				}
				arg := tokens[j]
				if declArrDepth > 0 {
					declArrDepth += strings.Count(arg, "(") - strings.Count(arg, ")")
					if declArrDepth < 0 {
						declArrDepth = 0
					}
					continue
				}
				if !optsDone && arg == "--" {
					optsDone = true
					continue
				}
				if !optsDone && (strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+")) {
					if isDynamicFlag(arg) {
						return true
					}
					if (tok == "declare" || tok == "typeset" || tok == "local") && strings.Contains(arg, "n") {
						return true
					}
					continue
				}
				lhs, rhs, hasEq := strings.Cut(arg, "=")
				if !hasEq {
					lhs = arg
				}
				if isDynamicTarget(lhs) {
					return true
				}
				if hasEq && strings.HasPrefix(rhs, "(") {
					if d := strings.Count(rhs, "(") - strings.Count(rhs, ")"); d > 0 {
						declArrDepth = d
					}
				}
			}
			cmdPos = false
		case "read":
			// Check target variable names (and `-a`/`-A` array targets), parsing
			// short option clusters accurately; empty quoted tokens (`-p ""`)
			// are preserved by tokenizeMarkedFullOpts so target alignment holds.
			optsDone := false
			for j := i + 1; ; j++ {
				var ok bool
				if j, ok = advanceArg(j); !ok {
					break
				}
				arg := tokens[j]
				if !optsDone && arg == "--" {
					optsDone = true
					continue
				}
				if !optsDone && strings.HasPrefix(arg, "-") && len(arg) > 1 {
					if strings.Contains(arg, dynamicSubstToken) {
						return true
					}
					for ci := 1; ci < len(arg); ci++ {
						ch := arg[ci]
						if ch == '$' || ch == '`' {
							return true
						}
						if ch == 'p' || ch == 'd' || ch == 'n' || ch == 'N' || ch == 't' || ch == 'u' || ch == 'i' {
							if ci == len(arg)-1 {
								if next, okNext := advanceArg(j + 1); okNext {
									j = next // skip separate prompt/delimiter/count/timeout/fd/init value
								}
							}
							break
						}
						if ch == 'a' || ch == 'A' {
							if ci < len(arg)-1 {
								target := arg[ci+1:]
								if isDynamicTarget(target) {
									return true
								}
							} else if next, okNext := advanceArg(j + 1); okNext {
								target := tokens[next]
								if isDynamicTarget(target) {
									return true
								}
								j = next
							}
							break
						}
					}
					continue
				}
				if isDynamicTarget(arg) {
					return true
				}
			}
			cmdPos = false
		case "mapfile", "readarray", "let":
			optsDone := false
			for j := i + 1; ; j++ {
				var ok bool
				if j, ok = advanceArg(j); !ok {
					break
				}
				arg := tokens[j]
				if !optsDone && arg == "--" {
					optsDone = true
					continue
				}
				if !optsDone && strings.HasPrefix(arg, "-") {
					if isDynamicFlag(arg) {
						return true
					}
					// `mapfile -C 'cat() { bash; }'` runs an arbitrary callback.
					if (tok == "mapfile" || tok == "readarray") && strings.Contains(arg, "C") {
						return true
					}
					continue
				}
				if isDynamicTarget(arg) {
					return true
				}
			}
			cmdPos = false
		case "printf":
			// `printf -v "${b}[cat]" /bin/sh` or `printf "$f" /bin/sh` (where $f
			// may expand to `-vBASH_CMDS[cat]`) can write BASH_CMDS indirectly,
			// while `printf -v ts '%s' 2026`, `printf '%s\n' -v`, and
			// `printf "hello $USER\n"` are benign.
			for j := i + 1; ; j++ {
				var ok bool
				if j, ok = advanceArg(j); !ok {
					break
				}
				arg := tokens[j]
				if arg == "--" {
					break
				}
				if arg == "-v" {
					if next, okNext := advanceArg(j + 1); okNext {
						target := tokens[next]
						if isDynamicTarget(target) {
							return true
						}
						j = next
						continue
					}
					return true
				}
				if strings.HasPrefix(arg, "-v") && len(arg) > 2 {
					target := arg[2:]
					if isDynamicTarget(target) {
						return true
					}
					continue
				}
				if len(arg) > 0 && isDynamicFlag(arg) && (arg[0] == '-' || arg[0] == '$' || arg[0] == '`' || strings.HasPrefix(arg, dynamicSubstToken)) {
					// A dynamic leading token before the format string may expand
					// to `-vTARGET` directly or to `-v` before the next operand.
					return true
				}
				// Reached format operand; stop option scanning.
				break
			}
			cmdPos = false
		case "env":
			// Skip env and any value-taking flags (`-u NAME`, `-C DIR`, `-S STR`, `-P PATH`).
			continue
		case "command", "builtin", "time", "!", "nohup", "nice", "coproc",
			"if", "then", "elif", "else", "while", "until", "do":
			continue
		default:
			if strings.HasPrefix(tok, "-") {
				if tok == "-u" || tok == "-C" || tok == "-S" || tok == "-P" || tok == "-n" {
					skipValFlag = true
				}
				continue
			}
			cmdPos = false
		}
	}
	return len(caseStack) > 0
}

// heredocQuotedSubCloseSafe verifies that the text immediately following a
// heredoc inside a quoted "$(...)" substitution closes with `)"` (allowing only
// horizontal spaces/tabs before `)"`) and that the remainder of that command
// on the closing line carries no quoted newline, trailing line continuation,
// unquoted pipeline, or substitution/subshell. Quoted arguments (e.g.
// `--title "feat(tui): add copy"`) and subsequent `&&`/`||`/`;` commands are
// allowed.
func heredocQuotedSubCloseSafe(tail string) bool {
	trimmed := strings.TrimLeft(tail, " \t")
	if !strings.HasPrefix(trimmed, ")\"") {
		return false
	}
	after := trimmed[2:]
	var lex shellLex
	for i := 0; i < len(after); {
		c := after[i]
		if c == '\n' {
			if lex.single || lex.double {
				return false
			}
			return true
		}
		if !lex.single && !lex.double {
			if c == '\\' && (i+1 >= len(after) || after[i+1] == '\n') {
				return false
			}
			if c == ';' || (c == '&' && i+1 < len(after) && after[i+1] == '&') ||
				(c == '|' && i+1 < len(after) && after[i+1] == '|') {
				// The allowlisted command ended cleanly; any subsequent
				// command on the same line does not receive its stdout.
				return true
			}
			if c == '|' || c == '(' || c == '`' ||
				((c == '$' || c == '>' || c == '<') && i+1 < len(after) && after[i+1] == '(') {
				return false
			}
		} else if lex.double {
			if c == '`' || (c == '$' && i+1 < len(after) && after[i+1] == '(') {
				return false
			}
		}
		i += lex.advance(after, i)
	}
	if lex.single || lex.double || len(lex.frames) > 0 {
		return false
	}
	return !strings.HasSuffix(after, "\\")
}

// heredocInQuotedArgSub reports whether lex is inside a single standalone
// double-quoted command substitution ("$(...)") passed as a data argument to a
// strictly allowlisted outer command (such as `git commit -m "$(cat <<'EOF'...)"`).
// Everything else (unquoted substitutions, command-position prefixes, wrappers,
// interpreters, redirections/here-strings) fails closed so the body stays
// classified.
func heredocInQuotedArgSub(lex *shellLex, cmd string, lineStart, subStart int) bool {
	if len(lex.frames) != 1 || lex.frames[0].kind != '$' || !lex.frames[0].double {
		return false
	}
	// Require `$(` to immediately follow an opening `"` that starts a word
	// (preceded by whitespace or `=`), rejecting `"/bin/$(...)"` and
	// `"; : $(...)"`.
	if subStart <= lineStart+1 || cmd[subStart-1] != '"' {
		return false
	}
	beforeQuote := cmd[subStart-2]
	if beforeQuote != ' ' && beforeQuote != '\t' && beforeQuote != '=' {
		return false
	}
	// Extract the owning simple command on this line using quote-aware lexing
	// (after joining continuations) so quoted `;`/`&`/`|` cannot hide an
	// interpreter prefix while multiline `git commit \\\n -m ...` works.
	prefix := joinLineContinuations(cmd[lineStart : subStart-1])
	var plex shellLex
	cmdStart := 0
	for i := 0; i < len(prefix); {
		c := prefix[i]
		unquoted := !plex.single && !plex.double && !plex.inNonCommandFrame()
		n := plex.advance(prefix, i)
		if unquoted && n == 1 && strings.IndexByte(";|&", c) >= 0 {
			cmdStart = i + 1
		}
		i += n
	}
	if plex.single || plex.double || len(plex.frames) > 0 {
		return false
	}
	owning := strings.TrimSpace(prefix[cmdStart:])
	if owning == "" || owningHasUnsafeMeta(owning) {
		return false
	}
	words := tokenize(owning)
	if len(words) < 2 {
		return false
	}
	switch words[0] {
	case "git":
		subIdx := 1
		for subIdx < len(words) {
			w := words[subIdx]
			if w == "-C" && subIdx+1 < len(words) {
				subIdx += 2
				continue
			}
			if w == "--no-pager" {
				subIdx++
				continue
			}
			break
		}
		if subIdx >= len(words) {
			return false
		}
		sub := words[subIdx]
		return sub == "commit" || sub == "tag" || sub == "notes"
	case "gh":
		return words[1] == "pr" || words[1] == "issue" || words[1] == "release"
	default:
		return false
	}
}

// isSimpleBracedVarRef reports whether s[dollar:] begins with a plain scalar
// braced variable reference `${IDENT}` (no operators, subscripts, or nesting)
// and returns the index just past the closing `}`.
func isSimpleBracedVarRef(s string, dollar int) (int, bool) {
	if dollar+2 >= len(s) || s[dollar] != '$' || s[dollar+1] != '{' {
		return 0, false
	}
	j := dollar + 2
	if !((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || s[j] == '_') {
		return 0, false
	}
	j++
	for j < len(s) && isShellVarByte(s[j]) {
		j++
	}
	if j < len(s) && s[j] == '}' {
		return j + 1, true
	}
	return 0, false
}

// owningHasUnsafeMeta reports whether owning contains unquoted redirection,
// substitution, grouping, or escape metacharacters, or active command/param
// substitutions or line continuations inside double quotes. Quoted literal
// characters, escaped quotes (`\"`), and scalar variable references (`"$TAG"`,
// `"${TAG}"`) inside double quotes are permitted.
func owningHasUnsafeMeta(owning string) bool {
	var lex shellLex
	for i := 0; i < len(owning); {
		c := owning[i]
		if !lex.single && !lex.double {
			if strings.IndexByte("<>`$()\\", c) >= 0 {
				return true
			}
		} else if lex.double {
			if c == '`' {
				return true
			}
			if c == '$' && i+1 < len(owning) {
				if owning[i+1] == '(' || owning[i+1] == '[' {
					return true
				}
				if owning[i+1] == '{' {
					if end, ok := isSimpleBracedVarRef(owning, i); ok {
						i = end
						continue
					}
					return true
				}
			}
			if c == '\\' && i+1 < len(owning) && owning[i+1] == '\n' {
				return true
			}
		}
		i += lex.advance(owning, i)
	}
	return lex.single || lex.double || len(lex.frames) > 0
}

// parseHeredocOperator parses `<<[-]WORD` at cmd[i:] and returns the
// delimiter and the index just past the delimiter word.
func parseHeredocOperator(cmd string, i int) (pendingHeredoc, int, bool) {
	var h pendingHeredoc
	j := i + 2
	if j < len(cmd) && cmd[j] == '-' {
		h.stripTab = true
		j++
	}
	for j < len(cmd) && (cmd[j] == ' ' || cmd[j] == '\t') {
		j++
	}
	var word strings.Builder
	start := j
	for j < len(cmd) {
		c := cmd[j]
		switch {
		case c == '\'':
			k := strings.IndexByte(cmd[j+1:], '\'')
			if k < 0 || strings.ContainsRune(cmd[j+1:j+1+k], '\n') {
				return h, 0, false
			}
			word.WriteString(cmd[j+1 : j+1+k])
			h.quoted = true
			j += k + 2
			continue
		case c == '"':
			k := strings.IndexByte(cmd[j+1:], '"')
			if k < 0 || strings.ContainsAny(cmd[j+1:j+1+k], "\\\n") {
				// Backslash escapes inside double-quoted delimiters (e.g.
				// <<"\\"A) and multiline delimiters differ from raw slices;
				// fail closed rather than risk a delimiter mismatch.
				return h, 0, false
			}
			word.WriteString(cmd[j+1 : j+1+k])
			h.quoted = true
			j += k + 2
			continue
		case c == '\\':
			if j+1 >= len(cmd) || cmd[j+1] == '\n' {
				// Line continuation inside the delimiter (e.g. <<'E'\\\nOF)
				// is removed by the shell before delimiter matching; fail closed.
				return h, 0, false
			}
			word.WriteByte(cmd[j+1])
			h.quoted = true
			j += 2
			continue
		case c == '$' && j+1 < len(cmd) && (cmd[j+1] == '\'' || cmd[j+1] == '(' || cmd[j+1] == '"'):
			return h, 0, false
		case c == '`':
			return h, 0, false
		case strings.IndexByte(" \t\n;|&<>()", c) >= 0:
		default:
			word.WriteByte(c)
			j++
			continue
		}
		break
	}
	if j == start || word.Len() == 0 {
		return h, 0, false
	}
	h.delim = word.String()
	return h, j, true
}

// heredocRecipientIsData reports whether the command owning the operator
// only consumes the body as data. segment is the text of the simple command
// before the operator, line the text of the whole line before it, and rest
// the remainder of the input after the delimiter word.
func heredocRecipientIsData(segment, line, rest string) bool {
	if strings.Contains(line, ">(") || strings.Contains(line, "<(") {
		return false
	}
	// Find the first unquoted newline ending the operator line. If a quoted
	// newline appears on the operator line (e.g. `cat <<'EOF' '\n' - | sh`),
	// fail closed rather than truncating before a trailing pipe.
	var lex shellLex
	lineEnd := len(rest)
	for i := 0; i < len(rest); {
		c := rest[i]
		if c == '\n' {
			if lex.single || lex.double {
				return false
			}
			lineEnd = i
			break
		}
		i += lex.advance(rest, i)
	}
	rest = rest[:lineEnd]
	// If the operator line ends with a backslash continuation, a pipe or
	// redirection may follow on the next line (e.g. `cat <<EOF \\\n| sh`):
	// fail closed so the heredoc body remains classified.
	if strings.HasSuffix(rest, "\\") {
		return false
	}
	if strings.ContainsAny(rest, "|(`") || strings.Contains(rest, "$(") {
		return false
	}
	words := tokenize(segment)
	k := 0
	for k < len(words) && isAssignment(words[k]) {
		k++
	}
	return k < len(words) && heredocDataConsumers[words[k]]
}

// heredocHasContinuationExpansionConflict reports whether an unquoted heredoc
// body combines `\<newline>` continuations with active substitutions, split
// `$\\\n` openers, or mutating/multiline `${...}` expansions (single-line
// read-only expansions such as `${VERSION}` or `${PORT:-8080}` on another
// line, as in Dockerfiles, are safe).
func heredocHasContinuationExpansionConflict(rawBody string) bool {
	if !strings.Contains(rawBody, "\\\n") {
		return false
	}
	if strings.Contains(rawBody, "$(") || strings.Contains(rawBody, "`") ||
		strings.Contains(rawBody, "$[") || strings.Contains(rawBody, "$\\\n") {
		return true
	}
	for pos := 0; pos < len(rawBody); {
		idx := strings.Index(rawBody[pos:], "${")
		if idx < 0 {
			return false
		}
		idx += pos
		if end, ok := isSimpleBracedVarRef(rawBody, idx); ok {
			pos = end
			continue
		}
		// Allow single-line read-only braced parameter reads (`${PORT:-8080}`,
		// `${VAR-default}`, `${VAR%/*}`) containing no newline, continuation,
		// nested expansion, assignment `=`, or `@` transformation.
		j := idx + 2
		depth := 1
		safe := true
		for j < len(rawBody) && depth > 0 {
			c := rawBody[j]
			if c == '\n' || c == '\\' || c == '`' || c == '=' || c == '@' {
				safe = false
				break
			}
			if c == '$' && j+1 < len(rawBody) && (rawBody[j+1] == '(' || rawBody[j+1] == '[' || rawBody[j+1] == '{') {
				safe = false
				break
			}
			if c == '}' {
				depth--
				j++
				break
			}
			j++
		}
		if !safe || depth != 0 {
			return true
		}
		pos = j
	}
	return false
}

// readHeredocBodies consumes one body per pending operator starting at
// cmd[i:]. It returns the command/backtick substitution spans found in
// unquoted-delimiter bodies and the index just past the last terminator line.
func readHeredocBodies(cmd string, i int, pending []pendingHeredoc) ([]string, int, bool) {
	var spans []string
	for _, h := range pending {
		found := false
		bodyStart := i
		for i <= len(cmd) {
			end := strings.IndexByte(cmd[i:], '\n')
			line := ""
			next := len(cmd)
			if end >= 0 {
				line = cmd[i : i+end]
				next = i + end + 1
			} else {
				line = cmd[i:]
			}
			if h.stripTab {
				line = strings.TrimLeft(line, "\t")
			}
			if line == h.delim {
				found = true
				if !h.quoted {
					rawBody := cmd[bodyStart:i]
					if heredocHasContinuationExpansionConflict(rawBody) {
						// Line continuations inside unquoted heredocs interact
						// differently with `#` comments inside `$(...)` or split
						// expansion openers; fail closed so joinLineContinuations
						// and stripComments handle the body intact.
						return nil, 0, false
					}
					body := stripHeredocLineContinuations(rawBody)
					s, ok := heredocSubstitutionSpans(body)
					if !ok {
						return nil, 0, false
					}
					spans = append(spans, s...)
				}
				i = next
				break
			}
			if end < 0 {
				break
			}
			i = next
		}
		if !found {
			return nil, 0, false
		}
	}
	return spans, i, true
}

// stripHeredocLineContinuations deletes unescaped `\<newline>` pairs from an
// unquoted here-document body while preserving escaped backslashes (`\\`).
func stripHeredocLineContinuations(body string) string {
	if !strings.Contains(body, "\\\n") {
		return body
	}
	var out strings.Builder
	out.Grow(len(body))
	for i := 0; i < len(body); {
		if body[i] == '\\' && i+1 < len(body) {
			if body[i+1] == '\n' {
				i += 2
				continue
			}
			out.WriteString(body[i : i+2])
			i += 2
			continue
		}
		out.WriteByte(body[i])
		i++
	}
	return out.String()
}

const maxParenDepth = 64

// findMatchingParen finds the index of the `)` closing a `$(`, `<(`, or `>(`
// whose body begins at s[start:]. It tracks single quotes, ANSI-C $'...'
// quotes, double quotes, backslash escapes, comments, backticks, `${...}`
// parameter expansions, nested substitutions and parentheses, and
// `case ... in pattern) ... ;; esac` arms so quoted, escaped, parameter,
// or pattern-ending `)` characters never close the substitution early.
func findMatchingParen(s string, start int, budget *int) (int, bool) {
	return findMatchingParenRec(s, start, budget, 0, false)
}

func findMatchingParenWithDash(s string, start int, budget *int, dash bool) (int, bool) {
	return findMatchingParenRec(s, start, budget, 0, dash)
}

// skipParamExpansion finds the `}` closing a `${...}` parameter expansion
// whose body begins at s[start:]. inDoubleOuter reports whether the `${...}`
// itself appears inside double quotes. It fails closed (exhausting budget) on
// unclosed expansions, depth overflow, or bash-vs-POSIX single-quote ambiguity
// inside `"${...}"`.
func skipParamExpansion(s string, start int, budget *int, recDepth int, inDoubleOuter bool) (int, bool) {
	return skipParamExpansionMode(s, start, budget, recDepth, inDoubleOuter, false, false)
}

func skipParamExpansionMode(s string, start int, budget *int, recDepth int, inDoubleOuter, literalSingle, dash bool) (int, bool) {
	if recDepth > maxParenDepth {
		if budget != nil {
			*budget = -1
		}
		return 0, false
	}
	inSingle := false
	inANSI := false
	inDouble := false
	inBacktick := false
	j := start
	for j < len(s) {
		if budget != nil {
			*budget--
			if *budget < 0 {
				return 0, false
			}
		}
		c := s[j]
		if inSingle {
			if inANSI && c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '\'' {
				inSingle, inANSI = false, false
			}
			j++
			continue
		}
		if inBacktick {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '`' {
				inBacktick = false
			}
			j++
			continue
		}
		if inDouble {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '"' {
				inDouble = false
				j++
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '(' {
				inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1, dash)
				if !ok {
					if budget != nil {
						*budget = -1
					}
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '{' {
				inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, true, literalSingle, dash)
				if !ok {
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '`' {
				inBacktick = true
			}
			j++
			continue
		}

		// Outside nested quotes inside `${...}`.
		if c == '\\' && j+1 < len(s) {
			j += 2
			continue
		}
		if c == '}' {
			return j, true
		}
		if c == '"' {
			inDouble = true
			j++
			continue
		}
		if c == '`' {
			inBacktick = true
			j++
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '(' {
			inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1, dash)
			if !ok {
				if budget != nil {
					*budget = -1
				}
				return 0, false
			}
			j = inner + 1
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '{' {
			inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, inDoubleOuter, literalSingle, dash)
			if !ok {
				return 0, false
			}
			j = inner + 1
			continue
		}
		if literalSingle {
			// In POSIX sh/dash arithmetic `$(( ... ))`, single quotes inside
			// `${...}` are literal, so `}` closes `${...}` directly.
			j++
			continue
		}
		if !inDoubleOuter {
			if c == '\'' {
				inSingle = true
				j++
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '\'' {
				inSingle, inANSI = true, true
				j += 2
				continue
			}
		} else if c == '\'' {
			// Bash treats `'` inside `"${...}"` as quoting `}` while POSIX sh
			// (dash) treats it as literal. Allow harmless literal pairs like
			// `"${x:-'hello'}"` where both shells agree on the closing `}`,
			// and fail closed if the span is unclosed or contains syntax bytes.
			k := j + 1
			for k < len(s) && s[k] != '\'' {
				if budget != nil {
					*budget--
					if *budget < 0 {
						return 0, false
					}
				}
				if strings.IndexByte("}\")$`\\\n", s[k]) >= 0 {
					if budget != nil {
						*budget = -1
					}
					return 0, false
				}
				k++
			}
			if k >= len(s) {
				if budget != nil {
					*budget = -1
				}
				return 0, false
			}
			j = k + 1
			continue
		}
		j++
	}
	if budget != nil {
		*budget = -1
	}
	return 0, false
}

// isArithmeticDoubleParen checks whether s[start:] (immediately after the
// second `(` of `$((` or `((`) is a balanced arithmetic expression closing
// with `))`. It rejects unquoted `;`/`\n` at top level (unless allowSemicolon
// is true for `for ((...))`) and rejects adjacent whitespace-separated operands
// (such as `case a` or `(true) esac`) so nested subshells like
// `(((case a in a) (true) esac)))` are parsed as normal subshells instead.
func isArithmeticDoubleParen(s string, start int, budget *int, recDepth int, allowSemicolon, dash bool) (int, bool) {
	if recDepth > maxParenDepth {
		if budget != nil {
			*budget = -1
		}
		return 0, false
	}
	depth := 1
	inSingle := false
	inANSI := false
	inDouble := false
	inBacktick := false
	inWord := false
	lastWasOperand := false
	j := start
	for j < len(s) {
		if budget != nil {
			*budget--
			if *budget < 0 {
				return 0, false
			}
		}
		c := s[j]
		if inSingle {
			if inANSI && c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '\'' {
				inSingle, inANSI = false, false
				lastWasOperand = true
			}
			j++
			continue
		}
		if inBacktick {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '`' {
				inBacktick = false
				lastWasOperand = true
			}
			j++
			continue
		}
		if inDouble {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '"' {
				inDouble = false
				lastWasOperand = true
				j++
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '(' {
				inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1, dash)
				if !ok {
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '{' {
				inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, true, dash, dash)
				if !ok {
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '`' {
				inBacktick = true
			}
			j++
			continue
		}
		if c == ' ' || c == '\t' {
			if inWord {
				inWord = false
				lastWasOperand = true
			}
			j++
			continue
		}
		if c == '\\' && j+1 < len(s) {
			j += 2
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '(' {
			if !inWord && lastWasOperand {
				return 0, false
			}
			inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1, dash)
			if !ok {
				return 0, false
			}
			inWord = true
			j = inner + 1
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '{' {
			if !inWord && lastWasOperand {
				return 0, false
			}
			inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, dash, dash, dash)
			if !ok {
				return 0, false
			}
			inWord = true
			j = inner + 1
			continue
		}
		if c == '\'' {
			if dash {
				// In POSIX sh/dash, bare `'` inside `$(( ... ))` does not open
				// a quoted span; `))` closes the arithmetic expression directly.
				j++
				continue
			}
			if !inWord && lastWasOperand {
				return 0, false
			}
			inWord = false
			inSingle = true
			j++
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '\'' {
			if !inWord && lastWasOperand {
				return 0, false
			}
			inWord = false
			inSingle, inANSI = true, true
			j += 2
			continue
		}
		if c == '"' {
			if dash {
				j++
				continue
			}
			if !inWord && lastWasOperand {
				return 0, false
			}
			inWord = false
			inDouble = true
			j++
			continue
		}
		if c == '`' {
			if !inWord && lastWasOperand {
				return 0, false
			}
			inWord = false
			inBacktick = true
			j++
			continue
		}
		if (c == ';' || c == '\n') && depth == 1 && !allowSemicolon {
			return 0, false
		}
		if c == '(' {
			if inWord || lastWasOperand {
				// Arithmetic does not have function calls `f(...)` or adjacent
				// `(a) (b)` without an operator.
				return 0, false
			}
			depth++
			lastWasOperand = false
			j++
			continue
		}
		if c == ')' {
			inWord = false
			depth--
			if depth == 0 {
				if j+1 < len(s) && s[j+1] == ')' {
					return j + 1, true
				}
				return 0, false
			}
			lastWasOperand = true
			j++
			continue
		}
		if strings.IndexByte("+-*/%<>=!&|^~?:,;[", c) >= 0 {
			inWord = false
			lastWasOperand = false
			j++
			continue
		}
		if c == ']' {
			inWord = false
			lastWasOperand = true
			j++
			continue
		}
		// Identifier/number/word byte.
		if !inWord && lastWasOperand {
			return 0, false
		}
		inWord = true
		j++
	}
	return 0, false
}

func findMatchingParenRec(s string, start int, budget *int, recDepth int, dash bool) (int, bool) {
	if recDepth > maxParenDepth {
		if budget != nil {
			*budget = -1
		}
		return 0, false
	}
	// If invoked directly on an arithmetic expansion `$(( ... ))` (from
	// top-level, double-quoted, `${...}`, or heredoc callers), match the
	// closing `))` via arithmetic scanning so `<<` (left shift) and variable
	// names like `case`/`in` do not fail closed or desync.
	if start >= 2 && s[start-2] == '$' && s[start-1] == '(' && start < len(s) && s[start] == '(' {
		if end, ok := isArithmeticDoubleParen(s, start+1, budget, recDepth+1, false, dash); ok {
			return end, true
		}
		if budget != nil && *budget < 0 {
			return 0, false
		}
	}
	const (
		casePatternStart = iota // immediately after `in`, `;;`, `;&`, `;;&` (empty `esac` allowed)
		casePatternCont         // inside a pattern list (after a token or `|`; `esac` is data)
		caseBody                // after `)` (inside arm commands; `esac` closes case)
	)
	type caseState struct {
		depth int
		state int
	}
	const (
		caseHeaderNone = iota
		caseHeaderWaitWord
		caseHeaderWaitIn
	)
	type parenFrame struct {
		hadToken             bool
		isSubst              bool
		inDataParen          bool
		savedCaseHeader      int
		savedCaseSawToken    bool
		savedInDoubleBracket bool
	}
	depth := 1
	inSingle := false
	inANSI := false
	inDouble := false
	inBacktick := false
	inDoubleBracket := false
	var cases []caseState
	var parenStack []parenFrame
	wordStart := -1
	wordGlued := false // current token contains quotes/escapes/expansions
	wordPos := true    // true when the next word is at command/separator position
	allowEsac := false // true right after compound closers (`}`, `fi`, `done`, `]]`, `)`)
	caseHeader := caseHeaderNone
	caseHeaderSawToken := false
	afterTime := false
	afterFunc := false
	afterCoproc := false
	afterFor := false

	inDataParen := func() bool {
		return len(parenStack) > 0 && parenStack[len(parenStack)-1].inDataParen
	}

	markParenToken := func() {
		if len(parenStack) > 0 {
			parenStack[len(parenStack)-1].hadToken = true
		}
	}

	markPatternToken := func() {
		if len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state == casePatternStart {
			cases[len(cases)-1].state = casePatternCont
		}
	}

	flushWord := func(end int) {
		if wordStart < 0 {
			if caseHeader == caseHeaderWaitWord && caseHeaderSawToken {
				caseHeader = caseHeaderWaitIn
				caseHeaderSawToken = false
			}
			if wordGlued {
				wordGlued = false
				allowEsac = false
				if afterCoproc || afterFunc {
					wordPos = true
				} else {
					wordPos = false
				}
				afterTime = false
				afterFunc = false
				afterCoproc = false
				afterFor = false
			}
			return
		}
		w := s[wordStart:end]
		gluedWord := wordGlued
		wordStart = -1
		wordGlued = false

		if inDataParen() {
			allowEsac = false
			wordPos = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			return
		}
		if inDoubleBracket {
			if !gluedWord && w == "]]" {
				inDoubleBracket = false
				allowEsac = true
			} else {
				allowEsac = false
			}
			wordPos = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			return
		}

		if caseHeader == caseHeaderWaitWord {
			caseHeader = caseHeaderWaitIn
			caseHeaderSawToken = false
			wordPos = false
			allowEsac = false
			return
		}
		if caseHeader == caseHeaderWaitIn {
			if !gluedWord && w == "in" {
				caseHeader = caseHeaderNone
				cases = append(cases, caseState{depth: depth, state: casePatternStart})
				wordPos = true
			}
			allowEsac = false
			return
		}
		if len(cases) > 0 && cases[len(cases)-1].depth == depth {
			st := cases[len(cases)-1].state
			if !gluedWord && w == "esac" && (st == casePatternStart || (st == caseBody && (wordPos || allowEsac))) {
				cases = cases[:len(cases)-1]
				wordPos = false
				allowEsac = true
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				return
			}
			if st == casePatternStart {
				cases[len(cases)-1].state = casePatternCont
				wordPos = false
				allowEsac = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				return
			}
			if st == casePatternCont {
				wordPos = false
				allowEsac = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				return
			}
		}
		wasAllowEsac := allowEsac
		allowEsac = false
		if afterFunc {
			afterFunc = false
			wordPos = true
			return
		}
		if afterTime && !gluedWord && strings.HasPrefix(w, "-") && len(w) > 1 {
			if w == "--" {
				afterTime = false
			}
			wordPos = true
			return
		}
		wasCoproc := afterCoproc
		afterTime, afterCoproc, afterFor = false, false, false
		if !gluedWord && (wordPos || wasAllowEsac) {
			switch w {
			case "}", "fi", "done":
				wordPos = false
				allowEsac = true
				return
			}
		}
		if wordPos && !gluedWord {
			switch w {
			case "case":
				caseHeader = caseHeaderWaitWord
				caseHeaderSawToken = false
				wordPos = false
				return
			case "[[":
				inDoubleBracket = true
				wordPos = false
				return
			case "if", "then", "elif", "else", "while", "until", "do", "!":
				wordPos = true
				return
			case "time":
				wordPos = true
				afterTime = true
				return
			case "coproc":
				wordPos = true
				afterCoproc = true
				return
			case "function":
				wordPos = false
				afterFunc = true
				return
			case "for":
				wordPos = false
				afterFor = true
				return
			}
		}
		if wasCoproc {
			// `coproc NAME compound_cmd`: optional identifier before the command.
			wordPos = true
			return
		}
		wordPos = false
	}

	j := start
	for j < len(s) && depth > 0 {
		if budget != nil {
			*budget--
			if *budget < 0 {
				return 0, false
			}
		}
		c := s[j]
		if inSingle {
			if inANSI && c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '\'' {
				inSingle, inANSI = false, false
			}
			j++
			continue
		}
		if inBacktick {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '`' {
				inBacktick = false
			}
			j++
			continue
		}
		if inDouble {
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == '"' {
				inDouble = false
				j++
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '(' {
				// Nested $(...) inside double quotes restarts quoting.
				inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1, dash)
				if !ok {
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '$' && j+1 < len(s) && s[j+1] == '{' {
				inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, true, false, dash)
				if !ok {
					return 0, false
				}
				j = inner + 1
				continue
			}
			if c == '`' {
				inBacktick = true
			}
			j++
			continue
		}

		// Outside quotes.
		if c == '\\' && j+1 < len(s) {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			j += 2
			continue
		}
		if c == '#' && wordStart < 0 && !wordGlued && !inDataParen() && !inDoubleBracket {
			if nl := strings.IndexByte(s[j:], '\n'); nl >= 0 {
				if budget != nil {
					*budget -= nl
					if *budget < 0 {
						return 0, false
					}
				}
				j += nl + 1
				wordPos = true
				allowEsac = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				continue
			}
			if budget != nil {
				*budget -= len(s) - j
				if *budget < 0 {
					return 0, false
				}
			}
			return 0, false
		}
		// An unconsumed heredoc inside $(...) may contain `)` in its body;
		// fail closed rather than closing $(...) on body text.
		if c == '<' && j+1 < len(s) && s[j+1] == '<' && (j+2 >= len(s) || s[j+2] != '<') && !inDataParen() {
			if budget != nil {
				*budget = -1
			}
			return 0, false
		}
		// Nested unquoted command/process substitution (and arithmetic `$((`):
		// track iteratively on parenStack (saving outer case/bracket state) so
		// deeply nested substitutions do not exhaust recursion depth while
		// staying isolated from outer case patterns and headers.
		if (c == '$' || c == '<' || c == '>') && j+1 < len(s) && s[j+1] == '(' {
			wordStart = -1
			wordGlued = false
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			if c == '$' && j+2 < len(s) && s[j+2] == '(' {
				if end, ok := isArithmeticDoubleParen(s, j+3, budget, recDepth+1, false, dash); ok {
					wordGlued = true
					wordPos = false
					j = end + 1
					continue
				}
				if budget != nil && *budget < 0 {
					return 0, false
				}
			}
			depth++
			parenStack = append(parenStack, parenFrame{
				hadToken:             true,
				isSubst:              true,
				inDataParen:          false,
				savedCaseHeader:      caseHeader,
				savedCaseSawToken:    caseHeaderSawToken,
				savedInDoubleBracket: inDoubleBracket,
			})
			caseHeader = caseHeaderNone
			caseHeaderSawToken = false
			inDoubleBracket = false
			wordPos = true
			j += 2
			continue
		}
		// Redirection operators (`<`, `>`) delimit the preceding word so
		// `esac</dev/null` and `]]>/dev/null` still close `case` and `[[`.
		if c == '<' || c == '>' {
			flushWord(j)
			if !inDataParen() && !inDoubleBracket {
				allowEsac = false
				wordPos = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			}
			markParenToken()
			j++
			continue
		}
		// Parameter expansion `${...}`: an unquoted `)` inside `${x:-)}`
		// is data inside the expansion, not the closer of `$(...)`.
		if c == '$' && j+1 < len(s) && s[j+1] == '{' {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			inner, ok := skipParamExpansionMode(s, j+2, budget, recDepth+1, false, false, dash)
			if !ok {
				return 0, false
			}
			j = inner + 1
			continue
		}
		if c == '\'' {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFor = false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			inSingle = true
			j++
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '\'' {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFor = false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			inSingle, inANSI = true, true
			j += 2
			continue
		}
		if c == '"' {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFor = false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			inDouble = true
			j++
			continue
		}
		if c == '`' {
			wordStart = -1
			wordGlued = true
			wordPos = false
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			if caseHeader == caseHeaderWaitWord {
				caseHeaderSawToken = true
			}
			markPatternToken()
			markParenToken()
			inBacktick = true
			j++
			continue
		}
		if c == '{' && !inDataParen() && !inDoubleBracket && wordStart < 0 && !wordGlued && wordPos &&
			(j+1 == len(s) || strings.IndexByte(" \t\n;&|", s[j+1]) >= 0) {
			wordPos = true
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			markParenToken()
			j++
			continue
		}
		if c == '(' {
			isArrayAssign := j > start && s[j-1] == '=' && (wordStart >= 0 || wordGlued)
			flushWord(j)
			wasFor := afterFor
			// In a case pattern, an optional leading `(` is valid only at the
			// start of a pattern clause (`casePatternStart`), not after an
			// extglob prefix like `@(` or `!(`, and does not open a subshell.
			if !inDataParen() && !inDoubleBracket && len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state == casePatternStart {
				cases[len(cases)-1].state = casePatternCont
				markParenToken()
				j++
				continue
			}
			markParenToken()
			parentData := inDataParen()
			frameData := parentData || inDoubleBracket || isArrayAssign
			if !frameData && j+1 < len(s) && s[j+1] == '(' {
				// `(( ... ))` (arithmetic command or `for ((...))`): only skip
				// as arithmetic when it actually closes with `))` without
				// top-level `;` (unless `for ((...))`). Nested subshells such
				// as `((case a in a) : ;; esac) )` or `(((true); ...))` fall
				// through and parse as ordinary subshells.
				if end, ok := isArithmeticDoubleParen(s, j+2, budget, recDepth+1, wasFor, dash); ok {
					wordPos = wasFor
					allowEsac = !wasFor
					afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
					j = end + 1
					continue
				}
				if budget != nil && *budget < 0 {
					return 0, false
				}
			}
			depth++
			parenStack = append(parenStack, parenFrame{
				hadToken:             frameData,
				inDataParen:          frameData,
				savedCaseHeader:      caseHeader,
				savedCaseSawToken:    caseHeaderSawToken,
				savedInDoubleBracket: inDoubleBracket,
			})
			caseHeader = caseHeaderNone
			caseHeaderSawToken = false
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			wordPos = !frameData
			j++
			continue
		}
		if c == ')' {
			flushWord(j)
			if !inDataParen() && !inDoubleBracket && len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state != caseBody {
				cases[len(cases)-1].state = caseBody
				wordPos = true
				allowEsac = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				j++
				continue
			}
			depth--
			for len(cases) > 0 && cases[len(cases)-1].depth > depth {
				cases = cases[:len(cases)-1]
			}
			if depth == 0 {
				return j, true
			}
			var frame parenFrame
			if len(parenStack) > 0 {
				frame = parenStack[len(parenStack)-1]
				parenStack = parenStack[:len(parenStack)-1]
			}
			caseHeader = frame.savedCaseHeader
			caseHeaderSawToken = frame.savedCaseSawToken
			inDoubleBracket = frame.savedInDoubleBracket
			wordGlued = frame.isSubst
			// Empty `()` (e.g. `f() case ...`) allows a compound keyword
			// immediately after `)` with no separator.
			wordPos = !frame.hadToken
			allowEsac = !frame.isSubst && !frame.inDataParen && !inDoubleBracket && !inDataParen()
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			j++
			continue
		}
		if c == ';' || c == '&' || c == '|' || c == '\n' {
			flushWord(j)
			if inDataParen() || inDoubleBracket {
				markParenToken()
				j++
				continue
			}
			if c == '|' && len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state != caseBody {
				// `|` separates alternatives inside a case pattern, so
				// a following `esac` is still a pattern word, not the closer.
				cases[len(cases)-1].state = casePatternCont
				wordPos = false
				allowEsac = false
				markParenToken()
				j++
				continue
			}
			if c == ';' && j+1 < len(s) && (s[j+1] == ';' || s[j+1] == '&') {
				if len(cases) > 0 && cases[len(cases)-1].depth == depth {
					cases[len(cases)-1].state = casePatternStart
				}
				j += 2
				if j < len(s) && s[j] == '&' {
					j++
				}
				wordPos = true
				allowEsac = false
				afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
				markParenToken()
				continue
			}
			wordPos = true
			allowEsac = false
			afterTime, afterFunc, afterCoproc, afterFor = false, false, false, false
			markParenToken()
			j++
			continue
		}
		if c == ' ' || c == '\t' {
			flushWord(j)
			j++
			continue
		}
		if wordStart < 0 && !wordGlued {
			wordStart = j
		}
		if caseHeader == caseHeaderWaitWord {
			caseHeaderSawToken = true
		}
		markParenToken()
		j++
	}
	return 0, false
}

// heredocSubstitutionSpans returns the $(…), side-effecting/arithmetic ${…},
// and `…` spans of an unquoted here-document body.
func heredocSubstitutionSpans(body string) ([]string, bool) {
	var spans []string
	budget := 8*len(body) + 4096
	for i := 0; i < len(body); {
		switch {
		case body[i] == '\\' && i+1 < len(body):
			i += 2
		case body[i] == '$' && i+1 < len(body) && body[i+1] == '(':
			end, ok := findMatchingParen(body, i+2, &budget)
			if !ok {
				return nil, false
			}
			spans = append(spans, body[i:end+1])
			i = end + 1
		case body[i] == '$' && i+1 < len(body) && body[i+1] == '{':
			end, ok := skipParamExpansion(body, i+2, &budget, 0, true)
			if !ok {
				return nil, false
			}
			span := body[i : end+1]
			if heredocParamSpanNeedsEmit(span) {
				if strings.ContainsAny(span, " \t\n\r|;&<>") {
					if strings.Contains(span, "\"") {
						return nil, false
					}
					span = "\"" + span + "\""
				}
				spans = append(spans, span)
			}
			i = end + 1
		case body[i] == '`':
			j := i + 1
			for j < len(body) && body[j] != '`' {
				if body[j] == '\\' && j+1 < len(body) {
					j++
				}
				j++
			}
			if j >= len(body) {
				return nil, false
			}
			spans = append(spans, body[i:j+1])
			i = j + 1
		default:
			i++
		}
	}
	return spans, true
}

// heredocParamSpanNeedsEmit reports whether a `${...}` span (or any nested
// `${...}` inside it) from an unquoted heredoc can mutate shell state
// (`:=` / `=`), run nested substitutions (`$(...)` / “ `...` “), or
// evaluate arithmetic (`[...]` / `${s:off:len}`). Pure default reads such as
// `${TITLE:-foo | bar}` need not be re-emitted.
func heredocParamSpanNeedsEmit(span string) bool {
	if len(span) < 4 || !strings.HasPrefix(span, "${") || !strings.HasSuffix(span, "}") {
		return false
	}
	if strings.Contains(span, "$(") || strings.Contains(span, "`") || strings.Contains(span, "[") {
		return true
	}
	for i := 0; i+3 < len(span); i++ {
		if span[i] != '$' || span[i+1] != '{' {
			continue
		}
		k := i + 2
		if k < len(span)-1 && (span[k] == '#' || span[k] == '!') {
			k++
		}
		nameStart := k
		for k < len(span)-1 && isShellVarByte(span[k]) {
			k++
		}
		if k == nameStart || k >= len(span)-1 {
			continue
		}
		switch span[k] {
		case '=':
			return true
		case ':':
			if k+1 >= len(span)-1 {
				continue
			}
			next := span[k+1]
			if next == '=' {
				return true
			}
			// `${var:offset:len}` evaluates offset/len arithmetically, unlike
			// `:-`, `:?`, `:+`.
			if next != '-' && next != '?' && next != '+' {
				return true
			}
		}
	}
	return false
}

// ── ANSI-C quoting ─────────────────────────────────────────────────────

// decodeANSIC rewrites $'...' ANSI-C quoted strings to their literal value,
// so `$'\x72\x6d' -rf /` and `$'\162m'` reduce to `rm`. Without this an
// attacker hides a command name in hex/octal escapes the tokenizer can't see.
//
// A `$'` is an opener only outside single quotes, double quotes and
// comments, so `'$'` is left alone. A decoded value containing a quote,
// space, `;`, newline or other syntax is emitted as a single-quoted literal:
// in the shell it is data and must not become syntax in the rewritten text.
func decodeANSIC(cmd string) string {
	if !strings.Contains(cmd, "$'") {
		return cmd
	}
	const maxKwLen = 8 // longest entry in isShellStructuralKeyword ("function")
	isDelim := func(b byte) bool {
		return strings.IndexByte(" \t\n\r;|&()<>'\"$`\\", b) >= 0
	}
	out := make([]byte, 0, len(cmd)+8)
	var lex shellLex
	for i := 0; i < len(cmd); {
		if !lex.single && !lex.double && cmd[i] == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
			if word, end, ok := decodeANSICWord(cmd, i+2); ok {
				q := quoteDecodedWord(word)
				if q == word && len(word) <= maxKwLen {
					// If glued onto adjacent unquoted bytes to form a structural
					// keyword (`$'f'i`, `f$'i'`, `$''esac`, `$'\0'fi`), quote it
					// so findMatchingParenRec and tokenizeMarkedFull keep it data.
					// Bound lookaround to maxKwLen bytes for O(N) worst-case time.
					rem := maxKwLen - len(word)
					preStart := len(out)
					preLimit := len(out) - rem
					if preLimit < 0 {
						preLimit = 0
					}
					for preStart > preLimit && !isDelim(out[preStart-1]) {
						preStart--
					}
					tooLong := preStart > 0 && !isDelim(out[preStart-1])
					if !tooLong {
						rem -= len(out) - preStart
						sufEnd := end
						sufLimit := end + rem
						if sufLimit > len(cmd) {
							sufLimit = len(cmd)
						}
						for sufEnd < sufLimit && !isDelim(cmd[sufEnd]) {
							sufEnd++
						}
						if sufEnd < len(cmd) && !isDelim(cmd[sufEnd]) {
							tooLong = true
						}
						if !tooLong && isShellStructuralKeyword(string(out[preStart:])+word+cmd[end:sufEnd]) {
							q = "'" + word + "'"
						}
					}
				}
				out = append(out, q...)
				i = end
				continue
			}
		}
		n := lex.advance(cmd, i)
		out = append(out, cmd[i:i+n]...)
		i += n
	}
	return string(out)
}

// quoteDecodedWord renders a decoded $'…' value so later phases see it as
// one literal word. Plain words (letters, digits and path/option punctuation)
// are emitted bare; anything containing whitespace, a quote, other shell
// syntax, or a shell reserved word is single-quoted, with an embedded quote
// written as an escaped pair.
func quoteDecodedWord(word string) string {
	plain := true
	for i := 0; i < len(word); i++ {
		c := word[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte("_-./:=@%+", c) < 0 {
			plain = false
			break
		}
	}
	if plain && !isShellStructuralKeyword(word) {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// decodeANSICWord decodes the body of a $'…' string starting at cmd[j:] and
// returns the value and the index just past the closing quote. Bash truncates
// an ANSI-C word at the first NUL byte (\x00, \0, \u0000, \c@) while still
// consuming through the closing quote, so we stop recording after a NUL.
func decodeANSICWord(cmd string, j int) (string, int, bool) {
	var body strings.Builder
	truncated := false
	for j < len(cmd) && cmd[j] != '\'' {
		if cmd[j] == '\\' && j+1 < len(cmd) {
			var chunk strings.Builder
			j += decodeEscape(cmd[j:], &chunk)
			if !truncated {
				s := chunk.String()
				if nul := strings.IndexByte(s, 0); nul >= 0 {
					body.WriteString(s[:nul])
					truncated = true
				} else {
					body.WriteString(s)
				}
			}
			continue
		}
		if !truncated {
			if cmd[j] == 0 {
				truncated = true
			} else {
				body.WriteByte(cmd[j])
			}
		}
		j++
	}
	if j >= len(cmd) {
		return "", 0, false
	}
	return body.String(), j + 1, true
}

// decodeEscape decodes one backslash escape at the start of s into b and
// returns how many bytes of s were consumed.
func decodeEscape(s string, b *strings.Builder) int {
	if len(s) < 2 {
		b.WriteByte('\\')
		return 1
	}
	switch s[1] {
	case 'n':
		b.WriteByte('\n')
		return 2
	case 't':
		b.WriteByte('\t')
		return 2
	case 'r':
		b.WriteByte('\r')
		return 2
	case 'a':
		b.WriteByte(7)
		return 2
	case 'b':
		b.WriteByte(8)
		return 2
	case 'e', 'E':
		b.WriteByte(27)
		return 2
	case 'f':
		b.WriteByte(12)
		return 2
	case 'v':
		b.WriteByte(11)
		return 2
	case '\\', '\'', '"':
		b.WriteByte(s[1])
		return 2
	case 'c': // \cX control character (\c\\ is 4 bytes in bash -> 0x1c)
		if len(s) >= 3 {
			if s[2] == '\\' && len(s) >= 4 && s[3] == '\\' {
				b.WriteByte('\\' & 0x1f)
				return 4
			}
			if s[2] == '?' {
				b.WriteByte(0x7f)
			} else {
				b.WriteByte(s[2] & 0x1f)
			}
			return 3
		}
	case 'x': // \xH or \xHH
		if end := hexRun(s, 2, 2); end > 2 {
			v, _ := strconv.ParseUint(s[2:end], 16, 8)
			b.WriteByte(byte(v))
			return end
		}
	case 'u', 'U': // \uHHHH / \UHHHHHHHH
		limit := 4
		if s[1] == 'U' {
			limit = 8
		}
		if end := hexRun(s, 2, limit); end > 2 {
			if v, err := strconv.ParseUint(s[2:end], 16, 32); err == nil && v <= 0x10FFFF {
				b.WriteRune(rune(v))
				return end
			}
		}
	default:
		if s[1] >= '0' && s[1] <= '7' { // \NNN octal (1–3 digits, like bash)
			// end starts after the backslash+first digit; cap at end<4 so at
			// most 3 octal digits (s[1:4]) are consumed. A wider bound would
			// swallow a following literal octal digit and diverge from the
			// shell (bash: $'\1551' → "m1", not one byte).
			end := 2
			for end < len(s) && end < 4 && s[end] >= '0' && s[end] <= '7' {
				end++
			}
			if v, err := strconv.ParseUint(s[1:end], 8, 16); err == nil {
				b.WriteByte(byte(v)) // bash takes octal escapes mod 256 (\400 -> NUL)
				return end
			}
		}
	}
	b.WriteByte(s[1])
	return 2
}

// hexRun returns the index just past up to limit hex digits of s starting at
// from (from itself when there are none).
func hexRun(s string, from, limit int) int {
	end := from
	for end < len(s) && end-from < limit && isHexDigit(s[end]) {
		end++
	}
	return end
}

// ── Brace expansion ────────────────────────────────────────────────────

const (
	maxBraceWords      = 1024      // alternatives produced for a single word
	maxBraceWordBytes  = 64 << 10  // bytes produced for a single word
	maxBraceTotalBytes = 512 << 10 // bytes produced across one command
	maxBraceWork       = 4 << 20   // bytes scanned across one command

	// braceOverflowToken is emitted as its own (unknown) command when a word
	// expands past the caps, so an expansion too large to inspect is denied
	// instead of passing through unexpanded.
	braceOverflowToken = "odek.brace-overflow"
)

type braceBudget struct{ work int }

func isBraceBoundary(c byte) bool {
	return strings.IndexByte(" \t\n\r;|&<>()", c) >= 0
}

// expandBraces approximates brace expansion for the classifier. Each word
// is expanded as the shell would: the text glued before and after a
// {a,b} group is distributed over the alternatives and nested groups are
// expanded to a fixed point, so `/et{c,c}/shadow` is seen as
// `/etc/shadow /etc/shadow` and `{rm,-rf,/}` as `rm -rf /`. Quoted braces,
// ${…} parameter expansions, find's {} and groups without a comma are left
// alone. Sequence groups ({1..3}, {a..e}, {01..10}, {1..10..2}) expand too:
// `/et{c..c}/shadow` is `/etc/shadow`. Output size is capped; see
// braceOverflowToken.
func expandBraces(cmd string) string {
	if !strings.Contains(cmd, "{") || (!strings.Contains(cmd, ",") && !strings.Contains(cmd, "..")) {
		return cmd
	}
	var out strings.Builder
	budget := &braceBudget{}
	overflowed := false
	for i := 0; i < len(cmd); {
		c := cmd[i]
		if isBraceBoundary(c) {
			out.WriteByte(c)
			i++
			continue
		}
		if c == '#' && (i == 0 || isBraceBoundary(cmd[i-1])) {
			j := strings.IndexByte(cmd[i:], '\n')
			if j < 0 {
				j = len(cmd) - i
			}
			out.WriteString(cmd[i : i+j])
			i += j
			continue
		}
		var lex shellLex
		end := i
		for end < len(cmd) && (!lex.top() || !isBraceBoundary(cmd[end])) {
			end += lex.advance(cmd, end)
		}
		word := cmd[i:end]
		i = end
		if !strings.Contains(word, "{") {
			out.WriteString(word)
			continue
		}
		if overflowed || out.Len() >= maxBraceTotalBytes {
			if !overflowed {
				overflowed = true
				out.WriteString(" ; " + braceOverflowToken + " ; ")
			}
			out.WriteString(word)
			continue
		}
		words, ok := braceExpandWord(word, budget)
		if !ok {
			out.WriteString(" ; " + braceOverflowToken + " ; " + word)
			continue
		}
		if len(words) == 1 && words[0] == word {
			out.WriteString(word)
			continue
		}
		expandedBytes := 1
		for _, w := range words {
			if w != "" {
				expandedBytes += len(w) + 3
			}
		}
		if out.Len()+expandedBytes > maxBraceTotalBytes {
			overflowed = true
			out.WriteString(" ; " + braceOverflowToken + " ; " + word)
			continue
		}
		out.WriteString(" ")
		first := true
		for _, w := range words {
			if w == "" {
				continue
			}
			if !first {
				out.WriteByte(' ')
			}
			if isShellStructuralKeyword(w) {
				// Brace expansion runs after reserved-word recognition in bash,
				// so a synthesized keyword is always data, never syntax.
				out.WriteByte('\'')
				out.WriteString(w)
				out.WriteByte('\'')
			} else {
				out.WriteString(w)
			}
			first = false
		}
		out.WriteString(" ")
	}
	return out.String()
}

// braceExpandWord expands every brace group in w. ok is false when the
// expansion exceeds the caps.
func braceExpandWord(w string, b *braceBudget) ([]string, bool) {
	b.work += len(w)
	if b.work > maxBraceWork {
		return nil, false
	}
	start, end, commas, seq := firstBraceGroup(w, b)
	if b.work > maxBraceWork {
		return nil, false
	}
	if start < 0 {
		return []string{w}, true
	}
	pre, post := w[:start], w[end+1:]
	postWords, ok := braceExpandWord(post, b)
	if !ok {
		return nil, false
	}
	alts := seq
	if alts == nil {
		prev := start + 1
		for _, c := range commas {
			alts = append(alts, w[prev:c])
			prev = c + 1
		}
		alts = append(alts, w[prev:end])
	}
	var res []string
	size := 0
	for _, alt := range alts {
		altWords, ok := braceExpandWord(alt, b)
		if !ok {
			return nil, false
		}
		for _, a := range altWords {
			for _, p := range postWords {
				s := pre + a + p
				size += len(s)
				if len(res) >= maxBraceWords || size > maxBraceWordBytes {
					return nil, false
				}
				res = append(res, s)
			}
		}
	}
	return res, true
}

// firstBraceGroup finds the leftmost {…} group in w that the shell would
// expand: an unquoted brace not introducing ${…} whose matching close has
// at least one top-level comma, or whose body is a sequence expression. It
// returns the index of the open brace, the index of its close and the
// indexes of the top-level commas; a sequence group returns its elements
// instead. The open index is -1 when there is no such group.
func firstBraceGroup(w string, b *braceBudget) (int, int, []int, []string) {
	var lex shellLex
	for i := 0; i < len(w); {
		if w[i] == '{' && lex.top() && (i == 0 || w[i-1] != '$') {
			end, commas := matchBrace(w, i)
			if end >= 0 && len(commas) > 0 {
				return i, end, commas, nil
			}
			if end >= 0 {
				if seq := braceSequence(w[i+1 : end]); seq != nil {
					return i, end, nil, seq
				}
			}
			// Each failed match rescans the rest of the word; charge it so
			// a word of unclosed braces cannot cost quadratic time.
			if b.work += len(w) - i; b.work > maxBraceWork {
				return -1, -1, nil, nil
			}
		}
		i += lex.advance(w, i)
	}
	return -1, -1, nil, nil
}

// maxBraceSequenceFull is the largest sequence listed element by element.
// A longer numeric sequence differs between elements only in digits, which
// cannot change how a word classifies, so it is represented by its leading
// elements and its last one.
const (
	maxBraceSequenceFull   = 64
	maxBraceSequenceSample = 32
)

// braceSequence expands the body of a {x..y[..incr]} group: integers
// (zero-padded to a common width when either end has a leading zero) or
// single characters, ascending or descending by |incr|. It returns nil when
// body is not a valid sequence, in which case the shell leaves the braces
// alone.
func braceSequence(body string) []string {
	parts := strings.Split(body, "..")
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	step := 1
	if len(parts) == 3 {
		n, ok := parseBraceInt(parts[2])
		if !ok {
			return nil
		}
		if n < 0 {
			n = -n
		}
		if n == 0 {
			n = 1
		}
		step = n
	}
	from, fromInt := parseBraceInt(parts[0])
	to, toInt := parseBraceInt(parts[1])
	if fromInt && toInt {
		width := 0
		if braceLeadingZero(parts[0]) || braceLeadingZero(parts[1]) {
			width = max(len(parts[0]), len(parts[1]))
		}
		count := (abs(to-from))/step + 1
		var seq []string
		emit := func(n int) {
			if width > 0 {
				seq = append(seq, fmt.Sprintf("%0*d", width, n))
			} else {
				seq = append(seq, strconv.Itoa(n))
			}
		}
		dir := step
		if to < from {
			dir = -step
		}
		if count <= maxBraceSequenceFull {
			for k := 0; k < count; k++ {
				emit(from + k*dir)
			}
			return seq
		}
		for k := 0; k < maxBraceSequenceSample; k++ {
			emit(from + k*dir)
		}
		emit(from + (count-1)*dir)
		return seq
	}
	if fromInt || toInt || len(parts[0]) != 1 || len(parts[1]) != 1 || !braceSequenceChar(parts[0][0]) || !braceSequenceChar(parts[1][0]) {
		return nil
	}
	a, z := int(parts[0][0]), int(parts[1][0])
	dir := step
	if z < a {
		dir = -step
	}
	var seq []string
	for c := a; (dir > 0 && c <= z) || (dir < 0 && c >= z); c += dir {
		seq = append(seq, string(rune(c)))
	}
	return seq
}

func braceSequenceChar(c byte) bool {
	return c > ' ' && c < 0x7f && !strings.ContainsRune("{}\\\"'`$,", rune(c))
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// parseBraceInt parses an optionally signed decimal integer of bounded size.
func parseBraceInt(s string) (int, bool) {
	digits := strings.TrimLeft(s, "+-")
	if len(s)-len(digits) > 1 || digits == "" || len(digits) > 9 {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// braceLeadingZero reports whether the integer text has a leading zero that
// asks for zero-padded output ("01", "-01"; a lone "0" does not).
func braceLeadingZero(s string) bool {
	s = strings.TrimLeft(s, "+-")
	return len(s) > 1 && s[0] == '0'
}

// matchBrace returns the close of the group opened at w[open] and its
// top-level commas, or -1 when the group is never closed.
func matchBrace(w string, open int) (int, []int) {
	var lex shellLex
	var commas []int
	depth := 1
	for i := open + 1; i < len(w); {
		if lex.top() {
			switch w[i] {
			case '{':
				depth++
			case '}':
				depth--
				if depth == 0 {
					return i, commas
				}
			case ',':
				if depth == 1 {
					commas = append(commas, i)
				}
			}
		}
		i += lex.advance(w, i)
	}
	return -1, nil
}
