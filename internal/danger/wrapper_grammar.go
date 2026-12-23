// Option grammar for the wrappers that run another command. One table
// (wrapperSpecs) and one parser serve the unwrapping in the classifier and the
// denylist matcher, so both agree on which word is the wrapped command, which
// options consume a value, and which option carries a shell command line
// (script -c, flock -c, env -S, watch) that is analysed as a command rather
// than skipped. Subcommand wrappers (nix, mise, direnv exec, asdf exec) are
// handled by subcommandWrapper.

package danger

import (
	"path/filepath"
	"strings"
)

// wrapperSpecs are the option grammars of the wrappers that run another
// command: which options consume a value (so the value is not mistaken for
// the wrapped command). They accept unambiguous long-option prefixes as
// getopt_long does; when several options share a prefix, the value-taking
// reading wins so its value is not read as the wrapped command.
var wrapperSpecs = map[string]optSpec{
	"timeout": wrapperGrammar("sk", nil, "signal kill-after", "foreground preserve-status verbose"),
	"stdbuf":  wrapperGrammar("ioe", nil, "input output error", ""),
	"nice":    wrapperGrammar("n", nil, "adjustment", ""),
	"ionice":  wrapperGrammar("cnpPu", nil, "class classdata pid pgid uid", "ignore"),
	"chrt": wrapperGrammar("TPD", nil, "sched-runtime sched-period sched-deadline",
		"pid batch deadline fifo idle other rr reset-on-fork max all-tasks verbose"),
	"taskset": wrapperGrammar("", nil, "", "cpu-list pid all-tasks"),
	"flock": withAlias(wrapperGrammar("wEc", nil, "timeout wait conflict-exit-code command",
		"nonblock nb shared exclusive unlock close no-fork verbose"), 'c', "--command"),
	"script": withAlias(wrapperGrammar("cEIOBTmo", nil, "command echo log-in log-out log-io log-timing logging-format output-limit",
		"append flush force quiet return"), 'c', "--command"),
	"arch":   wrapperGrammar("", []string{"-arch", "-e", "-d"}, "", ""),
	"watch":  wrapperGrammar("n", nil, "interval equexit", "differences precise no-title beep errexit chgexit color exec no-linewrap"),
	"strace": wrapperGrammar("aAbeEIoOpPsSuX", nil, "output attach trace", ""),
	"sudo": wrapperGrammar("CDghprTtUu", nil, "user group chdir host prompt role type command-timeout other-user chroot close-from",
		"preserve-env login shell stdin non-interactive background askpass edit help list validate version "+
			"remove-timestamp reset-timestamp set-home bell preserve-groups"),
	"doas": wrapperGrammar("uC", nil, "", ""),
	// xargs and GNU parallel share one grammar. -i, -e and -l take an
	// optional value, which is only ever fused into the word: a bare `-e` or
	// `--replace` never takes the wrapped command as its value.
	"xargs":    xargsGrammar,
	"parallel": parallelGrammar,
	"xe":       xargsGrammar,
	"sem":      semGrammar,
	// env: -u NAME, -C DIR, -S STRING, -a NAME, -P PATH and their long
	// spellings.
	"env": withAlias(withAlias(wrapperGrammar("uCSaP", nil, "unset chdir split-string argv0", ""),
		'S', "--split-string"), 'u', "--unset"),
}

// semGrammar is the xargs grammar plus sem's own --id NAME option and its
// semaphore flags.
var semGrammar = optSpec{
	short:         xargsGrammar.short,
	shortOptional: xargsGrammar.shortOptional,
	long: longTable("max-lines max-args max-procs max-chars delimiter arg-file jobs id",
		"replace eof null exit interactive open-tty no-run-if-empty process-slot-var show-limits verbose fg wait semaphore"),
	abbrev: true,
}

// parallelGrammar is GNU parallel's option grammar, built from its documented
// option list. Value-taking options (--header, --colsep, --sshlogin, --jobs,
// …) must not leave their value to be read as the command, and boolean ones
// (--link, --pipepart, --tmux, --lb, …) must not swallow the command. Names
// match exactly (no abbreviations in this table): an option this table does
// not know reads as a flag, so the next word is the command and is classified
// rather than hidden.
var parallelGrammar = optSpec{
	short:         "aCdEIjJLnNPsS",
	shortOptional: "iel",
	long: longTable("arg-file arg-file-sep colsep delimiter eof env halt header jobs max-procs joblog load "+
		"max-args max-replace-args max-lines max-chars memfree memsuspend nice results res retries return "+
		"rpl sshlogin sshloginfile slf sshdelay tagstring template tmpl timeout tmpdir delay workdir wd "+
		"transfer-file transferfile tf basefile bf trc block block-size recstart recend compress-program "+
		"decompress-program sql sqlandworker sqlmaster sqlworker parset replace",
		"null quote shellquote verbose dry-run dryrun bar progress eta tty tag ctag keep-order group ungroup "+
			"line-buffer linebuffer lb pipe pipepart round-robin files fg bg citation will-cite semaphore sem wait "+
			"no-run-if-empty xapply link cat fifo tmux tmuxpane cleanup filter-hosts nonall onall interactive "+
			"silent resume retry-failed shebang shebang-wrap number-of-cores number-of-sockets number-of-threads "+
			"number-of-cpus plus use-cores-instead-of-threads use-sockets-instead-of-threads show-limits"),
}

var xargsGrammar = optSpec{
	short:         "ILnPsEdajN",
	shortOptional: "iel",
	long: longTable("max-lines max-args max-procs max-chars delimiter arg-file jobs",
		"replace eof null exit interactive open-tty no-run-if-empty process-slot-var show-limits verbose"),
	abbrev: true,
}

// wrapperOperands is the count of positional operands (priority, CPU list,
// lock file, typescript file) that precede the wrapped command.
var wrapperOperands = map[string]int{"chrt": 1, "taskset": 1, "flock": 1, "script": 1}

// wrapperGrammar builds the spec of a wrapper from its value-taking short
// letters, its single-dash value options, and its long options with and
// without a value.
func wrapperGrammar(short string, exact []string, longValue, longFlags string) optSpec {
	return optSpec{short: short, exact: exact, long: longTable(longValue, longFlags), abbrev: true}
}

// withAlias names a short option letter by a long option, so one canonical
// spelling matches both forms.
func withAlias(s optSpec, letter byte, long string) optSpec {
	alias := map[byte]string{letter: long}
	for k, v := range s.alias {
		alias[k] = v
	}
	s.alias = alias
	return s
}

// wrapperCarriesCommand reports whether the wrapper's `-c`/`--command` option
// carries a command string that the wrapper hands to a shell.
func wrapperCarriesCommand(name string) bool { return name == "flock" || name == "script" }

// wrapperStep is the result of reading one wrapper at the head of a command
// chain: where the wrapped command starts, the risk the wrapper itself
// imposes, and the shell command strings or assignments it carries.
type wrapperStep struct {
	name  string
	next  int
	floor RiskClass
	// payload is a command string the wrapper runs through a shell.
	payload string
	// splits holds `env -S` command lines; assigns holds env NAME=value
	// operands (also accepted by sudo).
	splits  []string
	assigns []string
	// script is the script file a project runner hands to its interpreter
	// (`uv run script.py`).
	script string
	// dir is the working directory the wrapper switches to before running
	// the command (`uv --directory DIR run`, `poetry -C DIR run`).
	dir string
}

// wrapperAt reads the wrapper that starts at tokens[i]. ok is false when the
// token is not a wrapper (or is a lookup such as `command -v`).
func wrapperAt(tokens []string, i int) (wrapperStep, bool) {
	name := commandName(tokens[i])
	step := wrapperStep{name: name, floor: Safe, next: i + 1}
	priv := privilegedWrappers[name]
	switch {
	case name == "command" && commandIsLookup(tokens[i+1:]):
		return step, false
	case priv || execWrappers[name]:
		if priv {
			step.floor = SystemWrite
		}
		step.readOptions(tokens, i+1)
		return step, true
	}
	return subcommandWrapper(name, tokens, i)
}

// readOptions walks the wrapper's options and fixed operands and leaves
// step.next at the wrapped command.
func (step *wrapperStep) readOptions(tokens []string, i int) {
	name := step.name
	spec := wrapperSpecs[name]
	from := i
loop:
	for i < len(tokens) {
		t := tokens[i]
		switch {
		case t == "--":
			i++
			break loop
		case name == "env" && t == "-":
			// Legacy POSIX synonym for `env -i`.
			i++
		case strings.HasPrefix(t, "-") && t != "-":
			opts, next := spec.option(tokens, i)
			for _, o := range opts {
				switch {
				case o.is("--split-string") && name == "env":
					step.splits = append(step.splits, o.value)
				case o.has && o.is("--command") && wrapperCarriesCommand(name):
					step.payload = o.value
				}
			}
			i = next
		case name == "env" && isAssignment(t), name == "sudo" && isAssignment(t):
			step.assigns = append(step.assigns, t)
			i++
		case (name == "timeout" || name == "nice" || name == "ionice") && isNumericish(t):
			i++ // timeout 5s / nice 10
		default:
			break loop
		}
	}
	for k := 0; k < wrapperOperands[name] && i < len(tokens); k++ {
		i++
	}
	switch name {
	case "flock":
		// `flock FILE -c COMMAND` carries the command after the lock file.
		if step.payload == "" && i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
			opts, next := spec.option(tokens, i)
			for _, o := range opts {
				if o.has && o.is("--command") {
					step.payload = o.value
					i = next
				}
			}
		}
	case "script":
		// Without -c the BSD form runs the operands after the typescript
		// file; either way the wrapper starts a shell and writes a file.
		step.floor = worstOf(step.floor, CodeExecution)
	case "watch":
		step.watchPayload(tokens, from, i)
		return
	case "parallel", "sem":
		if name == "sem" {
			// sem was an unknown verb before; keep that floor so unwrapping
			// it exposes the inner command without lowering a verdict.
			step.floor = worstOf(step.floor, Unknown)
		}
		step.parallelPayload(tokens, from, i)
	}
	if step.payload != "" {
		step.floor = worstOf(step.floor, CodeExecution)
		i = len(tokens)
	}
	step.next = i
}

// watchPayload decides how watch's command words run. Without -x/--exec,
// watch joins them and hands the string to `sh -c`, so a word carrying shell
// syntax is a command line and is analyzed as one; plain words are the
// command itself.
func (step *wrapperStep) watchPayload(tokens []string, from, i int) {
	step.next = i
	exec := false
	for _, t := range tokens[from:i] {
		if t == "--exec" || (strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && strings.ContainsRune(t, 'x')) {
			exec = true
		}
	}
	if exec || i >= len(tokens) {
		return
	}
	for _, t := range tokens[i:] {
		if strings.ContainsAny(t, " \t\n;|&<>()$`") {
			step.payload = strings.Join(tokens[i:], " ")
			step.floor = worstOf(step.floor, CodeExecution)
			step.next = len(tokens)
			return
		}
	}
}

// parallelPayload handles GNU parallel and sem. Unless -q/--quote is given
// they join their command words with spaces and run the line through a shell,
// so a word spelled like a separator (`parallel echo ';' rm -rf ~`) is a real
// separator there. The joined words, up to the first input-source marker
// (`:::`, `::::`), are analyzed as a command line. With -q/--quote the words
// stay literal.
func (step *wrapperStep) parallelPayload(tokens []string, from, i int) {
	for _, t := range tokens[from:i] {
		if t == "--quote" || (strings.HasPrefix(t, "--q") && strings.HasPrefix("--quote", t)) ||
			(strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && strings.ContainsRune(t, 'q')) {
			return
		}
	}
	words := tokens[i:]
	for k, t := range words {
		if strings.HasPrefix(t, ":::") {
			words = words[:k]
			break
		}
	}
	for _, t := range words {
		if operatorLookalikes[t] || strings.Contains(t, "\n") {
			step.payload = strings.Join(words, " ")
			return
		}
	}
}

// projectRunnerSpec reads the options in front of the command a project
// environment runner executes; none of them takes a value that could hide it.
var projectRunnerSpec = optSpec{posix: true}

// uvRunSpec is `uv run`'s option grammar: the value-taking options, so their
// values are not read as the command.
var uvRunSpec = optSpec{
	posix: true,
	short: "pw",
	long: longTable("with with-requirements with-editable python project directory env-file extra group "+
		"only-group package index default-index index-url extra-index-url find-links index-strategy "+
		"keyring-provider resolution prerelease exclude-newer config-file cache-dir link-mode "+
		"refresh-package reinstall-package upgrade-package no-binary-package no-build-package config-setting", ""),
}

// projectRunnerGlobals are the global option grammars of the project
// environment runners: the value-taking options that may sit between the
// runner and its verb, so their values are not read as the verb.
var projectRunnerGlobals = map[string]optSpec{
	"poetry":  {posix: true, short: "CP", long: longTable("directory project", "")},
	"pipenv":  {posix: true, long: longTable("python pypi-mirror", "")},
	"pdm":     {posix: true, short: "cp", long: longTable("config project", "")},
	"rye":     {posix: true},
	"hatch":   {posix: true, short: "ep", long: longTable("env project data-dir cache-dir config", "")},
	"uv":      uvGlobalSpec,
	"bundle":  {posix: true, short: "r", long: longTable("gemfile retry", "")},
	"bundler": {posix: true, short: "r", long: longTable("gemfile retry", "")},
}

// uvGlobalSpec is the grammar of the uv options that may precede its
// subcommand.
var uvGlobalSpec = optSpec{
	posix: true,
	long: longTable("directory project cache-dir config-file color python-preference allow-insecure-host "+
		"python index index-url extra-index-url default-index find-links", ""),
}

// projectRunSpec returns the option grammar of a project runner's run verb.
func projectRunSpec(name string) optSpec {
	switch name {
	case "uv":
		return uvRunSpec
	case "pdm":
		return pdmRunSpec
	}
	return projectRunnerSpec
}

// pdmRunSpec is `pdm run`'s option grammar: --venv NAME and -p/--project
// DIR take a value.
var pdmRunSpec = optSpec{posix: true, short: "p", long: longTable("venv project config", "")}

// projectRunnerDirectory returns the working directory a runner's options
// select (`poetry -C dir`, `uv --directory dir`, `uv run --directory dir`),
// or "". `--project` selects the project only; the working directory and the
// paths of the command's operands stay where they were.
func projectRunnerDirectory(name string, parsed ...optResult) string {
	if name != "poetry" && name != "uv" {
		return ""
	}
	dir := ""
	for _, r := range parsed {
		for _, o := range r.opts {
			isDir := o.is("--directory") || (name == "poetry" && o.is("-C"))
			switch {
			case !isDir:
			case o.has:
				dir = o.value
			default:
				dir = "$" // a directory option without a value: unknown
			}
		}
	}
	return dir
}

// subcommandWrapper recognises tools that run a command only for certain
// subcommands: `asdf exec`, `direnv exec DIR`, `mise|rtx exec|x … --`,
// `nix run|shell|develop`, and `nix-shell`.
func subcommandWrapper(name string, tokens []string, i int) (wrapperStep, bool) {
	step := wrapperStep{name: name, floor: Safe, next: len(tokens)}
	rest := tokens[i+1:]
	switch name {
	case "asdf":
		if len(rest) > 0 && rest[0] == "exec" {
			step.next = i + 2
			if step.next < len(tokens) && tokens[step.next] == "--" {
				step.next++
			}
			return step, true
		}
	case "direnv":
		// The directory's .envrc is evaluated before the command runs.
		if len(rest) > 0 && rest[0] == "exec" {
			step.floor = CodeExecution
			step.next = min(i+3, len(tokens))
			if step.next < len(tokens) && tokens[step.next] == "--" {
				step.next++
			}
			return step, true
		}
	case "poetry", "pipenv", "pdm", "rye", "hatch", "uv", "bundle", "bundler":
		// Project environment runners: `poetry run CMD`, `uv run CMD`,
		// `bundle exec CMD` execute CMD like direnv exec does.
		verb := "run"
		if name == "bundle" || name == "bundler" {
			verb = "exec"
		}
		// Global options (`poetry -C dir`, `pipenv --python 3.12`) may
		// precede the verb.
		// A `--` ends only the global options: the verb follows it.
		g := projectRunnerGlobals[name].parse(rest)
		verbAt := g.operandAt
		if verbAt < 0 && len(g.rest) > 0 {
			verbAt = len(rest) - len(g.rest)
		}
		if verbAt < 0 {
			break
		}
		if v := rest[verbAt]; v == verb || (verb == "exec" && v == "e") {
			step.floor = CodeExecution
			start := i + 1 + verbAt + 1
			r := projectRunSpec(name).parse(tokens[start:])
			switch {
			case r.operandAt >= 0:
				step.next = start + r.operandAt
			case len(r.rest) > 0:
				step.next = len(tokens) - len(r.rest)
			default:
				step.next = len(tokens)
			}
			// Lower-cased, not folded through FoldPathCase: a word read as a
			// script here is no longer judged as the command word, so a name
			// that is a script only after full folding stays the command and
			// keeps that stricter verdict.
			if step.next < len(tokens) && scriptFileExtensions[strings.ToLower(filepath.Ext(tokens[step.next]))] &&
				!strings.ContainsAny(tokens[step.next], "$`*?[{~") {
				// `uv run script.py` (also `sub/script.py`, `./script.py`)
				// runs the file with the project's interpreter: there is no
				// command word to judge, but the file is executed code for
				// the unread-script gate. A path the analysis cannot spell
				// out ($VAR, globs, ~) stays the command and is judged as one.
				step.script = tokens[step.next]
				step.next = len(tokens)
			}
			// A directory option moves the working directory of everything
			// the runner starts (see wrapperDirectory).
			step.dir = projectRunnerDirectory(name, g, r)
			return step, true
		}
	case "mise", "rtx":
		if len(rest) > 0 && (rest[0] == "exec" || rest[0] == "x") {
			step.floor = CodeExecution
			for j := i + 2; j < len(tokens); j++ {
				t := tokens[j]
				if t == "--" {
					step.next = j + 1
					return step, true
				}
				if t == "-c" || t == "--command" {
					if j+1 < len(tokens) {
						step.payload = tokens[j+1]
					}
					return step, true
				}
				if v, ok := strings.CutPrefix(t, "--command="); ok {
					step.payload = v
					return step, true
				}
				if v, ok := strings.CutPrefix(t, "--cd="); ok {
					step.dir = v
				}
				if t == "-C" || t == "--cd" {
					// The command runs in that directory (see wrapperDirectory).
					step.dir = "$" // no value: unknown
					if j+1 < len(tokens) {
						step.dir = tokens[j+1]
					}
				}
				if t == "-C" || t == "--cd" || t == "-j" || t == "--jobs" {
					j++
				}
			}
			return step, true
		}
	case "nix-shell":
		step.floor = CodeExecution
		for j := i + 1; j < len(tokens); j++ {
			t := tokens[j]
			if (t == "--run" || t == "--command") && j+1 < len(tokens) {
				step.payload = tokens[j+1]
				return step, true
			}
			for _, prefix := range []string{"--run=", "--command="} {
				if v, ok := strings.CutPrefix(t, prefix); ok {
					step.payload = v
					return step, true
				}
			}
		}
		return step, true
	case "nix":
		for j := i + 1; j < len(tokens); j++ {
			switch tokens[j] {
			case "run":
				step.floor = CodeExecution
				return step, true
			case "shell", "develop":
				step.floor = CodeExecution
				for k := j + 1; k < len(tokens); k++ {
					if tokens[k] == "-c" || tokens[k] == "--command" {
						step.next = k + 1
						return step, true
					}
					if tokens[k] == "--" {
						break
					}
				}
				return step, true
			}
		}
	}
	return step, false
}
