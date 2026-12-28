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
	single bool // inside '...' or $'...'
	ansi   bool // the single-quote span is an ANSI-C $'...' span (backslash escapes)
	double bool
	frames []lexFrame
	unsure bool // shells do not agree on how to read what is up to here
	glued  int  // the byte before this position is part of a word, whatever it is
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
	return n > 0 && l.frames[n-1].kind == 'a'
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
		case 'a', '[':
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
	if l.inArith() {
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
		if quoted {
			l.unsure = true
		}
		if !l.double {
			l.single = true
		}
	case '"':
		if quoted {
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
			if i+1 < len(s) && s[i+1] == '(' {
				l.push('a')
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
	return dash, dash != cmd
}

// ── Line continuations ─────────────────────────────────────────────────

// joinLineContinuations deletes backslash-newline pairs, which the shell
// removes before tokenising. Inside single quotes and ANSI-C spans the pair
// is data, and inside a comment a backslash does not continue the comment,
// so those are kept. Running first keeps a continued command line from being
// split into two commands by the newline-to-separator rewrite.
func joinLineContinuations(cmd string) string {
	if !strings.Contains(cmd, "\\\n") {
		return cmd
	}
	var out strings.Builder
	var lex shellLex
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
	if !strings.Contains(cmd, "#") {
		return cmd
	}
	var out strings.Builder
	var lex shellLex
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
	segStart := 0
	lineStart := 0
	for i := 0; i < len(cmd); {
		c := cmd[i]
		unquoted := !lex.single && !lex.double
		if unquoted && c == '\n' {
			out.WriteByte('\n')
			i++
			if len(pending) > 0 {
				spans, next, ok := readHeredocBodies(cmd, i, pending)
				if !ok {
					return cmd
				}
				pending = nil
				if len(spans) > 0 {
					out.WriteString("echo " + strings.Join(spans, " ") + "\n")
				}
				i = next
			}
			segStart, lineStart = i, i
			continue
		}
		if unquoted && c == '<' && i+1 < len(cmd) && cmd[i+1] == '<' && !lex.inArith() &&
			(i == 0 || cmd[i-1] != '<') && (i+2 >= len(cmd) || cmd[i+2] != '<') {
			h, end, ok := parseHeredocOperator(cmd, i)
			if ok && heredocRecipientIsData(cmd[segStart:i], cmd[lineStart:i], cmd[end:]) {
				pending = append(pending, h)
				built := out.String()
				trimmed := strings.TrimRight(built, "0123456789")
				if len(trimmed) < len(built) && (trimmed == "" || strings.HasSuffix(trimmed, " ") || strings.HasSuffix(trimmed, "\t")) {
					out.Reset()
					out.WriteString(trimmed)
				}
				i = end
				continue
			}
		}
		frames := len(lex.frames)
		n := lex.advance(cmd, i)
		if unquoted && n == 1 && strings.IndexByte(";|&", c) >= 0 || len(lex.frames) > frames {
			// A separator, or a nested construct ($(, (, `) opening a new
			// command, starts a new simple command.
			segStart = i + n
		}
		out.WriteString(cmd[i : i+n])
		i += n
	}
	if len(pending) > 0 {
		return cmd
	}
	return out.String()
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
		case c == '\'' || c == '"':
			k := strings.IndexByte(cmd[j+1:], c)
			if k < 0 {
				return h, 0, false
			}
			word.WriteString(cmd[j+1 : j+1+k])
			h.quoted = true
			j += k + 2
			continue
		case c == '\\' && j+1 < len(cmd) && cmd[j+1] != '\n':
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
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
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
					// In POSIX/bash, backslash-newline line continuations are
					// removed inside unquoted heredoc bodies before $(...) and
					// variable expansions are recognised.
					body := stripHeredocLineContinuations(cmd[bodyStart:i])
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
// quotes, double quotes, backslash escapes, comments, backticks, nested
// parentheses, and `case ... in pattern) ... ;; esac` arms so quoted, escaped,
// or pattern-ending `)` characters never close the substitution early.
func findMatchingParen(s string, start int, budget *int) (int, bool) {
	return findMatchingParenRec(s, start, budget, 0)
}

func findMatchingParenRec(s string, start int, budget *int, recDepth int) (int, bool) {
	if recDepth > maxParenDepth {
		if budget != nil {
			*budget = -1
		}
		return 0, false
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
	depth := 1
	inSingle := false
	inANSI := false
	inDouble := false
	inBacktick := false
	var cases []caseState
	wordStart := -1
	glued := -1     // the escaped byte before this position is part of a word
	wordPos := true // true when the next word is at command/separator position
	expectCaseIn := 0

	flushWord := func(end int) {
		if wordStart < 0 {
			return
		}
		w := s[wordStart:end]
		wordStart = -1
		if expectCaseIn > 0 {
			if w == "in" {
				expectCaseIn--
				cases = append(cases, caseState{depth: depth, state: casePatternStart})
				wordPos = true
			}
			return
		}
		if len(cases) > 0 && cases[len(cases)-1].depth == depth {
			st := cases[len(cases)-1].state
			if w == "esac" && (st == casePatternStart || (st == caseBody && wordPos)) {
				cases = cases[:len(cases)-1]
				wordPos = false
				return
			}
			if st == casePatternStart {
				cases[len(cases)-1].state = casePatternCont
				wordPos = false
				return
			}
			if st == casePatternCont {
				wordPos = false
				return
			}
		}
		if wordPos {
			switch w {
			case "case":
				expectCaseIn++
				wordPos = false
				return
			case "then", "do", "else", "elif", "!", "time", "coproc":
				// Command-introducing keywords keep wordPos true so a
				// following `case` is recognized.
				wordPos = true
				return
			}
		}
		wordPos = false
	}

	markPatternToken := func() {
		if len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state == casePatternStart {
			cases[len(cases)-1].state = casePatternCont
		}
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
				inner, ok := findMatchingParenRec(s, j+2, budget, recDepth+1)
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
			wordPos = false
			wordStart = -1
			markPatternToken()
			j += 2
			glued = j
			continue
		}
		if c == '#' && wordStart < 0 && glued != j && (j == start || strings.IndexByte(" \t\n;&|({", s[j-1]) >= 0) {
			if nl := strings.IndexByte(s[j:], '\n'); nl >= 0 {
				j += nl + 1
				wordPos = true
				continue
			}
			return 0, false
		}
		// An unconsumed heredoc inside $(...) may contain `)` in its body;
		// fail closed rather than closing $(...) on body text.
		if c == '<' && j+1 < len(s) && s[j+1] == '<' && (j+2 >= len(s) || s[j+2] != '<') {
			if budget != nil {
				*budget = -1
			}
			return 0, false
		}
		if c == '\'' {
			wordStart = -1
			wordPos = false
			markPatternToken()
			inSingle = true
			j++
			continue
		}
		if c == '$' && j+1 < len(s) && s[j+1] == '\'' {
			wordStart = -1
			wordPos = false
			markPatternToken()
			inSingle, inANSI = true, true
			j += 2
			continue
		}
		if c == '"' {
			wordStart = -1
			wordPos = false
			markPatternToken()
			inDouble = true
			j++
			continue
		}
		if c == '`' {
			wordStart = -1
			wordPos = false
			markPatternToken()
			inBacktick = true
			j++
			continue
		}
		if c == '{' && wordStart < 0 && wordPos {
			wordPos = true
			j++
			continue
		}
		if c == '(' {
			flushWord(j)
			// In a case pattern, an optional leading `(` before the pattern
			// does not open a subshell.
			if len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state != caseBody {
				cases[len(cases)-1].state = casePatternCont
				j++
				continue
			}
			depth++
			wordPos = true
			j++
			continue
		}
		if c == ')' {
			flushWord(j)
			if len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state != caseBody {
				cases[len(cases)-1].state = caseBody
				wordPos = true
				j++
				continue
			}
			depth--
			if depth == 0 {
				return j, true
			}
			wordPos = false
			j++
			continue
		}
		if c == ';' || c == '&' || c == '|' || c == '\n' {
			flushWord(j)
			if c == '|' && len(cases) > 0 && cases[len(cases)-1].depth == depth && cases[len(cases)-1].state != caseBody {
				// `|` separates alternatives inside a case pattern, so
				// a following `esac` is still a pattern word, not the closer.
				cases[len(cases)-1].state = casePatternCont
				wordPos = false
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
				continue
			}
			wordPos = true
			j++
			continue
		}
		if c == ' ' || c == '\t' {
			flushWord(j)
			j++
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '!' {
			if wordStart < 0 {
				wordStart = j
			}
		} else {
			wordStart = -1
			wordPos = false
			markPatternToken()
		}
		j++
	}
	return 0, false
}

// heredocSubstitutionSpans returns the $(…) and `…` spans of an unquoted
// here-document body, the only parts of it the shell executes.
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
	var out strings.Builder
	var lex shellLex
	for i := 0; i < len(cmd); {
		if !lex.single && !lex.double && cmd[i] == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
			if word, end, ok := decodeANSICWord(cmd, i+2); ok {
				out.WriteString(quoteDecodedWord(word))
				i = end
				continue
			}
		}
		n := lex.advance(cmd, i)
		out.WriteString(cmd[i : i+n])
		i += n
	}
	return out.String()
}

// quoteDecodedWord renders a decoded $'…' value so later phases see it as
// one literal word. Plain words (letters, digits and path/option punctuation)
// are emitted bare; anything containing whitespace, a quote or other shell
// syntax is single-quoted, with an embedded quote written as an escaped pair.
func quoteDecodedWord(word string) string {
	plain := true
	for i := 0; i < len(word); i++ {
		c := word[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && strings.IndexByte("_-./:=@%+", c) < 0 {
			plain = false
			break
		}
	}
	if plain {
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
	maxBraceWords     = 1024     // alternatives produced for a single word
	maxBraceWordBytes = 64 << 10 // bytes produced for a single word
	maxBraceWork      = 4 << 20  // bytes scanned across one command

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
		words, ok := braceExpandWord(word, budget)
		if !ok {
			out.WriteString(" ; " + braceOverflowToken + " ; " + word)
			continue
		}
		if len(words) == 1 && words[0] == word {
			out.WriteString(word)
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
			out.WriteString(w)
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
