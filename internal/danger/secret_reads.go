package danger

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Reading a credential into the model's context leaks it as surely as an
// environment dump does, so references to secret-bearing environment
// variables and reads or writes of well-known credential files are
// system_write regardless of the verb that carries them.

// sensitiveEnvSuffixes end the name of an environment variable that carries a
// secret. They are matched as plain suffixes so the bare word (TOKEN) and the
// fused form (AUTHTOKEN) are covered along with the usual _TOKEN spelling.
var sensitiveEnvSuffixes = []string{
	"TOKEN", "SECRET", "SECRET_KEY", "API_KEY", "APIKEY", "PASSWORD", "PASSWD",
	"PASSPHRASE", "PRIVATE_KEY", "PRIVATEKEY", "ACCESS_KEY", "CREDENTIALS",
	"CREDENTIAL", "DATABASE_URL", "COOKIE", "WEBHOOK", "WEBHOOK_URL",
}

// sensitiveEnvNames are well-known secret-bearing variables whose names do not
// end in one of the suffixes above.
var sensitiveEnvNames = map[string]bool{
	"AWS_ACCESS_KEY_ID": true, "MYSQL_PWD": true, "REDIS_URL": true,
	"MONGODB_URI": true, "MONGO_URL": true, "SENTRY_DSN": true,
}

// sensitiveEnvName reports whether an environment variable name marks a
// secret. Environment names are upper case by convention; a name with lower
// case letters (a shell loop variable such as $token) is not treated as one.
func sensitiveEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	if sensitiveEnvNames[name] {
		return true
	}
	if strings.HasPrefix(name, "ODEK_") && strings.Contains(name, "KEY") {
		return true
	}
	for _, suffix := range sensitiveEnvSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// envAccessCall matches the non-shell ways a program reads one variable:
// os.environ['X'], os.environ.get('X'), process.env.X, ENV["X"], ENVIRON["X"],
// getenv("X"), os.Getenv("X"), jq's env.X.
var envAccessCall = regexp.MustCompile(`\b(?i:environ|getenv|env)\b\s*(?:\[|\(|\.)\s*(?:get\s*\(\s*)?['"]?([A-Za-z_][A-Za-z0-9_]*)`)

// referencesSensitiveEnv reports whether text expands, or reads through a
// scripting language's environment accessor, a secret-bearing variable. It
// scans every quoting context: single-quoted text is passed to child shells
// and interpreters that expand it later.
func referencesSensitiveEnv(text string) bool {
	for i := 0; i < len(text); i++ {
		if text[i] != '$' {
			continue
		}
		j := i + 1
		if j < len(text) && text[j] == '{' {
			j++
			if j < len(text) && (text[j] == '!' || text[j] == '#') {
				j++
			}
		}
		start := j
		for j < len(text) && isShellVarByte(text[j]) {
			j++
		}
		if sensitiveEnvName(text[start:j]) {
			return true
		}
	}
	for _, m := range envAccessCall.FindAllStringSubmatch(text, -1) {
		if sensitiveEnvName(m[1]) {
			return true
		}
	}
	return false
}

// credentialStoreAccess reports whether a command reads or changes a
// credential store through its own tooling rather than by opening the file:
// `git credential fill|approve|reject` and the helpers git dispatches to
// (`git credential-store get`, `git credential-osxkeychain get`, …) print or
// rewrite plaintext credentials, the same disclosure as reading
// ~/.git-credentials. gpg --export-secret-keys / --export-secret-subkeys /
// --export-secret-ssh-key (and abbreviations) print private key material, the same
// disclosure as reading ~/.gnupg/private-keys-v1.d.
func credentialStoreAccess(name string, tokens []string) bool {
	switch name {
	case "git":
		sub, _ := gitSubcommandAndArgs(tokens)
		return sub == "credential" || strings.HasPrefix(sub, "credential-")
	case "gpg", "gpg2":
		for _, a := range tokens[1:] {
			if a == "--" {
				return false
			}
			opt, _, _ := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			if !strings.HasPrefix(a, "--") || !strings.HasPrefix(opt, "export-s") {
				continue
			}
			// Any --export-secret-* option (and an abbreviation that could
			// name one) writes secret key material.
			if strings.HasPrefix(opt, "export-secret") || strings.HasPrefix("export-secret", opt) {
				return true
			}
		}
	}
	return false
}

// secretNameOperand reports whether a command that prints variables by name
// (printenv NAME, declare -p NAME) names a secret-bearing one.
func secretNameOperand(name string, args []string) bool {
	switch name {
	case "printenv", "declare", "typeset":
	case "export", "readonly":
		// Only the print form shows a value: `export -p NAME`.
		prints := false
		for _, a := range args {
			if isShortFlagToken(a) && strings.Contains(a, "p") {
				prints = true
			}
		}
		if !prints {
			return false
		}
	default:
		return false
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") && sensitiveEnvName(a) {
			return true
		}
	}
	return false
}

// credentialDataExts are the extensions under which a `secrets.*` file holds
// data rather than source code.
var credentialDataExts = map[string]bool{
	"": true, "yaml": true, "yml": true, "json": true, "toml": true, "ini": true,
	"env": true, "conf": true, "cfg": true, "txt": true, "properties": true,
	"xml": true, "enc": true, "dec": true, "secret": true, "bak": true,
}

// credentialFileBase reports whether a path's final component names a file
// that conventionally holds credentials, wherever it lives. The name is
// compared under each of its fold readings (foldReadings), so `.pgpaß` and
// `id_rſa`, which a case-insensitive filesystem opens as `.pgpass` and
// `id_rsa`, count too.
func credentialFileBase(base string) bool {
	for _, b := range foldReadings(base) {
		if credentialFileName(b) {
			return true
		}
	}
	return false
}

// credentialFileName is credentialFileBase for an already folded name.
func credentialFileName(b string) bool {
	switch b {
	case ".env", "credentials", "credentials.json", "credentials.toml", ".netrc", "_netrc", ".npmrc", ".pypirc",
		".git-credentials", "kubeconfig", "terraform.tfstate", ".htpasswd",
		".pgpass", ".vault-token":
		return true
	}
	if strings.HasPrefix(b, ".env.") {
		switch strings.TrimPrefix(b, ".env.") {
		case "example", "sample", "template", "dist", "defaults", "default":
			return false
		}
		return true
	}
	if strings.HasPrefix(b, "service-account") || strings.HasPrefix(b, "service_account") {
		if strings.HasSuffix(b, ".json") {
			return true
		}
	}
	for _, key := range []string{"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519"} {
		if b == key || (strings.HasPrefix(b, key+".") && !strings.HasSuffix(b, ".pub")) {
			return true
		}
	}
	for _, ext := range []string{".pem", ".key", ".kubeconfig", ".tfvars", ".keystore", ".jks", ".p12", ".pfx", ".tfstate", ".tfstate.backup"} {
		if strings.HasSuffix(b, ext) && len(b) > len(ext) {
			return true
		}
	}
	if strings.HasPrefix(b, "secrets.") {
		return credentialDataExts[strings.TrimPrefix(filepath.Ext(b), ".")]
	}
	if b == "secrets" {
		return true
	}
	return false
}

// credentialDirs are directory names whose contents are credentials: the
// per-tool dot-directories always, and the plain secrets/credentials folders
// for files that are not source code or documentation.
var (
	credentialDotDirs   = fieldSet(".aws .ssh .kube .docker .gnupg .azure .gcloud .secrets")
	credentialPlainDirs = fieldSet("secrets credentials")
	credentialDirPairs  = map[string]bool{".config/gcloud": true, ".config/gh": true}
	// credentialCodeExts are extensions of source and documentation files,
	// which live in packages and folders that merely carry a secrets-like name
	// (internal/secrets/store.go, docs/credentials/README.md).
	credentialCodeExts = fieldSet("go rs py js mjs cjs ts tsx jsx rb java kt scala c h cc cpp hpp cs swift php lua " +
		"md rst adoc html css scss vue svelte sh bash zsh test snap proto sql lock mod sum")
)

// credentialDirectory reports whether a file sits under a directory that
// holds credentials. dir is the path before the file name; every component is
// examined, not only the last, under each fold reading of the directory
// (`.aWſ`, `.ßh` and `.conﬁg/gh` name `.aws`, `.ssh` and `.config/gh` on a
// case-insensitive filesystem). The source-code extension that exempts a file
// in a plain secrets/ folder is only lower-cased: it is an exclusion, and a
// spelling that is code only after full folding stays a credential.
func credentialDirectory(dir, base string) bool {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(base)), ".")
	for _, folded := range foldReadings(dir) {
		parts := strings.Split(folded, "/")
		for i, p := range parts {
			switch {
			case credentialDotDirs[p]:
				return true
			case i+1 < len(parts) && credentialDirPairs[p+"/"+parts[i+1]]:
				return true
			case credentialPlainDirs[p] && !credentialCodeExts[ext] && base != "...":
				return true
			}
		}
	}
	return false
}

// credentialGlobSamples are representative credential file names a wildcard
// operand is tested against.
var credentialGlobSamples = []string{
	".env", ".env.local", "x.pem", "x.key", "x.p12", "x.pfx", "x.jks", "x.keystore",
	"x.tfvars", "x.kubeconfig", "x.tfstate", "credentials.json", "service-account.json",
	"id_rsa", "id_ed25519", ".netrc", ".npmrc", ".pypirc", ".git-credentials",
	"secrets.yaml", "kubeconfig",
}

// credentialPathToken reports whether tok (an argument, an `if=`/`of=` or
// `--opt=` value, or a redirect source or target) names a credential file.
func credentialPathToken(tok string) bool {
	if tok == "" {
		return false
	}
	if strings.HasPrefix(tok, "-") {
		_, v, ok := strings.Cut(tok, "=")
		if !ok || !strings.HasPrefix(tok, "--") {
			return false
		}
		tok = v
	} else if k, v, ok := strings.Cut(tok, "="); ok && (k == "if" || k == "of") {
		tok = v
	}
	base := tok
	if i := strings.LastIndexByte(tok, '/'); i >= 0 {
		base = tok[i+1:]
	}
	if base == "" {
		return false
	}
	if credentialFileBase(base) {
		return true
	}
	if i := strings.LastIndexByte(tok, '/'); i > 0 && credentialDirectory(tok[:i], base) {
		return true
	}
	if strings.ContainsAny(base, "*?[") {
		// A wildcard operand needs a literal run to be about credentials at
		// all: `cat *` and `cat *.*` are ordinary, `cat *.pem` is not.
		literal, longest := 0, 0
		for i := 0; i < len(base); i++ {
			if strings.IndexByte("*?[]", base[i]) >= 0 {
				literal = 0
				continue
			}
			literal++
			if literal > longest {
				longest = literal
			}
		}
		if longest < 3 {
			return false
		}
		for _, pattern := range foldReadings(base) {
			for _, sample := range credentialGlobSamples {
				if ok, _ := filepath.Match(pattern, sample); ok {
					return true
				}
			}
		}
	}
	return false
}

// metadataOnlyVerbs report names, sizes or types without printing file
// contents, so a credential file operand does not make them a secret read.
var metadataOnlyVerbs = map[string]bool{
	"ls": true, "stat": true, "test": true, "[": true, "[[": true, "wc": true,
	"du": true, "file": true,
}

// patternOperandVerbs take a search pattern as their first operand; the
// pattern is not a file even when it spells a credential file name.
var patternOperandVerbs = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "zgrep": true, "rg": true,
	"ag": true, "ack": true, "git-grep": true,
}

// nameMatchOptions take a file-name pattern, not a file to open.
var nameMatchOptions = map[string]bool{
	"-name": true, "-iname": true, "-path": true, "-ipath": true,
	"-wholename": true, "-iwholename": true, "-regex": true, "-iregex": true,
	"-g": true, "--glob": true, "--iglob": true, "--include": true,
	"--exclude": true, "--exclude-dir": true, "--ignore-glob": true,
}

// stageTouchesCredentialFile reports whether a stage reads or writes a
// credential file. stage is the whole stage (redirects included) and inner the
// command after wrappers. For a display verb only redirect targets count.
func stageTouchesCredentialFile(stage, inner []string, display bool) bool {
	name := ""
	if len(inner) > 0 {
		name = commandName(inner[0])
	}
	if metadataOnlyVerbs[name] {
		// A redirect still opens its file.
		for i := 1; i < len(stage); i++ {
			if (isRedirectToken(stage[i-1]) || stage[i-1] == "<") && credentialPathToken(stage[i]) {
				return true
			}
		}
		return false
	}
	skipPattern := patternOperandVerbs[name]
	if skipPattern {
		for _, tok := range inner[1:] {
			if tok == "-e" || tok == "--regexp" || strings.HasPrefix(tok, "--regexp=") || tok == "-f" || tok == "--file" {
				skipPattern = false // the patterns are named by the option
				break
			}
		}
	}
	innerStart := len(stage) - len(inner)
	// A jq/yq filter such as `.env` is a program, not a file to open.
	filterWords := jqNonFileOperands(name, inner)
	for i, tok := range stage {
		if i >= innerStart && filterWords[i-innerStart] && (i == 0 || !isRedirectToken(stage[i-1])) {
			continue
		}
		if i > 0 && isRedirectToken(stage[i-1]) {
			if credentialPathToken(tok) {
				return true
			}
			continue
		}
		wrapperFileArg := (i < innerStart && isWrapperFileArg(stage, i)) ||
			(i > 0 && stage[i-1] == "::::") ||
			strings.HasPrefix(tok, "::::")
		if wrapperFileArg {
			candidate := strings.TrimPrefix(tok, "::::")
			if credentialPathToken(candidate) {
				return true
			}
			continue
		}
		if display && i >= innerStart {
			continue
		}
		if i > 0 && nameMatchOptions[stage[i-1]] {
			continue
		}
		if i >= innerStart+1 && name != "" {
			if skipPattern && !strings.HasPrefix(tok, "-") {
				skipPattern = false
				continue
			}
			if i > 0 && (stage[i-1] == "-e" || stage[i-1] == "--regexp") && patternOperandVerbs[name] {
				continue
			}
		}
		if i < innerStart && !isAssignment(tok) && !strings.HasPrefix(tok, "-") {
			continue
		}
		if credentialPathToken(tok) {
			return true
		}
	}
	return false
}

// isWrapperFileArg reports whether stage[i] is a file-path operand of a
// wrapper option such as `xargs -a FILE`, `parallel --arg-file FILE`, or
// their fused spellings (`-aFILE`, `--arg-file=FILE`).
func isWrapperFileArg(stage []string, i int) bool {
	if i < 0 || i >= len(stage) {
		return false
	}
	tok := stage[i]
	if strings.HasPrefix(tok, "--arg-file=") {
		return true
	}
	if strings.HasPrefix(tok, "-a") && !strings.HasPrefix(tok, "--") && len(tok) > 2 {
		return true
	}
	if i > 0 {
		prev := stage[i-1]
		if prev == "-a" || prev == "--arg-file" {
			return true
		}
		if strings.HasPrefix(prev, "-") && !strings.HasPrefix(prev, "--") && strings.HasSuffix(prev, "a") {
			return true
		}
	}
	return false
}

// indirectSensitiveRef reports whether a token expands a variable indirectly
// (`${!name}`) where name's value is unknown/dynamic or statically resolves to
// a secret-bearing variable, so `v=GITHUB_TOKEN; echo ${!v}` or
// `read k <<< AWS_SECRET_ACCESS_KEY; echo ${!k}` prints the token.
func indirectSensitiveRef(tokens []string, vars map[string]string) bool {
	for _, tok := range tokens {
		for i := 0; i+3 < len(tok); i++ {
			if tok[i] != '$' || tok[i+1] != '{' || tok[i+2] != '!' {
				continue
			}
			j := i + 3
			for j < len(tok) && isShellVarByte(tok[j]) {
				j++
			}
			name := tok[i+3 : j]
			if name == "" {
				continue
			}
			// Prefix listing (${!prefix*}, ${!prefix@}) and array key listing
			// (${!arr[@]}, ${!arr[*]}) emit variable names or indices, not values.
			// Indexed elements like ${!arr[0]} perform indirect expansion of an
			// array slot whose value is not tracked as a scalar in vars, so fail
			// closed to SystemWrite.
			if j < len(tok) {
				if tok[j] == '*' || tok[j] == '@' ||
					strings.HasPrefix(tok[j:], "[@]") || strings.HasPrefix(tok[j:], "[*]") {
					continue
				}
				if tok[j] == '[' {
					return true
				}
			}
			value, ok := vars[name]
			if !ok {
				return true
			}
			trimmed := strings.TrimSpace(value)
			if trimmed == dynamicSubstToken || strings.ContainsAny(trimmed, "$`") || sensitiveEnvName(trimmed) {
				return true
			}
		}
	}
	return false
}

// namerefNamesSecret reports whether a command declares a nameref (`declare
// -n`, `typeset -n`, `local -n`) whose target may be a secret-bearing
// variable. The nameref aliases that variable, so reading it through the
// alias prints the secret like `echo $NAME` would. ops marks the operator
// tokens, which end a declaration's operands.
//
// Only the declaration's own words are judged: a target given as NAME=TARGET
// fires when TARGET is secret-shaped or not a static variable name (an
// expansion, a substitution, anything the analysis cannot read). A nameref
// declared without a target takes one from its first assignment, which bash
// accepts in many forms (NAME=…, declare NAME=…, read NAME, printf -v NAME,
// for NAME in …, ${NAME:=…}), possibly inside a function defined earlier on
// the line; such a name fires when any word of the command assigns it a
// secret-shaped or non-static target, or names it as a bare word. Declaring a
// secret-shaped name itself as a nameref turns its value into a target name
// (`${!NAME}` then prints the secret), so it fires too.
func namerefNamesSecret(tokens []string, ops []bool) bool {
	isOp := func(i int) bool { return i < len(ops) && ops[i] }
	var targetless []string
	// declOperand marks the words that are nameref declaration operands; they
	// name the nameref, so they are not later assignments of it.
	declOperand := make(map[int]bool)
	for i, tok := range tokens {
		if isOp(i) {
			continue
		}
		switch commandName(tok) {
		case "declare", "typeset", "local":
		default:
			continue
		}
		declared := false
		j := i + 1
		for ; j < len(tokens) && !isOp(j) && isShortFlagToken(tokens[j]); j++ {
			a := tokens[j]
			if a == "--" {
				j++
				break
			}
			if !namerefFlagCluster(a[1:]) {
				return true // option text the analysis cannot read: fail closed
			}
			if strings.Contains(a, "n") {
				declared = true
			}
		}
		if !declared {
			continue
		}
		for ; j < len(tokens) && !isOp(j); j++ {
			declOperand[j] = true
			name, target, hasTarget := strings.Cut(tokens[j], "=")
			if !staticShellName(name) || sensitiveEnvName(name) {
				return true
			}
			if !hasTarget {
				targetless = append(targetless, name)
				continue
			}
			// An empty target is what an expansion the normalizer dropped
			// (`r=$1`) leaves behind: not statically known.
			if target == "" || namerefTargetUnsafe(target) {
				return true
			}
		}
	}
	for _, name := range targetless {
		for i, tok := range tokens {
			if isOp(i) || declOperand[i] {
				continue
			}
			if tok == name || strings.HasPrefix(tok, name+"[") ||
				strings.Contains(tok, "${"+name+"=") || strings.Contains(tok, "${"+name+":=") {
				return true
			}
			for _, sep := range []string{"=", "+="} {
				if value, ok := strings.CutPrefix(tok, name+sep); ok && namerefTargetUnsafe(value) {
					return true
				}
			}
		}
	}
	return false
}

// namerefFlagCluster reports whether a declare/typeset/local option cluster
// is made of option letters only.
func namerefFlagCluster(cluster string) bool {
	for i := 0; i < len(cluster); i++ {
		c := cluster[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// staticShellName reports whether s is a plain shell variable name.
func staticShellName(s string) bool {
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isShellVarByte(s[i]) {
			return false
		}
	}
	return true
}

// namerefTargetUnsafe reports whether a nameref target may name a
// secret-bearing variable: it is secret-shaped (an array subscript does not
// change the variable it names), or it is not a static variable name at all.
func namerefTargetUnsafe(target string) bool {
	name := target
	if open := strings.IndexByte(target, '['); open >= 0 {
		name = target[:open]
		subscript := target[open:]
		if !strings.HasSuffix(subscript, "]") || strings.ContainsAny(subscript, "$`") ||
			strings.Contains(subscript, dynamicSubstToken) {
			return true
		}
	}
	return !staticShellName(name) || sensitiveEnvName(name)
}
