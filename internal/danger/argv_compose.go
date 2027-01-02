package danger

import "strings"

// maxComposedCommands bounds how many command lines one argv composer
// expands into; a longer input is cut off.
const maxComposedCommands = 256

// argvComposerName returns the argv composer (xargs, parallel, xe) a stage
// runs, or "".
func argvComposerName(stage []string) string {
	for _, tok := range stage {
		if name := commandName(tok); argvComposers[name] {
			return name
		}
	}
	return ""
}

// argvComposerIndex returns the index of the argv composer word in a stage,
// or -1.
func argvComposerIndex(stage []string) int {
	for i, tok := range stage {
		if argvComposers[commandName(tok)] {
			return i
		}
	}
	return -1
}

// xargsReplaceString returns the placeholder an xargs-style option list
// defines (-I STR, -ISTR, -i, -iSTR, --replace[=STR]), or "".
func xargsReplaceString(opts []string) string {
	ph := ""
	for i := 0; i < len(opts); i++ {
		o := opts[i]
		switch {
		case o == "-I" && i+1 < len(opts):
			ph = opts[i+1]
			i++
		case strings.HasPrefix(o, "-I") && len(o) > 2:
			ph = o[2:]
		case o == "-i" || o == "--replace":
			ph = "{}"
		case strings.HasPrefix(o, "-i") && !strings.HasPrefix(o, "--") && len(o) > 2:
			ph = o[2:]
		case strings.HasPrefix(o, "--replace="):
			ph = strings.TrimPrefix(o, "--replace=")
		}
	}
	return ph
}

// splitParallelSources splits a parallel command line at its `:::` / `::::`
// input source markers: the command words before the first marker and all
// literal arguments from every `:::` source (skipping file-backed `::::`
// sources, which xargsHasExternalArgSource handles separately).
func splitParallelSources(inner []string) (cmd, args []string, found bool) {
	first := -1
	for i, tok := range inner {
		if tok == ":::" || tok == "::::" || strings.HasPrefix(tok, "::::") {
			first = i
			break
		}
	}
	if first < 0 {
		return inner, nil, false
	}
	cmd = inner[:first]
	inLiteral := false
	for i := first; i < len(inner); i++ {
		tok := inner[i]
		switch {
		case tok == ":::":
			inLiteral = true
			found = true
		case tok == "::::" || strings.HasPrefix(tok, "::::"):
			inLiteral = false
		case inLiteral:
			args = append(args, tok)
		}
	}
	return cmd, args, found
}

// parallelUsesShell reports whether stage invokes GNU parallel/sem without
// -q/--quote, in which case parallel joins its command and substituted
// arguments into a shell command line executed via $SHELL -c.
func parallelUsesShell(stage []string) bool {
	name := argvComposerName(stage)
	if name != "parallel" && name != "sem" {
		return false
	}
	idx := argvComposerIndex(stage)
	inner, ok := argvComposerInnerCommand(stage)
	if !ok || idx < 0 {
		return false
	}
	optEnd := len(stage) - len(inner)
	for _, t := range stage[idx+1 : optEnd] {
		if t == "--quote" || (strings.HasPrefix(t, "--q") && strings.HasPrefix("--quote", t)) ||
			(strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && strings.ContainsRune(t, 'q')) {
			return false
		}
	}
	return true
}

// Composition budget: the composed command lines of one composer stage may
// hold at most maxComposedTokens tokens and maxComposedBytes bytes in total.
// Each token costs path classification (and a denylist scan), so an
// unbounded product of lines, placeholders and words would let a small
// command stall the classifier; going over the budget is reported to the
// caller, which fails closed.
const (
	maxComposedTokens = maxAnalysisTokens
	maxComposedBytes  = MaxCommandBytes
)

// argvComposeBounded returns the command lines an argv composer (xargs, GNU
// parallel, xe) runs given its statically known input: the standard input
// text when haveStdin is set, and the `:::` argument sources written on the
// parallel command line. xargs appends the input words to its command once
// (or substitutes each input line for its -I placeholder); parallel runs its
// command once per argument, substitutes `{}`, and with no command at all
// runs each input line as a command of its own. Redirects on the stage are
// not part of the composed command.
//
// over is set when the composition budget was exceeded; the returned lines
// are then incomplete.
func argvComposeBounded(stage []string, stdin string, haveStdin bool) (out [][]string, over bool) {
	idx := -1
	for i, tok := range stage {
		if argvComposers[commandName(tok)] {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false
	}
	name := commandName(stage[idx])
	inner, ok := argvComposerInnerCommand(stage)
	if !ok {
		return nil, false
	}
	optEnd := len(stage) - len(inner)
	var opts []string
	if optEnd > idx+1 {
		opts = stage[idx+1 : optEnd]
	}
	inner = redirectFreeArguments(inner)
	ph := ""
	switch name {
	case "parallel":
		ph = "{}"
	default:
		ph = xargsReplaceString(opts)
	}
	cmd, sources, hasSources := inner, []string(nil), false
	if name == "parallel" {
		cmd, sources, hasSources = splitParallelSources(inner)
	}
	var lines, words []string
	switch {
	case hasSources:
		lines = sources
	case haveStdin:
		for _, l := range strings.Split(stdin, "\n") {
			if strings.TrimSpace(l) != "" {
				lines = append(lines, strings.TrimRight(l, "\r"))
			}
		}
		words = strings.FieldsFunc(stdin, func(r rune) bool { return r == 0 || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
	default:
		return nil, false
	}
	usedTokens, usedBytes := 0, 0
	// charge reserves the budget for a composition of the given size before
	// it is built; false means the budget is exhausted.
	charge := func(tokens, bytes int) bool {
		if over {
			return false
		}
		if tokens > maxComposedTokens-usedTokens || bytes > maxComposedBytes-usedBytes {
			over = true
			return false
		}
		usedTokens += tokens
		usedBytes += bytes
		return true
	}
	emit := func(c []string) {
		if len(out) < maxComposedCommands {
			out = append(out, c)
		} else {
			// Lines beyond the cap would go unexamined: fail closed.
			over = true
		}
	}
	placeholder := ph != "" && anyContains(cmd, ph)
	switch {
	case len(cmd) == 0:
		if name == "parallel" {
			for _, l := range lines {
				if !charge(len(l)/2+1, len(l)) {
					break
				}
				emit(tokenize(l))
			}
		}
	case placeholder:
		for _, l := range lines {
			if len(out) >= maxComposedCommands {
				over = true
				break
			}
			lt := len(l)/2 + 1
			tokens, bytes := 0, 0
			for _, tok := range cmd {
				if tok == ph {
					tokens += lt
				} else {
					tokens++
				}
				bytes += len(tok) + strings.Count(tok, ph)*len(l)
			}
			if !charge(tokens, bytes) {
				break
			}
			var c []string
			for _, tok := range cmd {
				switch tok {
				case ph:
					if split := tokenize(l); len(split) > 0 {
						c = append(c, split...)
					} else {
						c = append(c, l)
					}
				default:
					c = append(c, strings.ReplaceAll(tok, ph, l))
				}
			}
			emit(c)
		}
	case name == "parallel":
		for _, l := range lines {
			if !charge(len(cmd)+1, len(l)+composedBytes(cmd)) {
				break
			}
			emit(append(append([]string(nil), cmd...), l))
		}
	default:
		if charge(len(cmd)+len(words), len(stdin)+composedBytes(cmd)) {
			emit(append(append([]string(nil), cmd...), words...))
		}
	}
	return out, over
}

func composedBytes(cmd []string) int {
	n := 0
	for _, t := range cmd {
		n += len(t)
	}
	return n
}

func anyContains(tokens []string, sub string) bool {
	for _, t := range tokens {
		if strings.Contains(t, sub) {
			return true
		}
	}
	return false
}
