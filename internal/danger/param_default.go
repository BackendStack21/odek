package danger

import (
	"strconv"
	"strings"
)

// defaultExpansion is a parameter expansion with a default or alternative
// word: ${name:-word}, ${name-word}, ${name:=word}, ${name=word},
// ${name:+word} and ${name+word}.
type defaultExpansion struct {
	name  string
	op    string // "-", "=", or "+"
	colon bool   // the form tests for unset-or-empty rather than unset
	word  string
	end   int // index just past the closing brace
}

// parseDefaultExpansion recognises a default/alternative expansion starting
// at token[dollar]. It reports false for every other spelling.
func parseDefaultExpansion(token string, dollar int) (defaultExpansion, bool) {
	var d defaultExpansion
	i := dollar + 2
	if dollar+1 >= len(token) || token[dollar+1] != '{' {
		return d, false
	}
	for i < len(token) && isShellVarByte(token[i]) {
		i++
	}
	d.name = token[dollar+2 : i]
	if d.name == "" || i >= len(token) {
		return d, false
	}
	if token[i] == ':' {
		d.colon = true
		i++
	}
	if i >= len(token) || (token[i] != '-' && token[i] != '=' && token[i] != '+') {
		return d, false
	}
	d.op = string(token[i])
	i++
	depth := 1
	start := i
	for ; i < len(token); i++ {
		switch {
		case token[i] == '$' && i+1 < len(token) && token[i+1] == '{':
			depth++
			i++
		case token[i] == '}':
			depth--
			if depth == 0 {
				d.word = token[start:i]
				d.end = i + 1
				return d, true
			}
		}
	}
	return d, false
}

// resolve returns the text the expansion yields given the variable's static
// value. A variable that is not known is taken as unset, which is the state
// of a variable in a fresh command; the alternative forms of an unknown
// variable stay unresolved. expandWord expands the word part.
func (d defaultExpansion) resolve(value string, known bool, expandWord func(string) string) (string, bool) {
	set := known && (value != "" || !d.colon)
	switch d.op {
	case "-", "=":
		if set {
			return value, true
		}
		return expandWord(d.word), true
	default: // "+"
		if set {
			return expandWord(d.word), true
		}
		if known {
			return "", true
		}
		return "", false
	}
}

const (
	maxDefaultExpansionOps = 256
	maxDefaultValEntries   = 256
	maxDefaultValsPerVar   = 8
	maxDefaultValCombos    = 16
	maxDefaultValBytes     = 1024
	maxBracedRefScanBytes  = 256 << 10
)

// expandDefaultWord resolves a default expansion for expandToken. A resolved
// word that the shell would split or glob cannot be one operand.
func (s *shellAnalysisState) expandDefaultWord(token string, dollar int, separators string) (string, int, bool) {
	if s.work != nil && s.work.literalDefaults {
		return "", 0, false
	}
	if dollar+1 >= len(token) || token[dollar+1] != '{' {
		return "", 0, false
	}
	if s.work != nil {
		if s.work.defaultOps >= maxDefaultExpansionOps {
			s.work.defaultOverflow = true
			return "", 0, false
		}
		s.work.defaultOps++
	}
	d, ok := parseDefaultExpansion(token, dollar)
	if !ok {
		return "", 0, false
	}
	value, known := s.vars[d.name]
	out, ok := d.resolve(value, known, func(w string) string {
		return s.expandToken(w, false, separators)
	})
	if d.op == "=" {
		s.defaultAssigns(d, out)
	}
	if !ok {
		return "", 0, false
	}
	if strings.ContainsAny(out, separators) {
		return dynamicSubstToken, d.end, true
	}
	return out, d.end, true
}

// defaultAssigns records the assignment ${NAME=word} and ${NAME:=word} make
// when the default applies (NAME unset, or empty for the colon form, or not
// known to the analysis). The new value is not carried in s.vars: the
// expansion may sit in a pipeline stage or a branch whose assignment does not
// outlive it, so the name holds dynamicSubstToken and never downgrades later
// writes or blocks later assignments. If the resolved default value names a
// credential/sensitive file (or references a sensitive variable / forms part of
// a credential path via defaultVals), later reads still flag.
func (s *shellAnalysisState) defaultAssigns(d defaultExpansion, resolved string) {
	if value, known := s.vars[d.name]; known && (value != "" || !d.colon) {
		return
	}
	s.vars[d.name] = dynamicSubstToken
	if stageRefsSensitiveVar([]string{d.word}, s.sensitiveVars) {
		if s.sensitiveVars == nil {
			s.sensitiveVars = make(map[string]bool)
		}
		s.sensitiveVars[d.name] = true
	}
	var cands []string
	if expWords, used, overflow := s.expandTokenWithDefaultVals(d.word); used || overflow {
		if overflow && s.work != nil {
			s.markDefaultVarOverflow(d.name)
		}
		for _, w := range expWords {
			cands = append(cands, strings.Trim(w, "'\""))
		}
	}
	cands = append(cands, strings.Trim(resolved, "'\""), strings.Trim(d.word, "'\""))
	recordedAny := false
	for _, cand := range cands {
		if cand == "" || len(cand) > 4096 {
			continue
		}
		if credentialPathToken(cand) || IsSensitiveReadPath("", cand) {
			if s.sensitiveVars == nil {
				s.sensitiveVars = make(map[string]bool)
			}
			s.sensitiveVars[d.name] = true
		}
		if !strings.Contains(cand, dynamicSubstToken) && len(cand) <= maxDefaultValBytes {
			if !recordedAny {
				s.recordDefaultVal(d.name, cand)
				recordedAny = true
			} else {
				s.addDefaultVal(d.name, cand)
			}
		}
	}
	if s.options != nil {
		s.options.bind(d.name, s.optScope)
	}
}

func (s *shellAnalysisState) markDefaultVarOverflow(name string) {
	if name == "" {
		return
	}
	if s.defaultValsOverflow == nil {
		s.defaultValsOverflow = make(map[string]bool)
	}
	s.defaultValsOverflow[name] = true
}

func (s *shellAnalysisState) recordDefaultVal(name, val string) {
	if name == "" || val == "" || len(val) > maxDefaultValBytes {
		return
	}
	if s.defaultVals == nil {
		s.defaultVals = make(map[string][]string)
	}
	if _, exists := s.defaultVals[name]; !exists && len(s.defaultVals) >= maxDefaultValEntries {
		if s.work != nil {
			s.work.defaultOverflow = true
		}
		return
	}
	s.defaultVals[name] = []string{val}
	delete(s.defaultValsOverflow, name)
}

func (s *shellAnalysisState) addDefaultVal(name, val string) {
	if name == "" || val == "" || len(val) > maxDefaultValBytes {
		return
	}
	if s.defaultVals == nil {
		s.defaultVals = make(map[string][]string)
	}
	list, exists := s.defaultVals[name]
	if !exists && len(s.defaultVals) >= maxDefaultValEntries {
		if s.work != nil {
			s.work.defaultOverflow = true
		}
		return
	}
	for _, existing := range list {
		if existing == val {
			return
		}
	}
	if len(list) >= maxDefaultValsPerVar {
		s.markDefaultVarOverflow(name)
		return
	}
	s.defaultVals[name] = append(list, val)
}

// parseBracedDefaultRef parses a braced parameter operator `${name<op>...}` at
// tok[dollar] (for forms variableReference does not match, such as `${a:-}`,
// `${a#}`, `${a%}`, `${a/x/y}`, `${a:1}`, `${a,}`). Charges work.bracedRefScan
// so repeated unclosed `${a-` before a single trailing `}` never scans quadratically.
func parseBracedDefaultRef(tok string, dollar, lastClose int, work *analysisWork) (name, op, rest string, end int, ok bool) {
	if dollar+2 >= len(tok) || tok[dollar+1] != '{' || lastClose <= dollar+1 {
		return "", "", "", 0, false
	}
	if work != nil && work.bracedRefScan > maxBracedRefScanBytes {
		work.defaultOverflow = true
		return "", "", "", 0, false
	}
	i := dollar + 2
	for i < len(tok) && isShellVarByte(tok[i]) {
		i++
	}
	name = tok[dollar+2 : i]
	if name == "" || i >= len(tok) {
		return "", "", "", 0, false
	}
	opStart := i
	switch tok[i] {
	case ':':
		i++
		if i < len(tok) && strings.IndexByte("-=+?", tok[i]) >= 0 {
			i++
		}
	case '-', '=', '+', '?':
		i++
	case '#', '%', '/', '^', ',':
		i++
		if i < len(tok) && tok[i] == tok[opStart] {
			i++
		}
	default:
		return "", "", "", 0, false
	}
	op = tok[opStart:i]
	depth := 1
	restStart := i
	for ; i <= lastClose && i < len(tok); i++ {
		if tok[i] == '$' && i+1 < len(tok) && tok[i+1] == '{' {
			depth++
			i++
			continue
		}
		if tok[i] == '}' {
			depth--
			if depth == 0 {
				if work != nil {
					work.bracedRefScan += i - dollar + 1
				}
				return name, op, tok[restStart:i], i + 1, true
			}
		}
	}
	if work != nil {
		work.bracedRefScan += i - dollar + 1
		if work.bracedRefScan > maxBracedRefScanBytes {
			work.defaultOverflow = true
		}
	}
	return "", "", "", 0, false
}

// resolveBracedDefaultOp approximates `${name<op>rest}` when name resolves to a
// non-empty defaultVals value val.
func resolveBracedDefaultOp(op, rest, val string) (string, bool) {
	switch op {
	case ":-", "-", ":=", "=", ":?", "?":
		return val, true
	case ":+", "+":
		return rest, true
	case "#", "##":
		if rest == "" {
			return val, true
		}
		if !strings.ContainsAny(rest, "*?[\\") {
			return strings.TrimPrefix(val, rest), true
		}
		return val, true
	case "%", "%%":
		if rest == "" {
			return val, true
		}
		if !strings.ContainsAny(rest, "*?[\\") {
			return strings.TrimSuffix(val, rest), true
		}
		return val, true
	case "/", "//":
		pat, rep, _ := strings.Cut(rest, "/")
		if pat == "" {
			return val, true
		}
		if strings.ContainsAny(pat, "*?[\\") {
			return val, true
		}
		if op == "//" {
			return strings.ReplaceAll(val, pat, rep), true
		}
		return strings.Replace(val, pat, rep, 1), true
	case "^":
		if len(val) == 0 {
			return val, true
		}
		return strings.ToUpper(val[:1]) + val[1:], true
	case "^^":
		return strings.ToUpper(val), true
	case ",":
		if len(val) == 0 {
			return val, true
		}
		return strings.ToLower(val[:1]) + val[1:], true
	case ",,":
		return strings.ToLower(val), true
	case ":":
		offStr, lenStr, hasLen := strings.Cut(rest, ":")
		off, err := strconv.Atoi(strings.TrimSpace(offStr))
		if err != nil {
			return val, true
		}
		if off < 0 {
			off = len(val) + off
		}
		if off < 0 {
			off = 0
		}
		if off >= len(val) {
			return "", true
		}
		sub := val[off:]
		if hasLen {
			n, errLen := strconv.Atoi(strings.TrimSpace(lenStr))
			if errLen != nil {
				return sub, true
			}
			if n < 0 {
				end := len(sub) + n
				if end < 0 {
					return "", true
				}
				return sub[:end], true
			}
			if n < len(sub) {
				return sub[:n], true
			}
		}
		return sub, true
	default:
		return "", false
	}
}

// defaultValVarChoice resolves name for defaultVals expansion: a fresh literal
// s.vars[name] (not dynamicSubstToken) takes precedence over stale defaultVals;
// otherwise the active defaultVals candidate (chosen override or first entry)
// is used.
func (s *shellAnalysisState) defaultValVarChoice(name string, chosen map[string]string) (val string, usedDefault, ok bool) {
	if v, known := s.vars[name]; known && !strings.Contains(v, dynamicSubstToken) {
		return v, false, true
	}
	if chosen != nil {
		if v, has := chosen[name]; has {
			return v, true, true
		}
	}
	if vals := s.defaultVals[name]; len(vals) > 0 {
		return vals[0], true, true
	}
	return "", false, false
}

// expandTokenWithDefaultValsWith expands variable references (including braced
// parameter forms like `${a:-}`, `${a#}`, `${a/x/y}`, `${a:1}`) in tok using
// chosen candidate overrides for multi-candidate defaultVals.
func (s *shellAnalysisState) expandTokenWithDefaultValsWith(tok string, chosen map[string]string) (string, bool) {
	if len(s.defaultVals) == 0 || strings.IndexByte(tok, '$') < 0 {
		return tok, false
	}
	if s.work != nil && s.work.bracedRefScan > maxBracedRefScanBytes {
		return tok, false
	}
	lastClose := strings.LastIndexByte(tok, '}')
	var b strings.Builder
	used := false
	for pos := 0; pos < len(tok); {
		dollar := strings.IndexByte(tok[pos:], '$')
		if dollar < 0 {
			b.WriteString(tok[pos:])
			break
		}
		dollar += pos
		b.WriteString(tok[pos:dollar])
		name, end := variableReference(tok, dollar)
		if name != "" {
			val, usedDef, ok := s.defaultValVarChoice(name, chosen)
			if usedDef {
				used = true
			}
			if !ok || strings.Contains(val, dynamicSubstToken) || b.Len()+len(val) > maxDefaultValBytes {
				b.WriteString(tok[dollar:end])
			} else {
				b.WriteString(val)
			}
			pos = end
			continue
		}
		if bName, op, rest, bEnd, ok := parseBracedDefaultRef(tok, dollar, lastClose, s.work); ok {
			val, usedDef, hasVal := s.defaultValVarChoice(bName, chosen)
			if hasVal && val != "" && !strings.Contains(val, dynamicSubstToken) {
				if out, resolved := resolveBracedDefaultOp(op, rest, val); resolved && b.Len()+len(out) <= maxDefaultValBytes {
					if usedDef {
						used = true
					}
					b.WriteString(out)
					pos = bEnd
					continue
				}
			}
		}
		b.WriteByte('$')
		pos = dollar + 1
	}
	return b.String(), used
}

// collectMultiDefaultVars returns distinct variable names referenced in tokens
// that have > 1 candidate in s.defaultVals (and are not shadowed by a fresh
// literal s.vars entry), along with overflow=true when > 4 multi-candidate
// variables or any per-variable-overflowed variable is referenced.
func (s *shellAnalysisState) collectMultiDefaultVars(tokens []string) ([]string, bool) {
	if len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0 {
		return nil, false
	}
	var names []string
	seen := make(map[string]bool)
	overflow := false
	for _, tok := range tokens {
		if strings.IndexByte(tok, '$') < 0 {
			continue
		}
		for pos := 0; pos < len(tok); {
			dollar := strings.IndexByte(tok[pos:], '$')
			if dollar < 0 {
				break
			}
			dollar += pos
			j := dollar + 1
			if j < len(tok) && tok[j] == '{' {
				j++
				if j < len(tok) && (tok[j] == '#' || tok[j] == '!') {
					j++
				}
			}
			nameStart := j
			for j < len(tok) && isShellVarByte(tok[j]) {
				j++
			}
			if j > nameStart {
				name := tok[nameStart:j]
				if v, known := s.vars[name]; !known || strings.Contains(v, dynamicSubstToken) {
					if s.defaultValsOverflow[name] {
						overflow = true
					}
					if !seen[name] && len(s.defaultVals[name]) > 1 {
						seen[name] = true
						if len(names) >= 4 {
							overflow = true
						} else {
							names = append(names, name)
						}
					}
				}
				pos = j
			} else {
				pos = dollar + 1
			}
		}
	}
	return names, overflow
}

// forEachDefaultValCombo invokes fn once per candidate assignment for the
// multi-candidate defaultVals referenced in tokens, bounded by maxDefaultValCombos.
// Returns hit=true early if fn returns true, and overflow=true whenever any
// candidate combination could not be explored due to caps.
func (s *shellAnalysisState) forEachDefaultValCombo(tokens []string, fn func(chosen map[string]string) bool) (hit, overflow bool) {
	multi, varOverflow := s.collectMultiDefaultVars(tokens)
	overflow = varOverflow
	if len(multi) == 0 {
		return fn(nil), overflow
	}
	chosen := make(map[string]string, len(multi))
	combos := 0
	var rec func(idx int) bool
	rec = func(idx int) bool {
		if idx == len(multi) {
			if combos >= maxDefaultValCombos {
				overflow = true
				return false
			}
			combos++
			return fn(chosen)
		}
		name := multi[idx]
		for _, cand := range s.defaultVals[name] {
			if combos >= maxDefaultValCombos {
				overflow = true
				return false
			}
			chosen[name] = cand
			if rec(idx + 1) {
				return true
			}
		}
		return false
	}
	hit = rec(0)
	return hit, overflow
}

// expandTokenWithDefaultVals expands variable references in tok across all
// bounded candidate combinations in s.defaultVals so piecewise `${a:=/etc/sh}
// ${b:=adow}` paths (including branch-merged candidates) can be checked for
// credential reads without mutating s.vars.
func (s *shellAnalysisState) expandTokenWithDefaultVals(tok string) ([]string, bool, bool) {
	if (len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0) || strings.IndexByte(tok, '$') < 0 {
		return nil, false, false
	}
	var out []string
	seen := make(map[string]bool)
	anyUsed := false
	_, overflow := s.forEachDefaultValCombo([]string{tok}, func(chosen map[string]string) bool {
		exp, used := s.expandTokenWithDefaultValsWith(tok, chosen)
		if used {
			anyUsed = true
			if !seen[exp] {
				seen[exp] = true
				out = append(out, exp)
			}
		}
		return false
	})
	return out, anyUsed, overflow
}

// patternVerbValueFlags are flags on grep/rg/ag/ack that consume the next
// argument as a non-pattern option value (e.g. `grep -A 3 "$PAT" README.md`).
var patternVerbValueFlags = map[string]bool{
	"-A": true, "-B": true, "-C": true, "-m": true, "-t": true, "-T": true,
	"-g": true, "-d": true, "-D": true, "-M": true, "-j": true,
	"--after-context": true, "--before-context": true, "--context": true,
	"--max-count": true, "--type": true, "--type-not": true, "--color": true,
	"--label": true, "--glob": true, "--iglob": true, "--encoding": true,
}

func isNonFileMessageOption(verb, prev string) bool {
	if verb == "git" && (prev == "-m" || prev == "--message" || prev == "-F") {
		return prev != "-F"
	}
	if verb == "gh" && (prev == "--title" || prev == "-t" || prev == "--body" || prev == "-b") {
		return true
	}
	return false
}

func isAttachedPatternOrNameOption(verb, tok string) bool {
	if !strings.HasPrefix(tok, "-") {
		return false
	}
	if strings.HasPrefix(tok, "--glob=") || strings.HasPrefix(tok, "--iglob=") ||
		strings.HasPrefix(tok, "--include=") || strings.HasPrefix(tok, "--exclude=") {
		return true
	}
	if patternOperandVerbs[verb] {
		if (strings.HasPrefix(tok, "-e") && len(tok) > 2) ||
			strings.HasPrefix(tok, "--regexp=") ||
			(verb == "rg" && strings.HasPrefix(tok, "-g") && len(tok) > 2) {
			return true
		}
	}
	if verb == "git" && (strings.HasPrefix(tok, "-m") && len(tok) > 2 || strings.HasPrefix(tok, "--message=")) {
		return true
	}
	if verb == "gh" && (strings.HasPrefix(tok, "--title=") || strings.HasPrefix(tok, "--body=")) {
		return true
	}
	return false
}

// stageFileOperandIndices returns the indices in rawStage that represent
// file-reading operands or file redirection targets (excluding verb, search
// patterns of grep/rg, -name/--glob patterns, jq/yq filter args, and git/gh
// message text operands). For metadataOnlyVerbs and `read`, only redirection
// targets (`<` / `>` etc., never `<<<`) are returned.
func stageFileOperandIndices(rawStage []string) []int {
	inner, _ := unwrapWrappers(rawStage)
	name := ""
	if len(inner) > 0 {
		name = commandName(inner[0])
	}
	if metadataOnlyVerbs[name] || name == "read" {
		var redirs []int
		for i := 1; i < len(rawStage); i++ {
			if isRedirectToken(rawStage[i-1]) || rawStage[i-1] == "<" {
				redirs = append(redirs, i)
			}
		}
		return redirs
	}
	skipPattern := patternOperandVerbs[name]
	if skipPattern {
		for _, tok := range inner[1:] {
			if tok == "-e" || (strings.HasPrefix(tok, "-e") && len(tok) > 2) ||
				tok == "--regexp" || strings.HasPrefix(tok, "--regexp=") ||
				tok == "-f" || tok == "--file" {
				skipPattern = false
				break
			}
		}
	}
	innerStart := len(rawStage) - len(inner)
	filterWords := jqNonFileOperands(name, inner)
	optsDone := false
	var indices []int
	for i := 0; i < len(rawStage); i++ {
		tok := rawStage[i]
		if i == 0 && innerStart == 0 {
			continue
		}
		if i > 0 && (isRedirectToken(rawStage[i-1]) || rawStage[i-1] == "<") {
			indices = append(indices, i)
			continue
		}
		if i > 0 && rawStage[i-1] == "<<<" {
			continue
		}
		if i >= innerStart && filterWords[i-innerStart] {
			continue
		}
		if !optsDone && tok == "--" && i >= innerStart+1 {
			optsDone = true
			continue
		}
		if !optsDone && i > 0 && nameMatchOptions[rawStage[i-1]] {
			continue
		}
		if !optsDone && i > 0 && isNonFileMessageOption(name, rawStage[i-1]) {
			continue
		}
		if !optsDone && isAttachedPatternOrNameOption(name, tok) {
			continue
		}
		if i >= innerStart+1 && name != "" {
			if !optsDone && i > 0 && patternOperandVerbs[name] && (rawStage[i-1] == "-e" || rawStage[i-1] == "--regexp" || patternVerbValueFlags[rawStage[i-1]]) {
				continue
			}
			if skipPattern && (optsDone || !strings.HasPrefix(tok, "-")) {
				skipPattern = false
				continue
			}
		}
		if i < innerStart && !isAssignment(tok) && !strings.HasPrefix(tok, "-") {
			continue
		}
		indices = append(indices, i)
	}
	return indices
}

// stageTouchesDefaultValCredential reports whether expanding any file-reading
// operand or redirect target of rawStage with s.defaultVals overlaid on s.vars
// produces a credential or sensitive file read under any branch candidate.
// Each operand token is evaluated independently so unrelated multi-candidate
// arguments do not multiply combinatorially; exceeding caps on a file operand
// sets s.work.defaultOverflow = true so the analysis fails closed as Unknown.
func (s *shellAnalysisState) stageTouchesDefaultValCredential(rawStage []string) bool {
	if len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0 {
		return false
	}
	if s.work != nil && s.work.bracedRefScan > maxBracedRefScanBytes {
		return false
	}
	indices := stageFileOperandIndices(rawStage)
	if len(indices) == 0 {
		return false
	}
	for _, idx := range indices {
		tok := rawStage[idx]
		if strings.IndexByte(tok, '$') < 0 {
			continue
		}
		cands, used, overflow := s.expandTokenWithDefaultVals(tok)
		if overflow && s.work != nil {
			s.work.defaultOverflow = true
		}
		if !used {
			continue
		}
		for _, exp := range cands {
			if exp != "" && !strings.HasPrefix(exp, "-") && (credentialPathToken(exp) || IsSensitiveReadPath("", exp)) {
				return true
			}
		}
	}
	return false
}

// stageRefsSensitiveVar reports whether any token in rawStage references a
// variable in sensitive (including plain `$p`, `${p}`, and braced parameter
// operators like `${p:-x}`, `${p#...}`, `${p:0}`).
func stageRefsSensitiveVar(rawStage []string, sensitive map[string]bool) bool {
	if len(sensitive) == 0 {
		return false
	}
	for _, tok := range rawStage {
		if strings.IndexByte(tok, '$') < 0 {
			continue
		}
		for pos := 0; pos < len(tok); {
			dollar := strings.IndexByte(tok[pos:], '$')
			if dollar < 0 {
				break
			}
			dollar += pos
			j := dollar + 1
			if j < len(tok) && tok[j] == '{' {
				j++
				if j < len(tok) && (tok[j] == '#' || tok[j] == '!') {
					j++
				}
			}
			nameStart := j
			for j < len(tok) && isShellVarByte(tok[j]) {
				j++
			}
			if j > nameStart && sensitive[tok[nameStart:j]] {
				return true
			}
			if j > dollar+1 {
				pos = j
			} else {
				pos = dollar + 1
			}
		}
	}
	return false
}

// stageRefsSensitiveVarOperand reports whether a file-operand or redirection
// position of rawStage references a variable in sensitive, exempting search
// patterns of grep/rg, -name/--glob patterns of find/rg, filter expressions
// of jq/yq, and commit/PR message options.
func stageRefsSensitiveVarOperand(rawStage []string, sensitive map[string]bool) bool {
	if len(sensitive) == 0 {
		return false
	}
	for _, idx := range stageFileOperandIndices(rawStage) {
		if stageRefsSensitiveVar([]string{rawStage[idx]}, sensitive) {
			return true
		}
	}
	return false
}

// stageRefsSensitiveVarRedirect reports whether a redirect target in rawStage
// references a variable in sensitive (used for metadataOnlyVerbs and `read`).
func stageRefsSensitiveVarRedirect(rawStage []string, sensitive map[string]bool) bool {
	if len(sensitive) == 0 {
		return false
	}
	for i := 1; i < len(rawStage); i++ {
		if isRedirectToken(rawStage[i-1]) || rawStage[i-1] == "<" {
			if stageRefsSensitiveVar([]string{rawStage[i]}, sensitive) {
				return true
			}
		}
	}
	return false
}

// propagateSensitiveAssign marks LHS variable names as sensitive (or carries
// their defaultVals expansion) when a raw assignment (`q="$p"`, `q+="$b"`, or
// `declare q+="$b"`) reads from s.sensitiveVars or s.defaultVals. When additive
// is true (conditional/ambiguous execution), existing defaultVals for name are
// preserved rather than overwritten.
func (s *shellAnalysisState) propagateSensitiveAssign(rawStage []string, additive bool) {
	if len(s.sensitiveVars) == 0 && len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0 {
		return
	}
	for _, tok := range rawStage {
		lhs, rhs, hasEq := strings.Cut(tok, "=")
		if !hasEq || lhs == "" {
			continue
		}
		appended := strings.HasSuffix(lhs, "+")
		name := lhs
		if appended {
			name = lhs[:len(lhs)-1]
		}
		if !isValidVarName(name) {
			continue
		}
		if stageRefsSensitiveVar([]string{rhs}, s.sensitiveVars) {
			if s.sensitiveVars == nil {
				s.sensitiveVars = make(map[string]bool)
			}
			s.sensitiveVars[name] = true
		}
		if exps, used, overflow := s.expandTokenWithDefaultVals(rhs); used || overflow {
			if overflow {
				s.markDefaultVarOverflow(name)
			}
			prevList := s.defaultVals[name]
			if appended && len(prevList) == 0 {
				if v, ok := s.vars[name]; ok && !strings.Contains(v, dynamicSubstToken) {
					prevList = []string{v}
				}
			}
			if !appended && !additive {
				delete(s.defaultVals, name)
				delete(s.defaultValsOverflow, name)
			}
			recordedFirst := false
			for _, exp := range exps {
				clean := strings.Trim(exp, "'\"")
				var joined []string
				if appended && len(prevList) > 0 {
					for _, prev := range prevList {
						if len(prev)+len(clean) <= maxDefaultValBytes {
							joined = append(joined, prev+clean)
						}
					}
				} else {
					joined = []string{clean}
				}
				for _, val := range joined {
					if credentialPathToken(val) || IsSensitiveReadPath("", val) {
						if s.sensitiveVars == nil {
							s.sensitiveVars = make(map[string]bool)
						}
						s.sensitiveVars[name] = true
					} else if val != "" {
						if !appended && !additive && !recordedFirst {
							s.recordDefaultVal(name, val)
							recordedFirst = true
						} else {
							s.addDefaultVal(name, val)
						}
					}
				}
			}
		}
	}
}

// formatPrintfExpanded approximates printf format substitution (including
// format-string reuse across multiple argument cycles like `printf -v q '/%s' "$a" "$b"`)
// using already-expanded argument strings.
func formatPrintfExpanded(expanded []string) string {
	if len(expanded) == 0 {
		return ""
	}
	fmtStr := expanded[0]
	dataArgs := expanded[1:]
	var b strings.Builder
	argIdx := 0
	for b.Len() < maxDefaultValBytes {
		startArg := argIdx
		for i := 0; i < len(fmtStr) && b.Len() < maxDefaultValBytes; {
			if fmtStr[i] == '%' && i+1 < len(fmtStr) {
				if fmtStr[i+1] == '%' {
					b.WriteByte('%')
					i += 2
					continue
				}
				j := i + 1
				for j < len(fmtStr) && strings.IndexByte("-+ #0123456789.*", fmtStr[j]) >= 0 {
					j++
				}
				if j < len(fmtStr) {
					if argIdx < len(dataArgs) {
						val := dataArgs[argIdx]
						argIdx++
						if b.Len()+len(val) <= maxDefaultValBytes {
							b.WriteString(val)
						}
					}
					i = j + 1
					continue
				}
			}
			b.WriteByte(fmtStr[i])
			i++
		}
		if argIdx >= len(dataArgs) || argIdx == startArg {
			break
		}
	}
	for argIdx < len(dataArgs) && b.Len()+len(dataArgs[argIdx]) <= maxDefaultValBytes {
		b.WriteString(dataArgs[argIdx])
		argIdx++
	}
	return b.String()
}

// propagatePrintfSensitive carries s.sensitiveVars / s.defaultVals through
// `printf -v target ...` (including dynamic `-v` flags and variable target
// names resolved via either s.vars or s.defaultVals) so credential paths cannot
// be laundered.
func (s *shellAnalysisState) propagatePrintfSensitive(rawStage, inner []string) {
	if len(s.sensitiveVars) == 0 && len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0 {
		return
	}
	if s.work != nil && s.work.bracedRefScan > maxBracedRefScanBytes {
		return
	}
	scanBase := inner
	if len(scanBase) == 0 {
		scanBase = rawStage
	}
	extractTargetsAndArgs := func(scanStage, expRaw []string) (targets []string, rawArgs, expArgs []string, usedAny bool) {
		offset := len(rawStage) - len(scanStage)
		if offset < 0 {
			offset = 0
		}
		for i := 1; i < len(scanStage); i++ {
			tok := scanStage[i]
			if tok == "--" {
				for k := i + 1; k < len(scanStage); k++ {
					if offset+k < len(rawStage) {
						rawArgs = append(rawArgs, rawStage[offset+k])
						expArgs = append(expArgs, expRaw[offset+k])
					} else {
						rawArgs = append(rawArgs, scanStage[k])
						expArgs = append(expArgs, scanStage[k])
					}
				}
				break
			}
			if tok == "-v" && i+1 < len(scanStage) {
				if op := operandVarName(scanStage[i+1]); op != "" {
					targets = append(targets, op)
				}
				i++
				continue
			}
			if strings.HasPrefix(tok, "-v") && len(tok) > 2 {
				if op := operandVarName(tok[2:]); op != "" {
					targets = append(targets, op)
				}
				continue
			}
			if offset+i < len(rawStage) {
				rawArgs = append(rawArgs, rawStage[offset+i])
				expArgs = append(expArgs, expRaw[offset+i])
			} else {
				rawArgs = append(rawArgs, tok)
				expArgs = append(expArgs, tok)
			}
		}
		return targets, rawArgs, expArgs, len(targets) > 0
	}
	applyResult := func(targets, rawArgs, expArgs []string, usedDefault bool) {
		refsSens := stageRefsSensitiveVar(rawArgs, s.sensitiveVars)
		joinedVal := ""
		if usedDefault && len(expArgs) > 0 {
			joinedVal = formatPrintfExpanded(expArgs)
		}
		joinedSens := usedDefault && (credentialPathToken(joinedVal) || IsSensitiveReadPath("", joinedVal))
		for _, target := range targets {
			if refsSens || joinedSens {
				if s.sensitiveVars == nil {
					s.sensitiveVars = make(map[string]bool)
				}
				s.sensitiveVars[target] = true
			} else if usedDefault && joinedVal != "" {
				s.addDefaultVal(target, joinedVal)
			}
		}
	}
	_, overflow := s.forEachDefaultValCombo(rawStage, func(chosen map[string]string) bool {
		if s.work != nil && s.work.bracedRefScan > maxBracedRefScanBytes {
			return false
		}
		// Expand rawStage once per combo and reuse across both inner and defaultVals scans.
		expRaw := make([]string, len(rawStage))
		anyUsed := false
		for i, tok := range rawStage {
			exp, used := s.expandTokenWithDefaultValsWith(tok, chosen)
			if used {
				anyUsed = true
			}
			expRaw[i] = strings.Trim(exp, "'\"")
		}
		if targets, rawArgs, expArgs, ok := extractTargetsAndArgs(scanBase, expRaw); ok {
			applyResult(targets, rawArgs, expArgs, anyUsed)
		}
		if anyUsed {
			expInner, _ := unwrapWrappers(expRaw)
			if len(expInner) > 0 {
				if targets, rawArgs, expArgs, ok := extractTargetsAndArgs(expInner, expRaw); ok {
					applyResult(targets, rawArgs, expArgs, anyUsed)
				}
			}
		}
		return false
	})
	if overflow {
		// If a printf -v stage overflowed combinations, mark any static target
		// variables as overflowed so subsequent file reads fail closed.
		expRaw := make([]string, len(rawStage))
		copy(expRaw, rawStage)
		if targets, _, _, ok := extractTargetsAndArgs(scanBase, expRaw); ok {
			for _, t := range targets {
				s.markDefaultVarOverflow(t)
			}
		}
	}
}

// propagateReadSensitive carries s.sensitiveVars / s.defaultVals through
// `read [flags] target... <<< "$a"` so credential path fragments cannot be
// laundered through a here-string into another variable. Does not skip tokens
// after `-p`/`-d`/etc. so dropped empty quoted values (`read -p "" q <<< "$p"`)
// never hide the real target variable `q`.
func (s *shellAnalysisState) propagateReadSensitive(rawStage, inner []string) {
	if len(s.sensitiveVars) == 0 && len(s.defaultVals) == 0 && len(s.defaultValsOverflow) == 0 {
		return
	}
	var hereVals []string
	for i := 0; i+1 < len(rawStage); i++ {
		if rawStage[i] == "<<<" {
			hereVals = append(hereVals, rawStage[i+1])
		}
	}
	if len(hereVals) == 0 {
		return
	}
	scan := inner
	if len(scan) == 0 {
		scan = rawStage
	}
	var targets []string
	optsDone := false
	for i := 1; i < len(scan); i++ {
		tok := scan[i]
		if isInputOutputRedirect(tok) {
			i++
			continue
		}
		if !optsDone && tok == "--" {
			optsDone = true
			continue
		}
		if !optsDone && strings.HasPrefix(tok, "-") && len(tok) > 1 {
			for ci := 1; ci < len(tok); ci++ {
				ch := tok[ci]
				if ch == 'a' || ch == 'A' {
					if ci < len(tok)-1 {
						if op := operandVarName(tok[ci+1:]); op != "" && isValidVarName(op) {
							targets = append(targets, op)
						}
					} else if i+1 < len(scan) {
						if op := operandVarName(scan[i+1]); op != "" && isValidVarName(op) {
							targets = append(targets, op)
						}
					}
					break
				}
			}
			continue
		}
		if op := operandVarName(tok); op != "" && isValidVarName(op) {
			targets = append(targets, op)
		}
	}
	if len(targets) == 0 {
		targets = []string{"REPLY"}
	}
	refsSens := stageRefsSensitiveVar(hereVals, s.sensitiveVars)
	var cands []string
	anyOverflow := false
	for _, hv := range hereVals {
		if exps, used, overflow := s.expandTokenWithDefaultVals(hv); used || overflow {
			if overflow {
				anyOverflow = true
			}
			for _, exp := range exps {
				cands = append(cands, strings.Trim(exp, "'\""))
			}
		}
	}
	for _, target := range targets {
		if refsSens {
			if s.sensitiveVars == nil {
				s.sensitiveVars = make(map[string]bool)
			}
			s.sensitiveVars[target] = true
		}
		if anyOverflow {
			s.markDefaultVarOverflow(target)
		}
		for _, cand := range cands {
			if cand == "" {
				continue
			}
			if credentialPathToken(cand) || IsSensitiveReadPath("", cand) {
				if s.sensitiveVars == nil {
					s.sensitiveVars = make(map[string]bool)
				}
				s.sensitiveVars[target] = true
			} else {
				s.addDefaultVal(target, cand)
			}
		}
	}
}
