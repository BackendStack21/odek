package loop

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// shellEffect is what a shell command means for the changes of a run that
// nothing has verified yet.
type shellEffect int

const (
	// shellChanges may change anything. Every command that is not known to
	// be one of the others is of this kind.
	shellChanges shellEffect = iota
	// shellReads changes nothing and proves nothing.
	shellReads
	// shellHidesResult runs checks, but their failure would not show in the
	// exit status, as in "go test ./... | tail".
	shellHidesResult
	// shellVerifies runs checks and succeeds only if they do.
	shellVerifies
)

// Only what is listed here counts, flags included: programs have too many
// ways to run nothing (make --dry, pytest --markers) or to rewrite what they
// should check (go test -update). What is missing costs one more question to
// the model.

// flags are the flags of a check. The value tells what follows a flag: ""
// for nothing, "=" for a value, joined or as the next word.
type flags map[string]string

// shellCheck describes how a program checks: runs tests, builds, or lints.
type shellCheck struct {
	verbs   string // the first argument is one of these; "" if there is none
	flags   flags
	args    bool // takes other arguments, such as packages or files
	targets bool // every argument is one of verbs, and there is at least one
}

const scriptNames = "test tests check build lint typecheck type-check vet"

var (
	goFlags = flags{"-v": "", "-race": "", "-short": "", "-failfast": "", "-cover": "", "-trimpath": "", "-shuffle=on": "",
		"-count=1": "", "-timeout": "=", "-tags": "=", "-p": "=", "-parallel": "="}
	cargoFlags = flags{"--all": "", "--workspace": "", "--all-targets": "", "--all-features": "", "--release": "", "--locked": "", "--offline": "",
		"-q": "", "--quiet": "", "-v": "", "--verbose": "", "-p": "=", "--features": "="}
	nodeFlags   = flags{"-s": "", "--silent": ""}
	pytestFlags = flags{"-q": "", "-v": "", "-vv": "", "-x": "", "-s": "", "-ra": "", "-n": "=", "-k": "=", "-m": "=", "--tb": "="}

	shellChecks = map[string]shellCheck{
		"go":            {verbs: "test vet build", flags: goFlags, args: true},
		"cargo":         {verbs: "test check build clippy", flags: cargoFlags},
		"npm":           {verbs: "test", flags: nodeFlags},
		"pnpm":          {verbs: "test lint build typecheck", flags: nodeFlags},
		"yarn":          {verbs: "test lint build typecheck", flags: nodeFlags},
		"bun":           {verbs: "test", flags: nodeFlags},
		"make":          {verbs: scriptNames, flags: flags{"-j": ""}, targets: true}, // see madeNothing
		"pytest":        {flags: pytestFlags, args: true},
		"golangci-lint": {verbs: "run", flags: flags{"--timeout": "=", "-v": ""}, args: true},
	}

	// checkEnv are variables that do not change what a check checks.
	checkEnv = "CI CGO_ENABLED GOOS GOARCH GOMAXPROCS NODE_ENV RUST_BACKTRACE FORCE_COLOR NO_COLOR TZ"

	// readers only read, as long as the classifier has nothing against
	// their arguments.
	readers = "cat head tail grep egrep fgrep rg wc ls pwd cd echo printf true test stat which diff cmp du find sed cut nl basename dirname realpath"
	// gitReaders are the commands of git that only read.
	gitReaders = "status diff log show blame rev-parse ls-files describe grep shortlog"
)

var durationWord = regexp.MustCompile(`^[0-9]+[smh]?$`)

func among(word, list string) bool {
	for w := range strings.FieldsSeq(list) {
		if w == word {
			return true
		}
	}
	return false
}

// shellEffectOf reads the command of a shell call.
func shellEffectOf(args string) shellEffect {
	var p struct {
		Command string `json:"command"`
	}
	if json.Unmarshal([]byte(args), &p) != nil {
		return shellChanges
	}
	commands, ok := splitPlainCommands(p.Command)
	if !ok {
		return shellChanges
	}
	// The exit status is that of the last list. It speaks for the checks in
	// that list if they are joined by && only. A check in a list before it may
	// have failed.
	found, checked, hidden, lost := false, false, false, false
	for i, c := range commands {
		switch {
		case isShellCheck(c.words):
			found, checked = true, true
			lost = lost || c.quiet && slices.Contains(c.words, "make")
		case !isShellReader(c.words):
			return shellChanges
		}
		switch c.end {
		case "&&", "":
		case ";":
			if i < len(commands)-1 {
				lost = lost || checked
				checked, hidden = false, false
			}
		default:
			hidden = true
		}
	}
	switch {
	case !found:
		return shellReads
	case checked && !hidden && !lost:
		return shellVerifies
	}
	return shellHidesResult
}

// madeNothing reports whether make says that there was nothing to do, as it
// does if a directory has the name of a target. What it says depends on the
// language, but it only speaks at all if it has run nothing, or failed.
func madeNothing(args, output string) bool {
	return strings.Contains(args, "make") && (strings.HasPrefix(output, "make: ") || strings.Contains(output, "\nmake: "))
}

func isShellReader(words []string) bool {
	switch {
	case words[0] == "git":
		if len(words) < 2 || !among(words[1], gitReaders) {
			return false
		}
		for _, w := range words {
			// --output writes a file, --open-files-in-pager runs a program.
			if strings.HasPrefix(w, "--o") || strings.HasPrefix(w, "-O") {
				return false
			}
		}
	case words[0] == "find" || words[0] == "rg":
		for _, w := range words {
			// These run programs, write files, or delete.
			for _, p := range []string{"-exec", "-ok", "-f", "-delete", "--pre", "--hostname-bin"} {
				if strings.HasPrefix(w, p) && (words[0] == "find" || p[1] == '-') {
					return false
				}
			}
		}
	case !among(words[0], readers):
		return false
	}
	return !mutatingShellCommand(quoteWords(words))
}

// isShellCheck reports whether a simple command is a known check.
func isShellCheck(words []string) bool {
	for len(words) > 0 {
		name, _, found := strings.Cut(words[0], "=")
		if !found || !among(name, checkEnv) {
			break
		}
		words = words[1:]
	}
	if len(words) > 2 && words[0] == "timeout" && durationWord.MatchString(words[1]) {
		words = words[2:]
	}
	if len(words) > 2 && (words[0] == "python" || words[0] == "python3") && words[1] == "-m" && words[2] == "pytest" {
		words = words[2:]
	}
	if len(words) == 0 {
		return false
	}
	name, args := words[0], words[1:]
	check, ok := shellChecks[name]
	if !ok {
		return false
	}
	if check.verbs != "" && !check.targets {
		if among(name, "npm pnpm yarn bun") && len(args) > 1 && args[0] == "run" && among(args[1], scriptNames) {
			args = args[1:] // a script of package.json
		} else if len(args) == 0 || !among(args[0], check.verbs) {
			return false
		}
		args = args[1:]
	}
	targets := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if check.targets && !among(a, check.verbs) || !check.targets && !check.args {
				return false
			}
			targets++
			continue
		}
		if name == "go" && a == "-o" && i+1 < len(args) && args[i+1] == "/dev/null" {
			i++
			continue
		}
		if name == "make" && strings.HasPrefix(a, "-j") && strings.Trim(a[2:], "0123456789") == "" {
			continue
		}
		if kind, ok := check.flags[a]; ok {
			if kind == "=" {
				if i++; i == len(args) || strings.HasPrefix(args[i], "-") {
					return false
				}
			}
			continue
		}
		if flag, value, _ := strings.Cut(a, "="); value == "" || check.flags[flag] != "=" {
			return false
		}
	}
	return !check.targets || targets > 0
}

// plainCommand is a program with its arguments, and the operator after it.
type plainCommand struct {
	words []string
	end   string
	quiet bool // some of its output goes to /dev/null
}

// splitPlainCommands splits a command line that every shell reads in the
// same way: programs with plain arguments, joined by operators. It reports
// false for whatever goes beyond that, such as expansions, escapes,
// comments, compound commands, and redirections to files.
func splitPlainCommands(s string) ([]plainCommand, bool) {
	var commands []plainCommand
	var words []string
	var word strings.Builder
	inWord := false
	endWord := func() {
		if inWord {
			words = append(words, word.String())
			word.Reset()
			inWord = false
		}
	}
	quiet := false
	dangling := false // an operator waits for the next command
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"':
			n := strings.IndexByte(s[i+1:], c)
			if n < 0 {
				return nil, false
			}
			text := s[i+1 : i+1+n]
			if c == '"' && strings.ContainsAny(text, "$`\\") || strings.ContainsAny(text, "\x00") {
				return nil, false
			}
			word.WriteString(text)
			inWord = true
			i += n + 1
		case c == ' ' || c == '\t':
			endWord()
		case c == '>':
			// 2>&1 and 2>/dev/null write no file.
			if w := word.String(); inWord && w != "1" && w != "2" {
				return nil, false
			}
			word.Reset()
			inWord = false
			if len(words) == 0 {
				return nil, false // alone it is a command that succeeds
			}
			rest := strings.TrimLeft(s[i+1:], " \t")
			target := ""
			for _, t := range []string{"&1", "&2", "/dev/null"} {
				if strings.HasPrefix(rest, t) {
					target = t
				}
			}
			rest = strings.TrimPrefix(rest, target)
			if target == "" || rest != "" && !strings.ContainsRune(" \t\n;|&", rune(rest[0])) {
				return nil, false
			}
			quiet = quiet || target == "/dev/null"
			i = len(s) - len(rest) - 1
		case c == '\n' || c == ';' || c == '&' || c == '|':
			endWord()
			op := string(c)
			if i+1 < len(s) && s[i+1] == c && c != '\n' {
				op += op
				i++
			}
			if op == ";;" || i+1 < len(s) && c != '\n' && c != ';' && strings.IndexByte(">&|", s[i+1]) >= 0 {
				return nil, false // &> and |& are not the same in every shell
			}
			if len(words) == 0 {
				if c != '\n' {
					return nil, false
				}
				continue // an empty line, or one that ends with an operator
			}
			if op == "\n" {
				op = ";"
			}
			commands = append(commands, plainCommand{words, op, quiet})
			words, quiet = nil, false
			dangling = op == "&&" || op == "||" || op == "|"
		case c == '#' && !inWord, strings.IndexByte("\\$`(){}<!", c) >= 0, c < ' ', c > '~':
			return nil, false
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	endWord()
	if len(words) > 0 {
		commands = append(commands, plainCommand{words, "", quiet})
	} else if dangling {
		return nil, false
	}
	return commands, len(commands) > 0
}

// quoteWords writes words as a shell command.
func quoteWords(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}
