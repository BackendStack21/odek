package danger

import (
	"os"
	"path/filepath"
	"strings"
)

// A recursive reader pointed at a directory reads every file below it, so
// pointing one at /proc/<pid> prints the process environment and pointing one
// at a home directory sweeps up ~/.ssh and ~/.odek. The literal-path rules
// only see a credential file when it is named; these roots are the ancestors
// that contain them.

// recursiveSearchTools recurse into directory operands by default.
var recursiveSearchTools = fieldSet("rg ag ack ug ugrep")

// recursiveGrepTools recurse only with -r/-R/--recursive/-d recurse.
var recursiveGrepTools = fieldSet("grep egrep fgrep zgrep zegrep zfgrep")

// findReaderCommands are the programs `find -exec` runs that read file
// content (or copy it somewhere the model can see).
var findReaderCommands = fieldSet("cat grep egrep fgrep rg ag head tail less more strings xxd od hexdump base64 cp tar zip rsync nl tac sort uniq cut sed awk bat")

// secretTreeRoots are directories that contain credential files at some depth.
var secretTreeRoots = fieldSet("/ /proc /etc /home /users /root /var/root")

// isSecretTreeRoot reports whether abs is a directory whose subtree holds
// process environments or account credential files: a /proc process
// directory, a system root such as /etc, or an account home.
func isSecretTreeRoot(abs string) bool {
	folded := FoldPathCase(strings.TrimRight(abs, "/"))
	if folded == "" {
		folded = "/"
	}
	if secretTreeRoots[folded] {
		return true
	}
	if rest, ok := strings.CutPrefix(folded, "/proc/"); ok {
		first, _, _ := strings.Cut(rest, "/")
		if first == "self" || first == "thread-self" || isAllDigits(first) {
			return true
		}
		return hasGlobMeta(first)
	}
	for _, h := range accountHomes(abs) {
		if FoldPathCase(strings.TrimRight(h, "/")) == folded {
			return true
		}
	}
	if home, _ := os.UserHomeDir(); home != "" && FoldPathCase(strings.TrimRight(home, "/")) == folded {
		return true
	}
	return false
}

// recursiveOperands returns the directory operands a recursive reader will
// walk, or nil when the invocation is not recursive.
func recursiveOperands(name string, inner []string) []string {
	args := inner[1:]
	var operands []string
	skipPattern := recursiveSearchTools[name] || recursiveGrepTools[name]
	recursive := recursiveSearchTools[name]
	explicitPattern := false
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !afterDashDash && a == "--" {
			afterDashDash = true
			continue
		}
		if !afterDashDash && strings.HasPrefix(a, "-") && a != "-" {
			switch {
			case a == "--recursive" || a == "--dereference-recursive":
				recursive = true
			case a == "-d" || a == "--directories":
				if i+1 < len(args) && args[i+1] == "recurse" {
					recursive = true
				}
			case a == "--directories=recurse":
				recursive = true
			case a == "-e" || a == "--regexp" || a == "-f" || a == "--file" || strings.HasPrefix(a, "--regexp=") || strings.HasPrefix(a, "--file="):
				explicitPattern = true
			case isShortFlagToken(a):
				if recursiveGrepTools[name] && strings.ContainsAny(a[1:], "rR") {
					recursive = true
				}
				if strings.ContainsAny(a[1:], "ef") && skipPattern {
					explicitPattern = true
				}
			}
			continue
		}
		if skipPattern && !explicitPattern {
			skipPattern = false
			continue
		}
		operands = append(operands, a)
	}
	if !recursive {
		return nil
	}
	if len(operands) == 0 && (recursiveSearchTools[name] || recursive) {
		operands = []string{"."} // no path operand: the search starts at the working directory
	}
	return operands
}

// recursiveReadsSecretTree reports whether a stage walks a secret-bearing
// directory tree with a tool that reads file content.
func recursiveReadsSecretTree(name string, inner []string, cwd string) bool {
	if len(inner) < 1 {
		return false
	}
	var operands []string
	narrow := false
	switch {
	case recursiveSearchTools[name] || recursiveGrepTools[name]:
		operands = recursiveOperands(name, inner)
		narrow = !searchBroadContent(name, inner[1:])
	case name == "cp" || name == "scp" || name == "zip" || name == "rsync":
		recursive := name == "rsync"
		for _, a := range inner[1:] {
			if a == "--recursive" || a == "--archive" || (isShortFlagToken(a) && strings.ContainsAny(a[1:], "rRa")) {
				recursive = true
			}
		}
		if recursive {
			for _, a := range inner[1:] {
				if !strings.HasPrefix(a, "-") {
					operands = append(operands, a)
				}
			}
		}
	case name == "tar":
		for _, a := range inner[1:] {
			if a == "--create" || (isShortFlagToken(a) && strings.Contains(a[1:], "c")) || (len(inner) > 1 && a == inner[1] && !strings.HasPrefix(a, "-") && strings.Contains(a, "c")) {
				for _, b := range inner[1:] {
					if !strings.HasPrefix(b, "-") {
						operands = append(operands, b)
					}
				}
				break
			}
		}
	case name == "find":
		operands = findRootsRunningReaders(inner)
		narrow = len(operands) > 0 && findExecReadersNarrow(inner)
	}
	for _, op := range operands {
		if secretRootOperand(op, cwd, narrow) {
			return true
		}
	}
	return false
}

// secretRootOperand reports whether a path operand names (or, as a wildcard,
// can name) a secret-bearing tree root. A narrow reader (one that prints
// only matching lines of a specific pattern, or only file names) is let
// through for account-home roots; /, /proc and /etc stay strict.
func secretRootOperand(op, cwd string, narrow bool) bool {
	path := expandShellTokenPath(op)
	if path == "" || strings.Contains(path, dynamicSubstToken) {
		return false
	}
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, abs)
	}
	abs = filepath.Clean(abs)
	if hasGlobMeta(path) {
		if matched, home := globNamesSecretRoot(abs); matched && (!narrow || !home) {
			return true
		}
	}
	hit := func(p string) bool {
		return isSecretTreeRoot(p) && (!narrow || !isHomeTreeRoot(p))
	}
	if hit(abs) || hit(stripPrivate(resolveInDirectory(path, cwd))) {
		return true
	}
	if resolved, err := resolvePathTarget(abs); err == nil && filepath.Clean(resolved) != filepath.Clean(abs) && hit(resolved) {
		return true
	}
	return false
}

// isHomeTreeRoot reports whether a secret tree root is an account home (or
// the directory of account homes) rather than /, /proc or /etc.
func isHomeTreeRoot(abs string) bool {
	folded := FoldPathCase(strings.TrimRight(abs, "/"))
	if folded == "" || folded == "/proc" || folded == "/etc" || strings.HasPrefix(folded, "/proc/") {
		return false
	}
	return true
}

// globNamesSecretRoot reports whether a wildcard path can expand to a secret
// tree root, and whether that root is an account home.
func globNamesSecretRoot(abs string) (matched, home bool) {
	pat := globSegments(FoldPathCase(abs))
	if len(pat) == 0 {
		return false, false
	}
	same := func(segs []string) bool {
		if len(segs) != len(pat) {
			return false
		}
		for i, seg := range segs {
			if !globSegMatch(pat[i], seg) {
				return false
			}
		}
		return true
	}
	for root := range secretTreeRoots {
		if root != "/" && same(globSegments(root)) {
			return true, root != "/proc" && root != "/etc"
		}
	}
	for _, h := range globHomes(abs) {
		if same(h.segs) {
			return true, true
		}
	}
	return false, false
}

// Content printed by a search tool is narrow when the invocation lists names
// only or prints just the lines matching a specific pattern. Any flag outside
// the known value-free set makes the invocation broad (fail closed).
var (
	searchSafeLetters = "rRniIHhwFEsxoau"
	searchLongSafe    = fieldSet("--recursive --dereference-recursive --line-number --ignore-case --no-messages " +
		"--with-filename --no-filename --word-regexp --fixed-strings --extended-regexp --only-matching --text " +
		"--smart-case --hidden --no-ignore --unrestricted --no-heading --heading --directories=recurse")
	searchLongListing = fieldSet("--files --files-with-matches --files-without-match --count --count-matches --quiet")
)

// searchPatternSecretWords mark a pattern aimed at credentials; a search for
// one of them over a home directory is a secret read.
var searchPatternSecretWords = []string{"key", "secret", "token", "pass", "credential", "auth", "bearer",
	"private", "begin", "akia", "cookie", "session", "ssh", "cert", "gpg", "signature"}

// broadSearchPattern reports whether a pattern may match broadly: anything
// but a literal of at least three characters (no regular-expression
// metacharacters, or searched as a fixed string) that is not aimed at
// credentials.
func broadSearchPattern(p string, fixed bool) bool {
	if len([]rune(p)) < 3 {
		return true
	}
	if !fixed && strings.ContainsAny(p, `\.[](){}*+?|^$`) {
		return true
	}
	// A pattern is compared under each fold reading: `grep -ri ﬆoken` matches
	// "token" in a UTF-8 locale, as a case-insensitive filesystem would.
	for _, folded := range foldReadings(p) {
		for _, w := range searchPatternSecretWords {
			if strings.Contains(folded, w) {
				return true
			}
		}
	}
	return false
}

// searchBroadContent reports whether a grep-style search invocation may print
// file content broadly. args are the tool's arguments after its name.
func searchBroadContent(name string, args []string) bool {
	listLetters := "lc"
	if recursiveGrepTools[name] {
		listLetters = "lLcq"
	}
	listing, explicit, fixed := false, false, false
	var patterns, operands []string
	afterDashDash := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash || !strings.HasPrefix(a, "-") || a == "-" {
			operands = append(operands, a)
			continue
		}
		switch {
		case a == "--":
			afterDashDash = true
		case a == "-e" || a == "--regexp":
			if i+1 >= len(args) {
				return true
			}
			patterns = append(patterns, args[i+1])
			explicit = true
			i++
		case strings.HasPrefix(a, "--regexp="):
			patterns = append(patterns, strings.TrimPrefix(a, "--regexp="))
			explicit = true
		case a == "-d":
			if i+1 >= len(args) || args[i+1] != "recurse" {
				return true
			}
			i++
		case a == "--fixed-strings":
			fixed = true
		case searchLongSafe[a] || strings.HasPrefix(a, "--color="):
		case searchLongListing[a]:
			listing = true
		case isShortFlagToken(a):
			for _, r := range a[1:] {
				switch {
				case r == 'F':
					fixed = true
				case strings.ContainsRune(searchSafeLetters, r):
				case strings.ContainsRune(listLetters, r):
					listing = true
				default:
					return true
				}
			}
		default:
			return true
		}
	}
	if listing {
		return false
	}
	if !explicit {
		if len(operands) == 0 {
			return true
		}
		patterns = operands[:1]
	}
	for _, p := range patterns {
		if broadSearchPattern(p, fixed) {
			return true
		}
	}
	return false
}

// findExecReadersNarrow reports whether every file-reading program a find
// -exec/-ok action runs is a search tool restricted to narrow output.
func findExecReadersNarrow(inner []string) bool {
	seen := false
	for i := 1; i < len(inner); i++ {
		switch inner[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
		default:
			continue
		}
		var cmd []string
		for _, t := range inner[i+1:] {
			if t == ";" || t == `\;` || t == "+" {
				break
			}
			if t != "{}" {
				cmd = append(cmd, t)
			}
		}
		if len(cmd) == 0 || !findReaderCommands[commandName(cmd[0])] {
			continue
		}
		name := commandName(cmd[0])
		if (!recursiveSearchTools[name] && !recursiveGrepTools[name]) || searchBroadContent(name, cmd[1:]) {
			return false
		}
		seen = true
	}
	return seen
}

// isFindLeadingShortFlags reports whether tok is a short flag cluster made
// solely of POSIX/BSD leading find flags (-H/-L/-P/-E/-X/-d/-s/-x).
func isFindLeadingShortFlags(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' || tok[1] == '-' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		switch tok[i] {
		case 'H', 'L', 'P', 'E', 'X', 'd', 's', 'x':
		default:
			return false
		}
	}
	return true
}

// findStartPoints returns the start points of a find invocation, skipping its
// leading POSIX/GNU/BSD options (-H/-L/-P/-D/-O/-E/-X/-d/-s/-x and -f <path>).
func findStartPoints(inner []string) []string {
	var roots []string
	for i := 1; i < len(inner); i++ {
		a := inner[i]
		// BSD find allows multiple -f <path> options before the expression.
		if a == "-f" && i+1 < len(inner) {
			i++
			roots = append(roots, inner[i])
			continue
		}
		if strings.HasPrefix(a, "-f") && len(a) > 2 {
			roots = append(roots, a[2:])
			continue
		}
		if len(roots) == 0 {
			switch {
			case isFindLeadingShortFlags(a) || strings.HasPrefix(a, "-O"):
				continue
			case a == "-D":
				if i+1 < len(inner) {
					i++
				}
				continue
			case strings.HasPrefix(a, "-D"):
				continue
			}
		}
		if strings.HasPrefix(a, "-") || a == "(" || a == "!" {
			break
		}
		roots = append(roots, a)
	}
	if len(roots) == 0 {
		roots = []string{"."}
	}
	return roots
}

var pipeListProducers = map[string]bool{
	"rg": true, "grep": true, "egrep": true, "fgrep": true,
	"fd": true, "fdfind": true, "ag": true, "ack": true,
	"ls": true, "tree": true,
}

// pipeProducerValueFlags are flags across rg/grep/fd/ag/ack/ls/tree that
// consume the immediately following token as an option argument rather than a
// path root.
var pipeProducerValueFlags = map[string]bool{
	"-g": true, "--glob": true, "--iglob": true,
	"-t": true, "--type": true, "-T": true, "--type-not": true, "--type-add": true,
	"-e": true, "--regexp": true, "-f": true, "--file": true,
	"-E": true, "--extension": true, "--exclude": true, "--include": true, "--exclude-dir": true,
	"-d": true, "--max-depth": true, "--min-depth": true, "--maxdepth": true,
	"-L": true, "-I": true, "-P": true, "--filelimit": true,
	"-m": true, "--max-count": true, "-A": true, "-B": true, "-C": true,
	"--color": true, "--colour": true, "--sort": true, "--sortr": true,
	"--ignore-file": true, "--path-separator": true, "--encoding": true,
	"--changed-within": true, "--changed-before": true, "--size": true, "--owner": true,
}

func isAnyRedirectOp(tok string) bool {
	if isRedirectToken(tok) {
		return true
	}
	switch tok {
	case "<", "<<", "<<<", "<>", "<&":
		return true
	}
	// Handle fd-prefixed operators like "2>", "2>>", "1>&2".
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	return i > 0 && i < len(tok) && (tok[i] == '>' || tok[i] == '<')
}

// pipeProducerRoots extracts directory/file operands from a file-listing
// upstream command, ignoring redirects, flag values, and positional search
// patterns so a secret cwd properly falls back to ".".
func pipeProducerRoots(uname string, args []string) []string {
	var pos []string
	var explicitRoots []string
	afterDashDash := false
	isSearch := uname == "rg" || uname == "grep" || uname == "egrep" || uname == "fgrep" || uname == "ag" || uname == "ack"
	isFD := uname == "fd" || uname == "fdfind"
	explicitPattern := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "" {
			continue
		}
		// Skip bare fd prefix before redirect (e.g. "2" ">" "/dev/null").
		if !afterDashDash && isAllDigits(tok) && i+1 < len(args) && isAnyRedirectOp(args[i+1]) {
			continue
		}
		if !afterDashDash && isAnyRedirectOp(tok) {
			// Skip attached targets (e.g. "2>/dev/null") as-is; skip the next
			// token when the operator is standalone (e.g. "2>" "/dev/null").
			if isRedirectToken(tok) || tok == "<" || tok == "<<" || tok == "<<<" || tok == "<>" || strings.HasSuffix(tok, ">") || strings.HasSuffix(tok, "<") {
				i++
			}
			continue
		}
		if !afterDashDash && tok == "--" {
			afterDashDash = true
			continue
		}
		if !afterDashDash && strings.HasPrefix(tok, "-") && tok != "-" {
			if isSearch {
				if tok == "--files" || tok == "-e" || tok == "--regexp" || strings.HasPrefix(tok, "--regexp=") ||
					tok == "-f" || tok == "--file" || strings.HasPrefix(tok, "--file=") ||
					(isShortFlagToken(tok) && strings.ContainsAny(tok[1:], "ef")) {
					explicitPattern = true
				}
			}
			if isFD {
				if tok == "--search-path" && i+1 < len(args) {
					i++
					explicitRoots = append(explicitRoots, args[i])
					continue
				}
				if p, ok := strings.CutPrefix(tok, "--search-path="); ok && p != "" {
					explicitRoots = append(explicitRoots, p)
					continue
				}
			}
			if pipeProducerValueFlags[tok] {
				i++
			}
			continue
		}
		pos = append(pos, tok)
	}
	var roots []string
	roots = append(roots, explicitRoots...)
	switch {
	case isSearch:
		if !explicitPattern && len(pos) > 0 {
			pos = pos[1:]
		}
		roots = append(roots, pos...)
	case isFD:
		// fd [flags] [pattern [path...]] — a single positional argument is the
		// search pattern (searching "."), not a path root.
		if len(pos) > 1 {
			roots = append(roots, pos[1:]...)
		}
	default:
		roots = append(roots, pos...)
	}
	if len(roots) == 0 {
		return []string{"."}
	}
	return roots
}

// pipeFedReadsSecretTree reports whether an argv composer stage feeds the
// file names a `find` or file-listing command over a secret tree printed to a
// program that reads their content: `find ~ -type f | xargs cat` or
// `rg --files ~ | xargs cat`.
func pipeFedReadsSecretTree(upstream [][]string, stage []string, cwd string) bool {
	composed, ok := argvComposerInnerCommand(stage)
	if !ok || len(composed) == 0 {
		return false
	}
	reader, _ := unwrapWrappers(composed)
	if len(reader) == 0 {
		return false
	}
	rname := commandName(reader[0])
	if !findReaderCommands[rname] {
		return false
	}
	narrow := (recursiveSearchTools[rname] || recursiveGrepTools[rname]) && !searchBroadContent(rname, reader[1:])
	for _, up := range upstream {
		u, _ := unwrapWrappers(up)
		if len(u) == 0 {
			continue
		}
		uname := commandName(u[0])
		if uname == "find" {
			for _, root := range findStartPoints(u) {
				if secretRootOperand(root, cwd, narrow) {
					return true
				}
			}
			continue
		}
		if !pipeListProducers[uname] {
			continue
		}
		for _, root := range pipeProducerRoots(uname, u[1:]) {
			if secretRootOperand(root, cwd, narrow) {
				return true
			}
		}
	}
	return false
}

// findRootsRunningReaders returns find's start points when an -exec/-ok
// action runs a program that reads file content.
func findRootsRunningReaders(inner []string) []string {
	reads := false
	for i := 1; i < len(inner); i++ {
		switch inner[i] {
		case "-exec", "-execdir", "-ok", "-okdir":
			if i+1 < len(inner) && findReaderCommands[commandName(inner[i+1])] {
				reads = true
			}
		}
	}
	if !reads {
		return nil
	}
	return findStartPoints(inner)
}
