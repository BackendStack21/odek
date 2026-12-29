package danger

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

var projectCodeTools = map[string]bool{
	"cmake": true, "ninja": true, "meson": true, "mvn": true, "mvnw": true, "gradle": true, "gradlew": true,
	"javac": true, "rustc": true, "tsc": true, "eslint": true, "prettier": true, "mypy": true, "flake8": true,
	"rubocop": true, "dotnet": true, "sbt": true, "swift": true, "swiftc": true, "kotlinc": true,
	"golangci-lint": true, "gdb": true, "lldb": true,
}

// fdSyntax reads fd's options, so -x/-X inside a short cluster (-Hx) is
// recognised and a letter that is the value of -e/-E/-t/... is not.
var fdSyntax = optSpec{
	short: "dEetSocjCMDlgp",
	alias: map[byte]string{'x': "--exec", 'X': "--exec-batch"},
	long: longTable("max-depth exclude extension type size owner color threads changed-within changed-before "+
		"min-depth exact-depth max-results base-directory search-path path-separator ignore-file strip-cwd-prefix", ""),
}

func adapterRunsCode(name string, tokens []string, repo *gitRepoCtx) bool {
	if gpgRunsProgram(name, tokens) {
		return true
	}
	if hasAny([]string{"awk", "gawk", "mawk", "nawk"}, name) && optionPresent(tokens, "-l", "--load") {
		return true
	}
	if projectCodeTools[name] {
		return len(tokens) == 1 || !networkInfoQuery(tokens)
	}
	if name == "cargo" {
		return hasAny(tokens, "build", "test", "check", "clippy", "run", "bench", "rustc", "doc")
	}
	if name == "go" {
		return hasAny(tokens, "build", "test", "vet", "run", "generate", "tool", "install")
	}
	if name == "rg" {
		return optionPresent(tokens, "--pre", "--hostname-bin")
	}
	if name == "sort" {
		return longOptionAbbreviated(tokens, "compress-program")
	}
	if name == "sdiff" {
		return longOptionAbbreviated(tokens, "diff-program")
	}
	if name == "ssh" || name == "scp" || name == "sftp" || name == "rsync" {
		return transferClientRunsProgram(name, tokens)
	}
	if name == "fd" || name == "fdfind" {
		return optionPresent(tokens, "--exec", "--exec-batch", "-x", "-X") || fdSyntax.parse(tokens[1:]).has("--exec", "--exec-batch")
	}
	if name == "gcc" || name == "g++" || name == "cc" || name == "c++" || name == "clang" || name == "clang++" {
		return optionPresent(tokens, "-fplugin", "-specs", "--specs", "-wrapper", "-B", "-Xclang", "-load")
	}
	if name == "protoc" {
		return !networkInfoQuery(tokens)
	}
	if name == "git" {
		sub, args := gitSubcommandAndArgs(tokens)
		switch sub {
		case "difftool", "mergetool":
			// These launch the configured diff/merge tool by design.
			return true
		case "grep":
			// -O[<pager>] / --open-files-in-pager[=<pager>] runs the pager
			// through the shell with the matching file names.
			return gitGrepOpensPager(args) || gitVerbRunsRepoCode(sub, args, tokens, repo)
		case "commit", "merge", "checkout", "switch", "cherry-pick", "am", "add", "status", "restore", "stash", "gc",
			"revert", "reset", "clean", "rm", "mv", "update-index", "diff-files", "diff-index", "ls-files", "ls-remote", "tag",
			"blame", "describe", "checkout-index", "pull", "fetch", "push":
			return gitVerbRunsRepoCode(sub, args, tokens, repo)
		case "worktree", "submodule":
			return !hasAny(args, "list", "status") && gitVerbRunsRepoCode(sub, args, tokens, repo)
		case "rebase":
			return !hasAny(args, "--abort", "--quit") && gitVerbRunsRepoCode(sub, args, tokens, repo)
		case "bisect", "hook":
			// `bisect run <cmd>` executes <cmd> per step; `hook run` runs the
			// repository hook script.
			return len(args) > 0 && args[0] == "run"
		case "diff", "show", "log":
			if gitExplicitDiffProgram(tokens) {
				return true
			}
			return gitVerbRunsRepoCode(sub, args, tokens, repo)
		}
	}
	if name == "pandoc" && pandocRunsProgram(tokens) {
		return true
	}
	if name == "ssh-keygen" {
		// -D <lib> loads a PKCS#11 shared library to enumerate its keys and
		// -w <lib> loads a FIDO middleware library; either runs attacker-chosen
		// native code at load time (a classic GTFOBins escape). ssh-keygen is a
		// write prefix, so without this gate `ssh-keygen -D ./evil.so` read as
		// local_write and auto-allowed.
		if sshKeygenSyntax.parse(tokens[1:]).has("-D", "-w") {
			return true
		}
	}
	if name == "ssh-add" && sshAddSyntax.parse(tokens[1:]).has("-s", "-S") {
		// -s <lib> and -S <lib> ask the running ssh-agent to load a PKCS#11
		// or security-key provider library into the agent process.
		return true
	}
	if name == "openssl" && opensslLoadsModule(tokens) {
		return true
	}
	if name == "curl" && (optionPresent(tokens, "-K", "--config") || curlSyntax.parse(tokens[1:]).has("--config")) {
		return true
	}
	if name == "wget" && (optionPresent(tokens, "--config", "-i", "--input-file") || wgetSyntax.parse(tokens[1:]).has("--config", "-i", "--input-file")) {
		return true
	}
	return false
}

// valueIsPathLike reports whether an option value names a filesystem path the
// caller controls (an absolute path, a ./ or ../ relative path, or any value
// containing a slash) rather than a bare name resolved from a trusted search
// directory. It is used to tell an attacker-planted module/program path
// (`-engine ./evil.so`, `--pdf-engine=/tmp/x`) from a trusted bare name
// (`-provider legacy`, `--pdf-engine xelatex`) that loads from a system
// location the agent cannot write. A value only known at run time (a
// variable reference or a command substitution) can be either, so it counts
// as path-like.
func valueIsPathLike(v string) bool {
	if v == "" {
		return false
	}
	if hasVariableReference(v) || hasDynamicSubstitution(v) {
		return true
	}
	return strings.ContainsRune(v, '/') || strings.HasPrefix(v, ".")
}

// optionValue returns the value of option opt at tokens[i]: a fused
// `--opt=value`, or the following token for the separate `--opt value` form.
func optionValue(tokens []string, i int, opt string) (string, bool) {
	tok := tokens[i]
	if tok == opt {
		if i+1 < len(tokens) {
			return tokens[i+1], true
		}
		return "", true
	}
	if strings.HasPrefix(tok, opt+"=") {
		return tok[len(opt)+1:], true
	}
	return "", false
}

// pandocSyntax is pandoc's option grammar (pandoc 3): the short letters that
// take a value, every long option (pandoc accepts any unambiguous prefix, and
// an ambiguous one resolves to every candidate here), and the short letters
// that stand for a long option, so -L, -Lx.lua and -sLx.lua all read as
// --lua-filter.
var pandocSyntax = optSpec{
	short: "frtwoMdVHBATcFLD",
	long: longTable(
		"from read to write output data-dir metadata metadata-file defaults template variable wrap "+
			"toc-depth number-offset top-level-division extract-media resource-path include-in-header "+
			"include-before-body include-after-body highlight-style syntax-definition dpi eol columns tab-stop "+
			"pdf-engine pdf-engine-opt reference-doc request-header abbreviations indented-code-classes "+
			"default-image-extension filter lua-filter shift-heading-level-by base-header-level track-changes "+
			"reference-location markdown-headings slide-level email-obfuscation id-prefix title-prefix css "+
			"epub-subdirectory epub-cover-image epub-title-page epub-metadata epub-embed-font split-level "+
			"chunk-template epub-chapter-level ipynb-output bibliography csl citation-abbreviations log "+
			"print-default-template print-default-data-file print-highlight-style",
		"file-scope sandbox standalone ascii toc table-of-contents number-sections no-highlight preserve-tabs "+
			"self-contained embed-resources no-check-certificate strip-comments reference-links list-tables "+
			"listings incremental section-divs html-q-tags citeproc natbib biblatex mathml webtex mathjax katex "+
			"gladtex trace dump-args ignore-args verbose quiet fail-if-warnings bash-completion "+
			"list-input-formats list-output-formats list-extensions list-highlight-languages "+
			"list-highlight-styles version help"),
	alias: map[byte]string{
		'f': "--from", 'r': "--read", 't': "--to", 'w': "--write", 'o': "--output", 'M': "--metadata",
		'd': "--defaults", 'V': "--variable", 'H': "--include-in-header", 'B': "--include-before-body",
		'A': "--include-after-body", 'T': "--title-prefix", 'c': "--css", 'F': "--filter", 'L': "--lua-filter",
		'D': "--print-default-template",
	},
	abbrev:         true,
	ignoreDashDash: true,
}

// sshKeygenSyntax is ssh-keygen's option grammar: the short letters that take
// a value, so a library path fused into a cluster (`-vD lib.so`, `-qD./lib.so`)
// is read as the value of -D, and a word another option consumes (`-N -D`,
// where -D is the passphrase) is not.
var sshKeygenSyntax = optSpec{short: "abCDEFfGIJjMmNnOPRrSsTtVWwYzZ", ignoreDashDash: true}

// sshAddSyntax is ssh-add's option grammar (value-taking short letters).
var sshAddSyntax = optSpec{short: "EeHhSst", ignoreDashDash: true}

// pandocRunsProgram reports whether a pandoc invocation runs attacker-chosen
// code. `pandoc lua` is a Lua interpreter (pandoc's Lua exposes os.execute).
// --filter/-F names an external JSON filter, --lua-filter/-L a Lua script and
// --defaults/-d a defaults file whose filters list runs filters; all three
// run whatever they name, so any value escalates. -f/-r/-t/-w name a custom
// Lua reader or writer when the value is a .lua file or a path. --pdf-engine
// names the PDF backend pandoc runs: a bare engine name (`xelatex`) is a
// trusted PATH lookup, a path or run-time value runs that binary.
// --pdf-engine-opt hands words to that engine (`-shell-escape` lets a LaTeX
// document run shell commands), so any use escalates.
func pandocRunsProgram(tokens []string) bool {
	if len(tokens) > 1 && tokens[1] == "lua" {
		return true
	}
	for _, o := range pandocSyntax.parse(tokens[1:]).opts {
		switch {
		case o.is("--filter", "--lua-filter", "--defaults", "--pdf-engine-opt"):
			return true
		case o.is("--from", "--read", "--to", "--write") && o.has && pandocCustomFormat(o.value):
			return true
		case o.is("--pdf-engine") && o.has && valueIsPathLike(o.value):
			return true
		}
	}
	return false
}

// pandocCustomFormat reports whether a pandoc format value names a custom Lua
// reader or writer rather than a built-in format: a .lua file (with or without
// +/- extension toggles) or a path. Built-in format names have neither.
func pandocCustomFormat(v string) bool {
	return valueIsPathLike(v) || strings.Contains(strings.ToLower(v), ".lua")
}

// opensslLoadsModule reports whether an openssl invocation loads native code
// of the caller's choosing. -engine / -provider run a shared module's
// initializer on load; a bare module name (`-provider legacy`) resolves from
// the trusted system module directory, but a path value loads an
// attacker-planted .so, so only a path-like value escalates. -provider-path
// redirects that search directory itself, so any use escalates (a later bare
// name then loads from the attacker location). -config names a configuration
// file whose openssl_conf section can activate an arbitrary engine/provider
// module; the file is uninspectable here, so it fails closed like curl -K.
// The engine command loads modules itself: an engine id that is a path is
// loaded from that path, and -pre/-post control commands (SO_PATH:…, LOAD)
// drive the dynamic engine to load any library.
func opensslLoadsModule(tokens []string) bool {
	tokens = opensslSingleDash(tokens)
	if opensslEngineCommandLoads(tokens) {
		return true
	}
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-provider-path" || strings.HasPrefix(tok, "-provider-path="):
			return true
		case tok == "-config" || strings.HasPrefix(tok, "-config="):
			return true
		}
		if v, ok := optionValue(tokens, i, "-engine"); ok && valueIsPathLike(v) {
			return true
		}
		if v, ok := optionValue(tokens, i, "-provider"); ok && valueIsPathLike(v) {
			return true
		}
	}
	return false
}

// opensslSingleDash rewrites `--name` options to openssl's `-name`: OpenSSL's
// option parser accepts either spelling (`openssl dgst --engine x`).
func opensslSingleDash(tokens []string) []string {
	out := make([]string, len(tokens))
	for i, tok := range tokens {
		if i > 0 && len(tok) > 2 && strings.HasPrefix(tok, "--") {
			tok = tok[1:]
		}
		out[i] = tok
	}
	return out
}

// opensslEngineCommandLoads reports whether `openssl engine …` loads a library
// of the caller's choosing: any -pre/-post control command, or an engine id
// that is a path (or only known at run time). Listing (`openssl engine`,
// `-t -c`) and bare built-in ids (`rdrand`) load nothing from the caller.
func opensslEngineCommandLoads(tokens []string) bool {
	if len(tokens) < 2 || tokens[1] != "engine" {
		return false
	}
	for _, tok := range tokens[2:] {
		switch {
		case tok == "-pre" || tok == "-post" || strings.HasPrefix(tok, "-pre=") || strings.HasPrefix(tok, "-post="):
			return true
		case !strings.HasPrefix(tok, "-") && valueIsPathLike(tok):
			return true
		}
	}
	return false
}

// sqliteWritefileCall and sqliteVacuumInto locate the SQL forms of the sqlite3
// shell that write a file at a path the statement names: writefile(PATH, …)
// and VACUUM [schema] INTO PATH, the schema name bare or quoted in any SQL
// style. They match comment-free text in which `;` also stands for a line
// break (the tokenizer folds quoted newlines into it).
var (
	sqliteWritefileCall = regexp.MustCompile(`(?i)\bwritefile[\s;]*\([\s;]*`)
	sqliteVacuumInto    = regexp.MustCompile(`(?i)\bvacuum(?:[\s;]+(\w+|'(?:[^']|'')*'|"(?:[^"]|"")*"|\x60[^\x60]*\x60|\[[^\]]*\]))?[\s;]+into\b[\s;]*`)
	// The loose forms count every place a statement may name a write
	// target; one the strict forms cannot read fails closed.
	sqliteWritefileLoose = regexp.MustCompile(`(?i)\bwritefile\b`)
	// ATTACH [DATABASE] <file> AS <name> opens (and creates) the named file.
	sqliteAttachCall  = regexp.MustCompile(`(?i)\battach(?:[\s;]+database)?[\s;]*`)
	sqliteAttachLoose = regexp.MustCompile(`(?i)\battach\b`)
	sqliteVacuumLoose = regexp.MustCompile(`(?i)\bvacuum\b[\s;]*(\S*?)[\s;]*\binto\b`)
)

// sqliteInsertVerbs start a statement whose INTO names a table, not a file.
var sqliteInsertVerbs = map[string]bool{"insert": true, "replace": true}

// sqliteSeparateInsert reports whether a VACUUM … INTO match (group 1 the word
// between) is really `vacuum; insert into t …`: a statement break followed by
// an INSERT/REPLACE verb, whose INTO names a table. A break the tokenizer
// made from a newline reads the same, which only skips an INSERT statement.
func sqliteSeparateInsert(text string, m []int) bool {
	if len(m) < 4 || m[2] < 0 {
		return false
	}
	return sqliteInsertVerbs[strings.ToLower(text[m[2]:m[3]])] && strings.Contains(text[m[0]:m[2]], ";")
}

// sqliteAttachFollows reports whether rest, the text after an ATTACH file
// literal, continues with the AS keyword.
func sqliteAttachFollows(rest string) bool {
	if len(rest) < 2 || !strings.EqualFold(rest[:2], "as") {
		return false
	}
	if len(rest) == 2 {
		return true
	}
	c := rest[2]
	return c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z')
}

// sqliteAttachPath returns the file an ATTACH literal names: a `file:` URI is
// reduced to its path, and the in-memory and temporary databases (”, ':memory:')
// name no file.
func sqliteAttachPath(value string) (string, bool) {
	if value == "" || value == ":memory:" {
		return "", false
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(value), "file:"); ok {
		value = value[len(value)-len(rest):]
		if i := strings.IndexByte(value, '?'); i >= 0 {
			value = value[:i]
		}
		value = strings.TrimPrefix(value, "//")
		if value == "" || value == ":memory:" {
			return "", false
		}
	}
	return value, true
}

// sqliteSQLWriteTargets returns the paths SQL text writes through writefile(),
// VACUUM INTO and ATTACH DATABASE. Only an argument that is exactly one string literal names
// a path; anything else (a column, a parameter, a literal concatenated with
// || or another expression) is only known at run time and is reported as the
// dynamic marker, which fails closed.
func sqliteSQLWriteTargets(text string) []string {
	text = sqlCommentsBlanked(text)
	var out []string
	for _, form := range []struct {
		re, loose *regexp.Regexp
		end       string // characters that may follow a whole-literal argument
		attach    bool   // ATTACH: the literal must be followed by AS
	}{{sqliteWritefileCall, sqliteWritefileLoose, ",)", false}, {sqliteVacuumInto, sqliteVacuumLoose, ";", false}, {sqliteAttachCall, sqliteAttachLoose, "", true}} {
		var matches [][]int
		for _, m := range form.re.FindAllStringSubmatchIndex(text, -1) {
			if sqliteSeparateInsert(text, m) {
				continue
			}
			matches = append(matches, m)
		}
		loose := 0
		for _, m := range form.loose.FindAllStringSubmatchIndex(text, -1) {
			if !sqliteSeparateInsert(text, m) {
				loose++
			}
		}
		if len(matches) < loose {
			out = append(out, dynamicSubstToken)
		}
		for _, m := range matches {
			value, rest, ok := sqlLeadingLiteral(text[m[1]:])
			rest = strings.TrimLeft(rest, " \t\r\n")
			if ok && form.attach && sqliteAttachFollows(strings.TrimLeft(rest, ";")) {
				if path, named := sqliteAttachPath(value); named {
					out = append(out, path)
				}
				continue
			}
			if ok && !form.attach && (rest == "" || strings.ContainsRune(form.end, rune(rest[0]))) {
				out = append(out, value)
				continue
			}
			out = append(out, dynamicSubstToken)
		}
	}
	return out
}

// sqliteReadfileCall locates the SQL functions of the sqlite3 shell that read
// a file or directory tree at a path the statement names: readfile(PATH),
// fsdir(PATH) and lsdir(PATH).
var (
	sqliteReadfileCall  = regexp.MustCompile(`(?i)\b(?:readfile|fsdir|lsdir)[\s;]*\([\s;]*`)
	sqliteReadfileLoose = regexp.MustCompile(`(?i)\b(?:readfile|fsdir|lsdir)\b`)
)

// sqliteSQLReadTargets returns the paths SQL text reads through readfile()
// and friends. As for the write forms, only an argument that is exactly one
// string literal names a path; anything else is reported as the dynamic
// marker, which fails closed.
func sqliteSQLReadTargets(text string) []string {
	text = sqlCommentsBlanked(text)
	matches := sqliteReadfileCall.FindAllStringSubmatchIndex(text, -1)
	var out []string
	if len(matches) < len(sqliteReadfileLoose.FindAllStringIndex(text, -1)) {
		out = append(out, dynamicSubstToken)
	}
	for _, m := range matches {
		value, rest, ok := sqlLeadingLiteral(text[m[1]:])
		rest = strings.TrimLeft(rest, " \t\r\n")
		if ok && (rest == "" || strings.ContainsRune(",)", rune(rest[0]))) {
			out = append(out, value)
			continue
		}
		out = append(out, dynamicSubstToken)
	}
	return out
}

// sqliteWriteDotCommands are the sqlite3 shell dot-commands whose operands
// name a file the shell writes (or creates): output redirection, backups,
// the query and trace logs, a database clone, the database it opens and an
// archive it creates or extracts into.
var sqliteWriteDotCommands = []string{"output", "once", "save", "backup", "log", "trace", "clone", "open", "archive"}

// sqliteStreamDotCommands accept a stream or switch keyword in place of a file.
var sqliteStreamDotCommands = map[string]bool{"log": true, "trace": true}

// sqliteDotKeywords are .log / .trace operands that name a stream or a switch
// rather than a file.
var sqliteDotKeywords = map[string]bool{"stdout": true, "stderr": true, "off": true, "on": true}

// sqliteDotWriteTargets returns the files that sqlite3 shell input (an
// argument, a -cmd value or a script read on stdin) writes through write
// dot-commands, in any abbreviation (the shell resolves one letter too: `.o`
// writes like .output, `.t` like .trace). Every operand but a .log / .trace
// stream keyword counts, so `.backup main FILE` reports both words and an
// option word (`--readonly`, `-x`) is judged as a workspace path.
func sqliteDotWriteTargets(text string) []string {
	var out []string
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == ';' }) {
		line = strings.TrimLeft(line, " \t\r")
		if !strings.HasPrefix(line, ".") {
			continue
		}
		fields := strings.Fields(line[1:])
		if len(fields) < 2 {
			continue
		}
		name := strings.ToLower(fields[0])
		writes, onlyLog := false, true
		for _, cmd := range sqliteWriteDotCommands {
			if strings.HasPrefix(cmd, name) {
				writes = true
				onlyLog = onlyLog && sqliteStreamDotCommands[cmd]
			}
		}
		if !writes {
			continue
		}
		for _, arg := range fields[1:] {
			arg = strings.Trim(arg, `'"`)
			if arg == "" || (onlyLog && sqliteDotKeywords[strings.ToLower(arg)]) {
				continue
			}
			out = append(out, arg)
		}
	}
	return out
}

// sqlLeadingLiteral decodes the string literal ('…' or "…", the quote
// doubled to escape it) that text starts with and returns what follows it.
func sqlLeadingLiteral(text string) (value, rest string, ok bool) {
	if text == "" || (text[0] != '\'' && text[0] != '"') {
		return "", text, false
	}
	q := text[0]
	var b strings.Builder
	for i := 1; i < len(text); i++ {
		if text[i] != q {
			b.WriteByte(text[i])
			continue
		}
		if i+1 < len(text) && text[i+1] == q {
			b.WriteByte(q)
			i++
			continue
		}
		return b.String(), text[i+1:], true
	}
	return "", "", false
}

// sqlCommentsBlanked replaces SQL comments (/* … */ and -- up to a line break
// or the `;` the tokenizer leaves for one) outside string literals with a
// space, so keywords split by a comment still match. An unterminated comment
// runs to the end.
func sqlCommentsBlanked(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(text) {
				if text[j] == c {
					if j+1 < len(text) && text[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j < len(text) {
				j++
			}
			b.WriteString(text[i:j])
			i = j
		case strings.HasPrefix(text[i:], "/*"):
			end := strings.Index(text[i+2:], "*/")
			b.WriteByte(' ')
			if end < 0 {
				return b.String()
			}
			i += end + 4
		case strings.HasPrefix(text[i:], "--"):
			end := strings.IndexAny(text[i:], "\n;")
			b.WriteByte(' ')
			if end < 0 {
				return b.String()
			}
			i += end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// gitApplyUnsafeDirectories reports whether git apply arguments carry
// --unsafe-paths (any unambiguous prefix, --uns…), which lets the patch write
// outside the work tree, and returns the --directory values (--dir… with
// =value or the next word). A directory option without a value is the
// dynamic marker.
func gitApplyUnsafeDirectories(args []string) (unsafe bool, dirs []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case gitLongOpt(a, "unsafe-paths", 3):
			unsafe = true
		case gitLongOpt(a, "no-unsafe-paths", 6):
			unsafe = false
		case gitLongOpt(a, "directory", 3):
			if _, v, ok := strings.Cut(a, "="); ok {
				dirs = append(dirs, v)
			} else if i+1 < len(args) {
				i++
				dirs = append(dirs, args[i])
			} else {
				dirs = append(dirs, dynamicSubstToken)
			}
		}
	}
	return unsafe, dirs
}

// gitGrepValueShorts are the git grep short options that consume the rest of
// their cluster (or the next word) as a value, so letters after them are not
// options.
const gitGrepValueShorts = "efABCm"

// gitGrepOpensPager reports whether git grep arguments ask for the matching
// files to be opened in a pager: -O with an optional fused program (also
// inside a cluster such as -nO), or --open-files-in-pager and its
// unambiguous abbreviations (--op…).
func gitGrepOpensPager(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			return false
		case strings.HasPrefix(a, "--"):
			if gitLongOpt(a, "open-files-in-pager", 2) {
				return true
			}
		case isShortFlagToken(a):
			for j, c := range a[1:] {
				if c == 'O' {
					return true
				}
				if strings.ContainsRune(gitGrepValueShorts, c) {
					if j == len(a)-2 {
						i++ // value is the next word
					}
					break
				}
			}
		}
	}
	return false
}

// gitWorktreeWriteTargets returns the destination path operands of
// `git worktree add` (the path) and `git worktree move` (the destination).
func gitWorktreeWriteTargets(args []string) []string {
	if len(args) == 0 || (args[0] != "add" && args[0] != "move") {
		return nil
	}
	var operands []string
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			operands = append(operands, args[i+1:]...)
			i = len(args)
		case a == "-b" || a == "-B" || a == "--reason":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			operands = append(operands, a)
		}
	}
	if args[0] == "add" {
		if len(operands) == 0 {
			return []string{dynamicSubstToken}
		}
		return operands[:1]
	}
	if len(operands) < 2 {
		return []string{dynamicSubstToken}
	}
	return operands[1:2]
}

// gitExplicitDiffProgram reports whether a diff-producing invocation asks for
// an external diff driver or textconv filter on the command line (including
// unambiguous abbreviations of --ext-diff and --textconv), which runs a
// configured program whatever the repository state.
func gitExplicitDiffProgram(tokens []string) bool {
	for _, tok := range tokens[1:] {
		if tok == "--" {
			break
		}
		if gitLongOpt(tok, "ext-diff", 3) || gitLongOpt(tok, "textconv", 3) {
			return true
		}
	}
	return false
}

// longOptionAbbreviated reports whether any token is the GNU long option full
// (or an unambiguous-prefix abbreviation of it, which getopt_long accepts),
// with or without an =value. An ambiguous prefix is a tool error, so flagging
// it costs nothing.
func longOptionAbbreviated(tokens []string, full string) bool {
	for _, tok := range tokens[1:] {
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "--") {
			continue
		}
		name, _, _ := strings.Cut(tok[2:], "=")
		if name != "" && strings.HasPrefix(full, name) {
			return true
		}
	}
	return false
}

// sshConfigOptionRunsProgram reports whether an ssh_config keyword given via
// -o (as "Key=value" or "Key value") makes the client run a program or load a
// library.
func sshConfigOptionRunsProgram(opt string) bool {
	key := strings.ToLower(strings.TrimLeft(opt, " \t"))
	if end := strings.IndexAny(key, "= \t"); end >= 0 {
		key = key[:end]
	}
	switch key {
	case "proxycommand", "localcommand", "knownhostscommand", "pkcs11provider",
		"securitykeyprovider", "xauthlocation", "include":
		return true
	}
	return false
}

// transferClientRunsProgram reports whether an ssh / scp / sftp / rsync
// invocation makes the client execute a local program or an attacker-chosen
// config file: -F config, -o ProxyCommand/LocalCommand/..., scp/sftp -S and -D
// program, rsync -e / --rsh remote-shell command. Short options are scanned
// through bundled clusters, where the first value-taking letter takes the rest
// of the word (or the next word) as its value.
func transferClientRunsProgram(name string, tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	// ssh stops reading options at the remote command, so a -F, -I or -o
	// belonging to that command (`ssh host grep -I x`) is not ssh's.
	spec := map[string]optSpec{"ssh": sshCommandSyntax, "scp": scpSyntax, "sftp": sftpSyntax, "rsync": rsyncSyntax}[name]
	for _, o := range spec.parse(tokens[1:]).opts {
		switch {
		case name == "rsync":
			// -e is --rsh; a missing value leaves no program named, which is
			// read as one that cannot be vouched for. An ambiguous prefix is
			// an rsync error and runs nothing.
			if o.unique() && o.is("--rsh") && rsyncTransportRunsProgram(o.value) {
				return true
			}
		case o.is("-F"):
			return true
		case name == "ssh" && o.is("-I"):
			// -I <lib> is the PKCS#11 provider library the client loads, the
			// short spelling of -o PKCS11Provider=.
			return true
		case o.is("-o") && sshConfigOptionRunsProgram(o.value):
			return true
		case (name == "scp" || name == "sftp") && o.is("-S", "-D"):
			return true
		}
	}
	return false
}

// rsyncTransportRunsProgram reports whether an rsync -e/--rsh value runs
// something other than a plain ssh transport. `-e ssh` and `-e 'ssh -p 2222'`
// are the everyday remote-shell spelling and stay network egress; a path, a
// different program, or an ssh invocation that itself loads a program
// (ProxyCommand, -F, …) is local code execution.
func rsyncTransportRunsProgram(val string) bool {
	words := tokenize(val)
	if len(words) == 0 {
		return true
	}
	if words[0] != "ssh" {
		return true
	}
	return transferClientRunsProgram("ssh", words)
}

func optionPresent(tokens []string, options ...string) bool {
	for _, tok := range tokens[1:] {
		for _, option := range options {
			if tok == option || strings.HasPrefix(tok, option+"=") || (len(option) == 2 && strings.HasPrefix(tok, option) && len(tok) > 2 && tok[1] != '-') {
				return true
			}
		}
	}
	return false
}

func syntaxCheckArgumentsOnly(tokens []string, flags ...string) bool {
	operands := 0
	for _, tok := range tokens[1:] {
		if hasAny(flags, tok) || interpreterInfoFlags[tok] || tok == "--" {
			continue
		}
		if strings.HasPrefix(tok, "-") {
			return false
		}
		operands++
	}
	return operands == 1
}

func hostInspectorMutates(name string, tokens []string) bool {
	if gpgMutatesKeyring(name, tokens) || killByNameBroadcasts(name, tokens) || jqDumpsEnvironment(name, tokens) || psShowsEnvironment(name, tokens) {
		return true
	}
	switch name {
	case "sysctl":
		for _, tok := range tokens[1:] {
			if strings.Contains(tok, "=") {
				return true
			}
		}
	case "hostname":
		for _, tok := range tokens[1:] {
			if !strings.HasPrefix(tok, "-") {
				return true
			}
		}
	case "ip":
		return hasAny(tokens, "add", "delete", "del", "set", "replace", "change", "flush", "restore", "exec")
	case "ifconfig":
		return len(tokens) > 2 && !networkInfoQuery(tokens)
	}
	return false
}

func formattingMutates(name string, tokens []string) bool {
	switch name {
	case "gofmt", "goimports", "gofumpt", "shfmt":
		return optionPresent(tokens, "-w", "--write")
	case "rustfmt", "black", "isort", "autopep8", "yapf", "stylua":
		return !networkInfoQuery(tokens) && !hasAny(tokens, "--check", "--diff")
	case "ruff":
		return hasAny(tokens, "--fix", "--fix-only") || (hasAny(tokens, "format") && !hasAny(tokens, "--check", "--diff"))
	case "go":
		return hasAny(tokens, "fmt") || (hasAny(tokens, "mod") && hasAny(tokens, "tidy", "edit"))
	case "kill", "pkill", "killall", "bg", "fg", "ulimit":
		return !networkInfoQuery(tokens) && len(tokens) > 1
	case "gcc", "g++", "cc", "c++", "clang", "clang++":
		return !networkInfoQuery(tokens) && !hasAny(tokens, "-E", "-fsyntax-only")
	case "docker", "docker-compose", "podman", "nerdctl":
		_, verb := containerVerb(containerVerbPath(name, tokens))
		return hasAny([]string{"down", "stop", "rm", "kill", "pause", "unpause", "restart", "rename", "update", "start"}, verb)
	}
	return false
}

func commandOnlyReads(name string, tokens []string) bool {
	switch name {
	case "sed":
		return !sedInPlace(tokens) && !sedRunsShellCode(tokens) && !sedHasFileIO(tokens)
	case "tar":
		if tarListsOnly(tokens) {
			return !tarRunsCommand(tokens)
		}
	case "unzip":
		return hasAny(tokens, "-l", "-v", "-Z")
	case "7z", "7za", "7zz":
		return len(tokens) > 1 && tokens[1] == "l"
	}
	return false
}

// tarListsOnly reports whether a tar invocation only lists an archive: a
// `--list` long option, or a short cluster whose mode letters (the letters
// before the first value-taking one) include `t` and no creating, extracting
// or modifying mode. Letters after a value-taking letter are that option's
// attached value (`-C/etc`, `-cftest.tar`), not further flags.
func tarListsOnly(tokens []string) bool {
	args := tokens[1:]
	list := false
	for _, o := range tarOptions.parse(args).opts {
		switch {
		case o.is("-t"):
			list = true
		case o.is("-c", "-x", "-r", "-u", "-A", "-d"):
			return false
		case o.is("--list") && args[o.at] == "--list":
			list = true
		}
	}
	return list
}

// sedOptions is the GNU sed option grammar: -e, -f and -l take a value, -i
// takes only a fused suffix, and long options may be abbreviated (`--in` is
// `--in-place`). `--` is not an end of options here, so nothing after it hides
// from the predicates built on it.
var sedOptions = optSpec{
	short:         "efl",
	shortOptional: "i",
	long: longTable("expression file line-length", "in-place binary debug follow-symlinks help null-data posix quiet "+
		"regexp-extended sandbox separate silent unbuffered version zero-terminated"),
	abbrev:         true,
	ignoreDashDash: true,
}

func sedInPlace(tokens []string) bool {
	return sedOptions.parse(tokens[1:]).has("-i", "--in-place")
}

// sedInPlaceFiles returns the files `sed -i` edits: every operand except the
// script, which is the first operand unless -e/--expression/-f/--file gave
// one. A file name may hold spaces or other script-looking characters.
func sedInPlaceFiles(tokens []string) []string {
	r := sedOptions.parse(tokens[1:])
	files := r.args()
	if !r.has("-e", "--expression", "-f", "--file") && len(files) > 0 {
		files = files[1:]
	}
	return files
}

// scriptInPlaceFiles returns the files `perl -i` / `ruby -i` edit in place:
// the operands after the program text. The program is the -e/-E text, or the
// first operand when none was given. Without -i nothing is written.
func scriptInPlaceFiles(tokens []string) []string {
	inPlace, haveProgram := false, false
	var operands []string
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "--":
			operands = append(operands, tokens[i+1:]...)
			i = len(tokens)
		case isShortFlagToken(tok):
			cluster := tok[1:]
		letters:
			for k, c := range cluster {
				last := k == len(cluster)-1
				switch {
				case c == 'i':
					inPlace = true // the rest of the cluster is the backup suffix
					break letters
				case c == 'e' || c == 'E':
					haveProgram = true
					if last {
						i++ // the program text is the next word
					}
					break letters
				case strings.ContainsRune("IrMmxVCDdF", c):
					if last && strings.ContainsRune("Ir", c) {
						i++ // separated include path / library
					}
					break letters // the rest of the cluster is this option's value
				}
			}
		case strings.HasPrefix(tok, "-"):
		default:
			operands = append(operands, tok)
		}
	}
	if !inPlace {
		return nil
	}
	if !haveProgram && len(operands) > 0 {
		operands = operands[1:]
	}
	return operands
}

// sedSkipBracket advances past a sed regex bracket expression `[...]` starting
// at s[j] == '[', respecting leading `^`/`]` and POSIX character classes
// (`[:...:]`, `[=...=]`, `[. .]`) so a delimiter inside `[...]` is never
// mistaken for the end of a regex address or `s///` pattern.
func sedSkipBracket(s string, j int) int {
	k := j + 1
	if k < len(s) && s[k] == '^' {
		k++
	}
	if k < len(s) && s[k] == ']' {
		k++
	}
	for k < len(s) {
		if s[k] == '[' && k+1 < len(s) && (s[k+1] == ':' || s[k+1] == '=' || s[k+1] == '.') {
			closePair := string([]byte{s[k+1], ']'})
			if end := strings.Index(s[k+2:], closePair); end >= 0 {
				k = k + 2 + end + 2
				continue
			}
		}
		if s[k] == ']' {
			return k + 1
		}
		k++
	}
	return j + 1
}

type sedScriptScan struct {
	subFlags     []string
	hasFileIO    bool
	writeTargets []string
	exec         bool // has the e command; only a strict scan tells
}

// sedScanScript walks a sed script statement by statement, skipping GNU and
// POSIX addresses (numeric, $, first~step, /re/I, \cREc, ranges with +N/~N,
// and ! negation) and respecting s<delim>...<delim>...<delim> and y<delim>...
// delimiter boundaries before splitting on `;`, `{`, `}`, or newlines.
//
// A strict scan is for a word that is known to be the script. It reads it as
// GNU sed does, where the argument of a command may follow without a space:
// `1etouch x` runs touch, and `wx` writes x. Of any other word that would make
// a command: README.md. The tokenizer writes a line break inside quotes as a
// semicolon, so here every semicolon may end a line.
func sedScanScript(script string, strict bool) sedScriptScan {
	var res sedScriptScan
	skipWS := func(i int) int {
		for i < len(script) && (script[i] == ' ' || script[i] == '\t') {
			i++
		}
		return i
	}
	comment := false // there was one, so where the lines end is not known
	for i := 0; i < len(script); {
		i = skipWS(i)
		if i >= len(script) {
			break
		}
		if script[i] == ';' || script[i] == '{' || script[i] == '}' || script[i] == '\n' {
			i++
			continue
		}
		if script[i] == '#' {
			// tokenizeMarked rewrites '\n' to ';' inside quoted arguments, so
			// stop comments on ';' in both modes to keep subsequent statements
			// visible to flag/exec checks.
			if strict {
				comment = true
			}
			nl := strings.IndexAny(script[i:], ";\n")
			if nl < 0 {
				return res
			}
			i += nl + 1
			continue
		}
		// Optional address range [addr1[,addr2]][!...]
		if end, ok := sedAddressEnd(script, i); ok {
			i = skipWS(end)
			if i < len(script) && script[i] == ',' {
				i = skipWS(i + 1)
				if i < len(script) && (script[i] == '+' || script[i] == '~') {
					i++
					for i < len(script) && script[i] >= '0' && script[i] <= '9' {
						i++
					}
				} else if end2, ok := sedAddressEnd(script, i); ok {
					i = end2
				}
				i = skipWS(i)
			}
		}
		for i < len(script) && script[i] == '!' {
			i = skipWS(i + 1)
		}
		if i >= len(script) {
			break
		}
		cmd := script[i]
		switch cmd {
		case '{', '}', ';', '\n':
			i++
			continue
		case 's', 'y':
			if i+1 >= len(script) {
				i++
				continue
			}
			delim := script[i+1]
			if delim == '\n' || delim == '\\' {
				i++
				continue
			}
			j := i + 2
			seps := 0
			for j < len(script) {
				if script[j] == '\\' && j+1 < len(script) {
					j += 2
					continue
				}
				if script[j] == delim {
					seps++
					if seps == 2 {
						j++
						break
					}
					j++
					continue
				}
				if cmd == 's' && seps == 0 && script[j] == '[' {
					j = sedSkipBracket(script, j)
					continue
				}
				j++
			}
			if seps == 2 && cmd == 's' {
				// Scan flags until `;`, `}`, `\n`, or end; a `w` flag consumes
				// the write filename, but tokenizeMarked rewrites `\n` to `;`
				// inside quoted arguments, so stop on `;` as well so any
				// subsequent sed statement stays parsed.
				flagStart := j
				var fullWritePath string
				for j < len(script) && script[j] != ';' && script[j] != '}' && script[j] != '\n' {
					if script[j] == 'w' {
						line, _, _ := strings.Cut(script[j+1:], "\n")
						short, _, _ := strings.Cut(line, ";")
						if strict {
							fullWritePath = strings.TrimSpace(line)
						}
						j += 1 + len(short)
						break
					}
					j++
				}
				flags := script[flagStart:j]
				res.subFlags = append(res.subFlags, flags)
				if _, path, ok := strings.Cut(flags, "w"); ok {
					res.hasFileIO = true
					shortTarget := strings.TrimSpace(path)
					res.writeTargets = append(res.writeTargets, shortTarget)
					if fullWritePath != "" && fullWritePath != shortTarget {
						res.writeTargets = append(res.writeTargets, fullWritePath)
					}
				}
			}
			i = j
			continue
		case 'r', 'R', 'w', 'W':
			if strict {
				line, _, _ := strings.Cut(script[i+1:], "\n")
				short, _, _ := strings.Cut(line, ";")
				if strings.TrimSpace(line) != "" {
					res.hasFileIO = true
					if cmd == 'r' || cmd == 'R' {
						res.writeTargets = append(res.writeTargets, dynamicSubstToken)
					} else {
						res.writeTargets = append(res.writeTargets, strings.TrimSpace(short), strings.TrimSpace(line))
					}
				}
				i += 1 + len(short)
				continue
			}
			// File path follows whitespace or starts with a path character
			// (`w/tmp/x`, `w./out`); plain words like `README.md` are not sed commands.
			rest := script[i+1:]
			endRel := strings.IndexAny(rest, ";}\n")
			if endRel < 0 {
				endRel = len(rest)
			}
			arg := rest[:endRel]
			if len(arg) > 0 && (arg[0] == ' ' || arg[0] == '\t' || arg[0] == '/' || arg[0] == '.' || arg[0] == '~') {
				trimmed := strings.TrimSpace(arg)
				if trimmed != "" {
					res.hasFileIO = true
					if cmd == 'w' || cmd == 'W' {
						res.writeTargets = append(res.writeTargets, trimmed)
					} else {
						res.writeTargets = append(res.writeTargets, dynamicSubstToken)
					}
				}
			}
			i += 1 + endRel
			continue
		case 'a', 'i', 'c', 'e':
			if strict {
				res.exec = res.exec || cmd == 'e'
				// The text goes on to the end of the line, and behind it after
				// a backslash.
				for i < len(script) && script[i] != '\n' && script[i] != ';' {
					if script[i] == '\\' && !comment {
						i++
					}
					i++
				}
				continue
			}
			fallthrough
		case 'b', 't', 'T', 'v', ':':
			if strict {
				// A label, or a version, ends at a space, too, and the next command follows.
				i = skipWS(i + 1)
				for i < len(script) && strings.IndexByte(" \t;\n", script[i]) < 0 {
					i++
				}
				continue
			}
			fallthrough
		default:
			// Advance to the next statement boundary.
			for i < len(script) && script[i] != ';' && script[i] != '{' && script[i] != '}' && script[i] != '\n' {
				i++
			}
		}
	}
	return res
}

func sedSubstitutionFlags(script string) []string {
	return sedScanScript(script, false).subFlags
}

func sedHasFileIO(tokens []string) bool {
	for _, tok := range sedScriptTexts(tokens) {
		if sedScanScript(tok, false).hasFileIO {
			return true
		}
	}
	for _, script := range sedScripts(tokens) {
		if sedScanScript(script, true).hasFileIO {
			return true
		}
	}
	return false
}

// sedScripts returns the words that sed takes for its script: the values of
// -e, or else the first operand, unless a file (-f) has it. The one after an empty operand counts too,
// as BSD sed has the suffix in `sed -i ” SCRIPT` in a word of its own.
func sedScripts(tokens []string) []string {
	r := sedOptions.parse(tokens[1:])
	var scripts []string
	for _, o := range r.opts {
		if o.has && o.is("-e", "--expression") {
			scripts = append(scripts, o.value)
		}
	}
	if len(scripts) > 0 || r.has("-f", "--file") {
		return scripts
	}
	operands := r.args()
	if len(operands) > 1 && operands[0] == "" {
		return operands[:2]
	}
	return operands[:min(len(operands), 1)]
}

// sedScriptTexts returns every word of a sed command line that may hold script
// text. Any word can (the script is usually the first operand, and the
// predicates are cautious about the rest), so it returns them all; a script
// fused into the option that introduces it (`-es/a/b/w`, `--expression=p`)
// is returned without the option.
func sedScriptTexts(tokens []string) []string {
	words := append([]string(nil), tokens[1:]...)
	for _, o := range sedOptions.parse(tokens[1:]).opts {
		if o.has && o.end == o.at && o.is("-e", "--expression") {
			words[o.at] = o.value
		}
	}
	return words
}

// pythonModuleFiles returns the workspace files `python -m NAME` can run:
// -m puts the current directory first on sys.path, so NAME.py and
// NAME/__main__.py (dots as path separators) execute ahead of an installed
// module of the same name.
func pythonModuleFiles(args []string) []string {
	r := pythonOptions.parse(args)
	for _, o := range r.opts {
		// Options in front of -m are the interpreter's; everything after
		// the module name is the module's own argv, whatever it looks like.
		if o.is("-c") {
			return nil // inline code: no module is imported by -m
		}
		if !o.has || !o.is("-m") {
			continue
		}
		parts := strings.Split(o.value, ".")
		path := strings.Join(parts, "/")
		files := []string{path + ".py", path + "/__main__.py", path + "/__init__.py"}
		// Importing a dotted module imports each parent package first.
		for i := 1; i < len(parts); i++ {
			files = append(files, strings.Join(parts[:i], "/")+"/__init__.py")
		}
		return files
	}
	return nil
}

// pythonOptions is the interpreter's own option grammar: -m, -c, -W, -X and -Q
// take a value (possibly the rest of a cluster such as -Bm), and the first
// operand is the script.
var pythonOptions = optSpec{posix: true, short: "mcWXQ",
	long: longTable("check-hash-based-pycs", "help help-env help-xoptions help-all version")}

// pythonInterpreterName reports whether name is a Python interpreter,
// including versioned spellings (python3.11, pypy3) and build variants
// (free-threaded python3.13t, debug python3.13d and python3.13-debug).
func pythonInterpreterName(name string) bool {
	for _, base := range []string{"python", "pypy"} {
		if rest, ok := strings.CutPrefix(name, base); ok {
			for _, suffix := range []string{"-debug", "-dbg"} {
				rest = strings.TrimSuffix(rest, suffix)
			}
			if version := strings.TrimRight(rest, "tdmu"); version != "" {
				rest = version
			}
			return strings.Trim(rest, "0123456789.") == ""
		}
	}
	return false
}

func executionFileTargets(name string, tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	if pythonInterpreterName(name) {
		return pythonModuleFiles(tokens[1:])
	}
	var options []string
	// commandOptions take a debugger/editor command string whose `source`
	// style commands load a script file.
	var commandOptions []string
	switch name {
	case "awk", "gawk", "mawk", "nawk":
		// -f/--file name the awk program; -i/--include and -l/--load pull
		// in more awk source or extension libraries.
		options = []string{"-l", "--load", "-f", "--file", "-i", "--include", "-E", "--exec"}
	case "sed":
		options = []string{"-f", "--file"}
	case "emacs":
		options = []string{"--script", "-l", "--load", "-x"}
	case "vi", "vim", "view", "ex", "rvim", "gvim", "nvim":
		// -S sources a session script, -u a vimrc, -s a keystroke script; nvim
		// -l runs a Lua file. -c/--cmd and +cmd run ex commands.
		options = []string{"-S", "-u", "-U", "-s"}
		if name == "nvim" {
			options = append(options, "-l")
		}
		commandOptions = []string{"-c", "--cmd"}
	case "make", "gmake":
		options = []string{"-f", "--file", "--makefile"}
	case "just":
		options = []string{"-f", "--justfile"}
	case "gdb":
		options = []string{"-x", "--command", "-ix", "--init-command"}
		commandOptions = []string{"-ex", "--eval-command", "-iex", "--init-eval-command"}
	case "lldb":
		options = []string{"-s", "--source", "-S", "--source-before-file", "-k", "--source-on-crash", "-K", "--source-on-crash-before-file"}
		commandOptions = []string{"-o", "--one-line", "-O", "--one-line-before-file"}
	case "rg":
		options = []string{"--pre"}
	case "tar":
		options = []string{"-I", "--use-compress-program", "--to-command", "--checkpoint-action"}
	case "node":
		options = []string{"--require", "-r", "--import", "--loader", "--experimental-loader"}
	case "ruby":
		// -rlibrary (fused or separate) loads and runs a Ruby file.
		options = []string{"-r"}
	case "gcc", "cc", "g++", "c++", "clang", "clang++":
		options = []string{"-fplugin", "-specs", "--specs", "-wrapper", "-load"}
	case "go":
		options = []string{"-toolexec"}
	case "protoc":
		options = []string{"--plugin"}
	case "psql":
		// -f/--file name a script whose \! and \copy ... program
		// meta-commands run local programs.
		options = []string{"-f", "--file"}
	case "sqlite3":
		var out []string
		for i, tok := range tokens[1:] {
			parts := strings.Fields(tok)
			if len(parts) > 1 && hasAny([]string{".read", ".load"}, parts[0]) {
				out = append(out, parts[1])
			}
			// -init FILE runs the file's SQL and dot-commands at startup.
			if (tok == "-init" || tok == "--init") && i+1 < len(tokens[1:]) {
				out = append(out, tokens[1:][i+1])
			}
		}
		return out
	}
	all := append(append([]string(nil), commandOptions...), options...)
	spec := valueOptionSpec(all, executionValueLetters[name])
	args := tokens[1:]
	var out []string
	for i := 0; i < len(args); {
		tok := args[i]
		if len(tok) > 1 && tok[0] == '+' && hasAny(commandOptionOwners, name) {
			out = append(out, sourceCommandFiles(tok[1:])...)
			i++
			continue
		}
		if len(tok) < 2 || tok[0] != '-' {
			i++
			continue
		}
		opts, next := spec.option(args, i)
		i = next
	options:
		for _, o := range opts {
			if !o.has || !o.unique() {
				continue
			}
			for _, option := range all {
				if !o.is(option) {
					continue
				}
				if o.value == "" {
					break options
				}
				if hasAny(commandOptions, option) {
					out = append(out, sourceCommandFiles(o.value)...)
					break options
				}
				value := o.value
				if name == "tar" {
					value = strings.TrimPrefix(value, "exec=")
				}
				if name == "protoc" {
					if _, path, ok := strings.Cut(value, "="); ok {
						value = path
					}
				}
				if words := tokenize(value); len(words) > 0 {
					out = append(out, words[0])
				}
				break options
			}
		}
	}
	return out
}

// executionValueLetters are the value-taking short letters of a tool beyond
// the program-loading options executionFileTargets looks for, so a cluster such
// as `awk -vf=1` is not read as `-f`.
var executionValueLetters = map[string]string{
	"awk": "vFeEW", "gawk": "vFeEW", "mawk": "vFeEW", "nawk": "vFeEW",
	"sed":  "el",
	"make": "CIoW", "gmake": "CIoW",
}

// valueOptionSpec builds the grammar of a tool from the options that take a
// value and that a caller looks for: two-character options are short letters,
// `--name` options are long ones, and longer single-dash options are exact
// words. extraShort adds value-taking letters the caller does not look for.
// Long options may be abbreviated to two characters, and `--` ends nothing, so
// the scan sees every word.
func valueOptionSpec(options []string, extraShort string) optSpec {
	spec := optSpec{short: extraShort, long: make(map[string]bool), abbrev: true, minAbbrev: 2, ignoreDashDash: true}
	for _, o := range options {
		switch {
		case strings.HasPrefix(o, "--"):
			spec.long[o[2:]] = true
		case len(o) == 2:
			spec.short += o[1:]
		default:
			spec.exact = append(spec.exact, o)
		}
	}
	return spec
}

// commandOptionOwners are the editors whose +CMD arguments run ex commands.
var commandOptionOwners = []string{"vi", "vim", "view", "ex", "rvim", "gvim", "nvim"}

// semanticWriteTargets extracts destinations that are not shell redirects.
// Uninspectable destination construction uses the dynamic marker and fails closed.
func semanticWriteTargets(name string, tokens []string) []string {
	var targets []string
	if len(tokens) == 0 {
		return targets
	}
	if networkInfoQuery(tokens) {
		return targets
	}
	switch name {
	case "dd":
		for _, tok := range tokens[1:] {
			if value, ok := strings.CutPrefix(tok, "of="); ok {
				if value == "" {
					value = dynamicSubstToken
				}
				targets = append(targets, value)
			}
		}
	case "gofmt", "goimports", "gofumpt", "shfmt":
		if formattingMutates(name, tokens) {
			for _, tok := range tokens[1:] {
				if !strings.HasPrefix(tok, "-") {
					targets = append(targets, tok)
				}
			}
		}
	case "gh":
		targets = append(targets, ghWriteTargets(tokens)...)
	case "git":
		// --output=FILE on the history/diff viewers and archive writes FILE;
		// archive also takes the short -o FILE / -oFILE spelling.
		switch sub, args := gitSubcommandAndArgs(tokens); sub {
		case "worktree":
			// `worktree add PATH` creates a directory tree at PATH and
			// `worktree move SRC DST` relocates one; PATH is a write target.
			targets = append(targets, gitWorktreeWriteTargets(args)...)
		case "archive":
			targets = append(targets, writeOption{spec: gitArchiveOptions, names: []string{"-o", "--output"}}.targets(args)...)
		case "apply":
			// With --unsafe-paths, --directory=DIR roots the patch outside
			// the work tree.
			if unsafe, dirs := gitApplyUnsafeDirectories(args); unsafe {
				targets = append(targets, dirs...)
			}
		case "format-patch":
			// -o/--output-directory names the directory the patch files are
			// written into; --output names a single file.
			targets = append(targets, writeOption{spec: gitFormatPatchOptions, names: []string{"-o", "--output", "--output-directory"}, endsAtDashDash: true}.targets(args)...)
		case "log", "show", "diff", "whatchanged", "range-diff", "shortlog":
			targets = append(targets, writeOption{spec: gitOutputOptions, names: []string{"--output"}, endsAtDashDash: true}.targets(args)...)
		}
	case "sed":
		for _, tok := range sedScriptTexts(tokens) {
			targets = append(targets, sedScanScript(tok, false).writeTargets...)
		}
		for _, script := range sedScripts(tokens) {
			targets = append(targets, sedScanScript(script, true).writeTargets...)
		}
		if sedInPlace(tokens) {
			targets = append(targets, sedInPlaceFiles(tokens)...)
		}
	case "perl", "ruby":
		targets = append(targets, scriptInPlaceFiles(tokens)...)
	case "tar":
		// -f / --file names the archive; creating, appending or updating
		// writes it (extracting and listing only read it).
		// --one-top-level=DIR extracts archive contents into DIR.
		for _, tok := range tokens[1:] {
			if tok == "--" {
				break
			}
			if name, val, ok := strings.Cut(tok, "="); ok && strings.HasPrefix(name, "--") {
				opt := strings.TrimPrefix(name, "--")
				if len(opt) >= 3 && strings.HasPrefix("one-top-level", opt) && val != "" {
					targets = append(targets, val)
				}
			}
		}
		r := tarOptions.parse(tokens[1:])
		if r.has("-c", "-r", "-u", "-A", "--create", "--append", "--update", "--catenate", "--concatenate") {
			for _, o := range r.opts {
				if o.has && o.is("-f", "--file") {
					targets = append(targets, o.value)
				}
			}
		}
	case "awk", "gawk", "mawk", "nawk":
		for _, tok := range tokens[1:] {
			if strings.ContainsAny(tok, "<>") || strings.Contains(tok, "getline") {
				targets = append(targets, dynamicSubstToken)
			}
		}
	case "sqlite3":
		for _, tok := range tokens[1:] {
			targets = append(targets, sqliteDotWriteTargets(tok)...)
			targets = append(targets, sqliteSQLWriteTargets(tok)...)
		}
	case "xxd":
		if hasAny(tokens, "-r", "-revert") {
			var operands []string
			for _, tok := range tokens[1:] {
				if !strings.HasPrefix(tok, "-") {
					operands = append(operands, tok)
				}
			}
			if len(operands) > 1 {
				targets = append(targets, operands[len(operands)-1])
			}
		}
	}
	if wo, ok := writeOptions[name]; ok {
		targets = append(targets, wo.targets(tokens[1:])...)
	}
	if name == "curl" || name == "wget" {
		r := writeOptions[name].spec.parse(tokens[1:])
		dir := "."
		dirOptions := []string{"--output-dir"}
		if name == "wget" {
			dirOptions = []string{"-P", "--directory-prefix"}
		}
		for _, o := range r.opts {
			if o.has && o.is(dirOptions...) {
				dir = o.value
			}
		}
		for i, target := range targets {
			if target != "-" && dir != "." && !filepath.IsAbs(target) {
				targets[i] = filepath.Join(dir, target)
			}
		}
		// Without an explicit name the file is named after the URL.
		if (name == "wget" && !r.has("--output-document")) || (name == "curl" && r.has("-O", "--remote-name", "--remote-name-all")) {
			found := false
			for _, tok := range tokens[1:] {
				u, err := url.Parse(tok)
				if err == nil && u.Scheme != "" && u.Host != "" {
					base := filepath.Base(u.Path)
					if base == "." || base == "/" {
						base = "index.html"
					}
					targets = append(targets, filepath.Join(dir, base))
					found = true
				}
			}
			if !found {
				targets = append(targets, dynamicSubstToken)
			}
		}
	}
	return targets
}

// writeOption describes where a tool puts files it is told about: its option
// grammar and the canonical names of the options whose value is a path the
// tool writes.
type writeOption struct {
	spec  optSpec
	names []string
	// endsAtDashDash stops the scan at `--`. By default the scan reads every
	// word, so an option cannot hide behind a terminator.
	endsAtDashDash bool
}

// targets returns the paths the named options of args write. An option that
// should carry a path but has none (the arguments end first) writes somewhere
// unknown.
func (w writeOption) targets(args []string) []string {
	spec := w.spec
	spec.ignoreDashDash = !w.endsAtDashDash
	var out []string
	for _, o := range spec.parse(args).opts {
		switch {
		case !o.is(w.names...):
		case o.has:
			out = append(out, o.value)
		case o.takes:
			out = append(out, dynamicSubstToken)
		}
	}
	return out
}

// writeOptions are the tools whose options name an output file or directory.
var writeOptions = map[string]writeOption{
	"curl":    {spec: curlSyntax, names: []string{"-o", "--output", "-D", "--dump-header", "-c", "--cookie-jar", "--trace", "--trace-ascii"}},
	"wget":    {spec: wgetSyntax, names: []string{"--output-document", "-o", "--output-file", "-a", "--append-output"}},
	"sort":    {spec: sortOptions, names: []string{"-o", "--output"}},
	"gcc":     {spec: gccOptions, names: []string{"-o"}},
	"g++":     {spec: gccOptions, names: []string{"-o"}},
	"cc":      {spec: gccOptions, names: []string{"-o"}},
	"c++":     {spec: gccOptions, names: []string{"-o"}},
	"clang":   {spec: gccOptions, names: []string{"-o"}},
	"clang++": {spec: gccOptions, names: []string{"-o"}},
	"gpg":     {spec: gpgOptions, names: []string{"-o", "--output"}},
	"gpg2":    {spec: gpgOptions, names: []string{"-o", "--output"}},
	"find":    {spec: findOptions, names: []string{"-fprint", "-fprint0", "-fprintf"}},
	"cp":      {spec: cpOptions, names: []string{"-t", "--target-directory"}},
	"mv":      {spec: cpOptions, names: []string{"-t", "--target-directory"}},
	"install": {spec: modeOptions["install"], names: []string{"-t", "--target-directory"}},
	"tar":     {spec: tarOptions, names: []string{"-C", "--directory"}},
	"rsync":   {spec: rsyncOptions, names: []string{"--write-batch", "--only-write-batch", "--log-file"}},
	"unzip":   {spec: optSpec{short: "d"}, names: []string{"-d"}},
	"7z":      {spec: optSpec{short: "o"}, names: []string{"-o"}},
	"7za":     {spec: optSpec{short: "o"}, names: []string{"-o"}},
	"7zz":     {spec: optSpec{short: "o"}, names: []string{"-o"}},
	"pandoc":  {spec: pandocSyntax, names: []string{"-o", "--output", "--extract-media", "--log"}},
}

var (
	sortOptions = optSpec{
		short: "ktTSo",
		long: valueOpts("output key field-separator temporary-directory buffer-size parallel compress-program " +
			"files0-from random-source batch-size sort"),
		abbrev: true,
	}
	gccOptions  = optSpec{short: "o"}
	gpgOptions  = optSpec{short: "rpuo", long: valueOpts("output recipient local-user"), abbrev: true}
	findOptions = optSpec{exact: []string{"-fprint", "-fprint0", "-fprintf"}}
	cpOptions   = optSpec{short: "tS", long: valueOpts("target-directory suffix"), abbrev: true}

	// rsync writes the batch and log files named by these options on the
	// local side.
	rsyncOptions = optSpec{long: valueOpts("write-batch only-write-batch log-file"), abbrev: true, minAbbrev: 3}

	// git archive writes the file named by -o/--output; the history and diff
	// viewers write --output only, and git reads their abbreviation from four
	// characters on.
	gitArchiveOptions = optSpec{short: "o", long: valueOpts("output"), abbrev: true}
	gitOutputOptions  = optSpec{long: valueOpts("output"), abbrev: true, minAbbrev: 4}
	// gitFormatPatchOptions: an ambiguous prefix such as --outp resolves to
	// both output options, so it is a write target either way.
	gitFormatPatchOptions = optSpec{short: "o", long: valueOpts("output output-directory"), abbrev: true, minAbbrev: 4}
)
