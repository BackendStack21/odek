// Denylist matching. A denylist entry is a sequence of command tokens, and it
// matches a leading token sequence at any command position (segments, pipe
// stages, wrappers, shell -c payloads, eval operands, find -exec, command and
// process substitutions, compound command bodies, env -S payloads), after tool
// global options are stripped and statically known variables are resolved. It
// is never a raw string prefix of the whole line, so `rm -rf /` does not match
// `rm -rf /tmp`, and a differently spelled flag (`rm -fr`) is its own entry.

package danger

import (
	"crypto/sha256"
	"os"
	"sort"
	"strconv"
	"strings"
)

// denylistMatch reports whether any denylist entry matches a command that cmd
// would run. An entry matches when its tokens equal the leading tokens of a
// command word sequence, so `git push` matches `git push origin` but not
// `git push-notes`. The entry is tried against every command position the
// shell would execute, not only the start of the whole line:
//
//   - each ;, &&, || and & segment and each pipe stage;
//   - the command left after leading assignments and execution wrappers
//     (env, command, nohup, timeout, sudo, xargs, …) are stripped;
//   - the program name by its basename, so /usr/bin/git and ./git match `git`;
//   - git with its global options (-C dir, -c k=v, --git-dir …) removed;
//   - grouping and keyword prefixes ( ( , {, !, then, do, …);
//   - shell -c payloads, eval operands, find -exec commands, and the bodies of
//     command and process substitutions, each matched the same way.
//
// Values that only exist at run time (variable expansions, command output)
// are not resolved.
func denylistMatch(cmd string, denylist []string) bool {
	var entries [][]string
	maxTokLen := 0
	for _, raw := range denylist {
		if toks := canonicalDenyTokens(tokenize(normalizeCommandSpacing(raw))); len(toks) > 0 {
			entries = append(entries, toks)
			for _, t := range toks {
				if len(t) > maxTokLen {
					maxTokLen = len(t)
				}
			}
		}
	}
	if len(entries) == 0 {
		return false
	}
	dc := &denyCtx{
		entries:        entries,
		maxEntryTokLen: maxTokLen,
		seen:           map[string]int{},
		walkBudget:     8*len(cmd) + 2048,
		budgetSet:      true,
		loopReserve:    len(cmd) + 512,
	}
	if denyScanMode(cmd, dc, 0, false) {
		return true
	}
	dash, ok := asDash(cmd)
	return ok && denyScanMode(dash, dc, 0, true)
}

// maxDenySeenEntries caps the number of hashed memo keys retained in denyCtx.seen
// so pathological substitution fan-out stays under ~1 MiB of heap.
const maxDenySeenEntries = 16384

// denyCtx carries the compiled entries and the set of command lines and
// stages already examined during one denylistMatch call. Scanning is a pure
// function of its input and, where the depth limit cuts nested payloads off,
// of the depth it is reached at. A repeat can only reproduce a miss (a hit
// would have ended the scan) unless the earlier visit was cut short by the
// depth limit and the repeat is shallower. Skipping the other repeats keeps
// nested eval operands and repeated find -exec operands linear in the command
// size instead of re-scanning the same text once per path that reaches it.
type denyCtx struct {
	entries        [][]string
	maxEntryTokLen int
	// seen maps a fixed-size SHA-256 digest key to the depth of its visit;
	// complete visits are recorded as 0 so no later visit can be shallower.
	seen map[string]int
	// cuts counts the scans the depth limit has refused so far.
	cuts int
	// stageEntries counts every denyStage call and stageScans the ones the
	// memo let through; both must stay linear in the number of command
	// stages on hostile input, since even a deduplicated entry builds an
	// O(n) memo key.
	stageEntries int
	stageScans   int
	// walkBudget bounds total AST walk steps across loops and function calls so
	// nested for-loops or DAG function fan-out cannot trigger exponential work.
	// loopReserve keeps enough budget for top-level commands following a loop.
	walkBudget  int
	loopReserve int
	budgetSet   bool
}

// firstVisit records key at depth and reports whether it must be scanned: it
// was never visited, or only at a greater depth by a visit the depth limit cut
// short. The returned mark is passed to settle once the scan has missed.
func (dc *denyCtx) firstVisit(key string, depth int) (scan bool, mark int) {
	if prior, dup := dc.seen[key]; dup && prior <= depth {
		return false, 0
	}
	if _, dup := dc.seen[key]; dup || len(dc.seen) < maxDenySeenEntries {
		dc.seen[key] = depth
	}
	return true, dc.cuts
}

// settle marks key's visit complete when the depth limit refused nothing while
// it ran, so a shallower repeat could not reach anything new.
func (dc *denyCtx) settle(key string, mark int) {
	if dc.cuts == mark {
		if _, dup := dc.seen[key]; dup || len(dc.seen) < maxDenySeenEntries {
			dc.seen[key] = 0
		}
	}
}

func hashDenyVars(inherited map[string]string, dc *denyCtx) ([32]byte, bool) {
	var zero [32]byte
	if len(inherited) == 0 {
		return zero, false
	}
	names := make([]string, 0, len(inherited))
	totalBytes := 0
	for k, v := range inherited {
		names = append(names, k)
		totalBytes += len(k) + len(v)
	}
	if dc != nil {
		dc.walkBudget -= totalBytes/64 + len(inherited) + 1
	}
	sort.Strings(names)
	h := sha256.New()
	for _, k := range names {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(inherited[k]))
		h.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum, true
}

func hashDenyScanKeyWithVarsHash(cmd string, varsHash [32]byte, hasVars bool, aliasSkip []string, as reading) string {
	h := sha256.New()
	var hdr [5]byte
	hdr[0] = 'S'
	if as.keepPositionals {
		hdr[1] = 1
	}
	if as.silent {
		hdr[2] = 1
	}
	if as.dash {
		hdr[3] = 1
	}
	if hasVars {
		hdr[4] = 1
	}
	h.Write(hdr[:])
	h.Write([]byte(cmd))
	h.Write([]byte{0})
	if hasVars {
		h.Write(varsHash[:])
	}
	h.Write([]byte{0})
	for _, a := range aliasSkip {
		h.Write([]byte(a))
		h.Write([]byte{','})
	}
	sum := h.Sum(nil)
	return string(sum)
}

func hashDenyStageKey(stage []string) string {
	h := sha256.New()
	h.Write([]byte{'T', 0})
	for _, tok := range stage {
		h.Write([]byte(tok))
		h.Write([]byte{0})
	}
	return string(h.Sum(nil))
}

func denyScan(cmd string, dc *denyCtx, depth int) bool {
	return denyScanMode(cmd, dc, depth, false)
}

func denyScanMode(cmd string, dc *denyCtx, depth int, dash bool) bool {
	if !dc.budgetSet {
		dc.walkBudget = 8*len(cmd) + 2048
		dc.loopReserve = len(cmd) + 512
		dc.budgetSet = true
	}
	if denyScanVars(cmd, dc, depth, nil, nil, reading{dash: dash}) {
		return true
	}
	if hasPositionalParamRef(cmd) && denyScanVars(cmd, dc, depth, nil, nil, reading{keepPositionals: true, dash: dash}) {
		return true
	}
	return (strings.Contains(cmd, "$(") || strings.Contains(cmd, "`")) && denyScanVars(cmd, dc, depth, nil, nil, reading{silent: true, dash: dash})
}

type denyCondMode int

const (
	denyCondApply   denyCondMode = iota // &&/|| branches apply mutations + record condVals
	denyCondIsolate                     // &&/|| branches run isolated (no mutations leak out)
)

const (
	maxDenyExpandTokens       = 4096
	maxDenyExpandedStageBytes = 256 << 10
	maxDenyEarlierBytes       = 256 << 10
	maxDenyCondVars           = 64
	maxDenyCondValsPerVar     = 64
	maxDenyCondCombos         = 16
	maxDenyCondSingleTries    = 64
)

func recordDenyCondVal(condVals map[string][]string, name, val string) {
	if condVals == nil || name == "" || len(val) > maxStaticWordBytes {
		return
	}
	list, exists := condVals[name]
	if !exists && len(condVals) >= maxDenyCondVars {
		return
	}
	for _, v := range list {
		if v == val {
			return
		}
	}
	if len(list) >= maxDenyCondValsPerVar {
		return
	}
	condVals[name] = append(list, val)
}

// dedupDenyClauses removes exact duplicate unquoted `;`-delimited clauses from
// large variable values while preserving first-occurrence order and quoting.
func dedupDenyClauses(val string) string {
	var clauses []string
	start := 0
	inS, inD := false, false
	for i := 0; i < len(val); i++ {
		c := val[i]
		if inS {
			if c == '\'' {
				inS = false
			}
			continue
		}
		if inD {
			if c == '\\' && i+1 < len(val) {
				i++
				continue
			}
			if c == '"' {
				inD = false
			}
			continue
		}
		if c == '\\' && i+1 < len(val) {
			i++
			continue
		}
		switch c {
		case '\'':
			inS = true
		case '"':
			inD = true
		case ';':
			clauses = append(clauses, val[start:i])
			start = i + 1
		}
	}
	if len(clauses) == 0 {
		return val
	}
	clauses = append(clauses, val[start:])
	seen := make(map[string]bool, len(clauses))
	var b strings.Builder
	b.Grow(min(len(val), 2048))
	kept := 0
	for _, cl := range clauses {
		key := strings.TrimSpace(cl)
		if key != "" && seen[key] {
			continue
		}
		if key != "" {
			seen[key] = true
		}
		if kept > 0 {
			b.WriteByte(';')
		}
		b.WriteString(cl)
		kept++
	}
	if b.Len() < len(val) {
		return b.String()
	}
	return val
}

// compactDenyVarVal shrinks padding inside variable values without altering
// denylist matching: repeated `;`-delimited clauses are deduplicated, runs of
// horizontal whitespace collapse to a single space, oversized separator-free
// word lists keep their leading and trailing words, and single non-delimiter
// runs longer than any denylist token are shortened while preserving both
// prefix and basename/suffix.
func compactDenyVarVal(name, val string, dc *denyCtx) string {
	if len(val) <= 64 || name == "IFS" || name == "@" {
		return val
	}
	if len(val) > 2048 && strings.IndexByte(val, ';') >= 0 {
		val = dedupDenyClauses(val)
	}
	maxWord := 256
	if dc != nil && dc.maxEntryTokLen+64 > maxWord {
		maxWord = dc.maxEntryTokLen + 64
	}
	needsWork := len(val) > 1024
	if !needsWork {
		for i := 0; i+1 < len(val); i++ {
			if (val[i] == ' ' || val[i] == '\t') && (val[i+1] == ' ' || val[i+1] == '\t') {
				needsWork = true
				break
			}
		}
	}
	if !needsWork && len(val) <= maxWord {
		return val
	}
	var b strings.Builder
	b.Grow(min(len(val), maxWord+64))
	isMeta := func(c byte) bool {
		return strings.IndexByte("\n\r;|&()<>'\"$`\\", c) >= 0
	}
	isDelim := func(c byte) bool {
		return c == ' ' || c == '\t' || isMeta(c)
	}
	writeShortRun := func(dst *strings.Builder, run string) {
		if len(run) > maxWord {
			keepSuffix := maxWord / 2
			dst.WriteString(run[:64])
			dst.WriteString("_odek_trunc_")
			dst.WriteString(run[len(run)-keepSuffix:])
		} else {
			dst.WriteString(run)
		}
	}
	for i := 0; i < len(val); {
		if isMeta(val[i]) {
			b.WriteByte(val[i])
			i++
			continue
		}
		segStart := i
		for i < len(val) && !isMeta(val[i]) {
			i++
		}
		seg := val[segStart:i]
		// Fast path for short segments without excessive word counts.
		if len(seg) <= 1024 {
			for j := 0; j < len(seg); {
				if seg[j] == ' ' || seg[j] == '\t' {
					b.WriteByte(' ')
					for j < len(seg) && (seg[j] == ' ' || seg[j] == '\t') {
						j++
					}
					continue
				}
				ws := j
				for j < len(seg) && !isDelim(seg[j]) {
					j++
				}
				writeShortRun(&b, seg[ws:j])
			}
			continue
		}
		// Large separator-free segment: compact each word and bound word count
		// to the first 32 and last 16 words so repeated-word padding stays tiny.
		leadingSpace := seg[0] == ' ' || seg[0] == '\t'
		trailingSpace := seg[len(seg)-1] == ' ' || seg[len(seg)-1] == '\t'
		var words []string
		for j := 0; j < len(seg); {
			for j < len(seg) && (seg[j] == ' ' || seg[j] == '\t') {
				j++
			}
			if j >= len(seg) {
				break
			}
			ws := j
			for j < len(seg) && seg[j] != ' ' && seg[j] != '\t' {
				j++
			}
			w := seg[ws:j]
			if len(w) > maxWord {
				var wb strings.Builder
				writeShortRun(&wb, w)
				w = wb.String()
			}
			words = append(words, w)
		}
		if leadingSpace {
			b.WriteByte(' ')
		}
		if len(words) > 64 {
			for k, w := range words[:32] {
				if k > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(w)
			}
			b.WriteString(" _odek_trunc_ ")
			for k, w := range words[len(words)-16:] {
				if k > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(w)
			}
		} else {
			for k, w := range words {
				if k > 0 {
					b.WriteByte(' ')
				}
				b.WriteString(w)
			}
		}
		if trailingSpace && len(words) > 0 {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// denySetVar stores name=val in vars while keeping *varsBytes <= maxDenyVarsBytes.
// Padding runs are compacted before storage so space- or word-doubling cannot
// inflate entries into evicting real command variables.
func denySetVar(vars map[string]string, varsBytes *int, dc *denyCtx, name, val string) bool {
	if len(val) > maxStaticWordBytes {
		if old, had := vars[name]; had {
			if varsBytes != nil {
				*varsBytes -= len(name) + len(old)
			}
			delete(vars, name)
		}
		return false
	}
	if dc != nil {
		dc.walkBudget -= len(val)/64 + 1
		if dc.walkBudget < 0 {
			dc.cuts++
			return false
		}
	}
	val = compactDenyVarVal(name, val, dc)
	oldLen := 0
	if old, had := vars[name]; had {
		oldLen = len(name) + len(old)
	}
	newLen := len(name) + len(val)
	if newLen > maxDenyVarsBytes {
		return false
	}
	if varsBytes != nil {
		for *varsBytes-oldLen+newLen > maxDenyVarsBytes {
			if dc != nil {
				dc.walkBudget -= len(vars) + 1
				if dc.walkBudget < 0 {
					dc.cuts++
					return false
				}
			}
			valCounts := make(map[string]int, len(vars))
			for k, v := range vars {
				if k != name {
					valCounts[v]++
				}
			}
			victim := ""
			victimDup := false
			victimLen := -1
			for k, v := range vars {
				if k == name {
					continue
				}
				isDup := valCounts[v] > 1
				sz := len(k) + len(v)
				if (isDup && !victimDup) || (isDup == victimDup && sz > victimLen) {
					victim = k
					victimDup = isDup
					victimLen = sz
				}
			}
			if victim == "" {
				return false
			}
			*varsBytes -= victimLen
			delete(vars, victim)
		}
		*varsBytes = *varsBytes - oldLen + newLen
	}
	vars[name] = val
	return true
}

func denyListHasConditional(list shList) bool {
	for _, item := range list.items {
		if item.op == "&&" || item.op == "||" {
			return true
		}
		for _, st := range item.stages {
			if st.comp != nil && denyNodeHasConditional(st.comp) {
				return true
			}
		}
	}
	return false
}

func denyNodeHasConditional(n *shNode) bool {
	if n == nil {
		return false
	}
	if denyListHasConditional(n.body) || denyListHasConditional(n.cond) {
		return true
	}
	for _, arm := range n.arms {
		if denyListHasConditional(arm.cond) || denyListHasConditional(arm.body) {
			return true
		}
	}
	if n.els != nil && denyListHasConditional(*n.els) {
		return true
	}
	if n.fn != nil && denyNodeHasConditional(n.fn) {
		return true
	}
	return false
}

// denyStageCondVars collects distinct variable names referenced in stage that
// have alternative candidate values in condVals (either > 1 candidate, or a
// single candidate that differs from the current value in vars — e.g. after a
// conditional unset or `set --`). Scans each token linearly without calling
// parseDefaultExpansion so unclosed `${` cannot trigger quadratic work, and
// captures `$@`/`$*` as well as nested references inside `${u:-$a}`.
func denyStageCondVars(stage []string, vars map[string]string, condVals map[string][]string, dc *denyCtx) []string {
	if len(condVals) == 0 {
		return nil
	}
	isRelevant := func(name string) bool {
		list := condVals[name]
		if len(list) == 0 {
			return false
		}
		if len(list) > 1 {
			return true
		}
		cur, has := vars[name]
		return !has || cur != list[0]
	}
	var names []string
	seen := make(map[string]bool)
	for _, tok := range stage {
		if strings.IndexByte(tok, '$') < 0 || isAssignment(tok) {
			continue
		}
		if dc != nil {
			dc.walkBudget -= len(tok)/256 + 1
			if dc.walkBudget < 0 {
				dc.cuts++
				return names
			}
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
			name := ""
			if j < len(tok) && (tok[j] == '@' || tok[j] == '*') {
				name = tok[j : j+1]
				j++
			} else {
				nameStart := j
				for j < len(tok) && isShellVarByte(tok[j]) {
					j++
				}
				if j > nameStart {
					name = tok[nameStart:j]
				}
			}
			if name != "" && isRelevant(name) && !seen[name] {
				seen[name] = true
				names = append(names, name)
				if len(names) >= maxDenyCondVars {
					return names
				}
			}
			if j > dollar+1 {
				pos = j
			} else {
				pos = dollar + 1
			}
		}
	}
	return names
}

func cloneCondVals(src map[string][]string) (map[string][]string, int) {
	if src == nil {
		return nil, 0
	}
	dst := make(map[string][]string, len(src))
	count := 0
	for k, list := range src {
		dst[k] = append([]string(nil), list...)
		count += len(list) + 1
	}
	return dst, count
}

func condValsCost(src map[string][]string) int {
	count := 0
	for _, list := range src {
		count += len(list) + 1
	}
	return count
}

// joinCapped joins parts with sep only if the resulting string fits within
// maxBytes, avoiding oversized transient allocations for `set --` and function args.
func joinCapped(parts []string, sep string, maxBytes int) (string, bool) {
	if len(parts) == 0 {
		return "", true
	}
	total := (len(parts) - 1) * len(sep)
	for _, p := range parts {
		total += len(p)
		if total > maxBytes {
			return "", false
		}
	}
	return strings.Join(parts, sep), true
}

// denyStageLiteral performs a bounded O(len(stage)) check against compiled
// denylist entries (including one level of literal shell -c, eval, wrapper,
// and code-body payloads) without touching dc.walkBudget.
func denyStageLiteral(stage []string, dc *denyCtx) bool {
	return denyStageLiteralDepth(stage, dc, 0)
}

func denyStageLiteralDepth(stage []string, dc *denyCtx, depth int) bool {
	peeled := denyPeel(stage)
	if len(peeled) == 0 {
		return false
	}
	if denyMatchesAny(peeled, dc.entries) {
		return true
	}
	un := unwrapWrappersFull(peeled)
	inner := denyPeel(un.inner)
	if len(inner) > 0 && denyMatchesAny(inner, dc.entries) {
		return true
	}
	if depth > 0 {
		return false
	}
	scanLit := func(payload string) bool {
		if payload == "" {
			return false
		}
		toks, ops, q, _ := tokenizeMarkedFull(payload)
		for _, st := range commandStagesQuoted(toks, ops, q) {
			if denyStageLiteralDepth(st, dc, 1) {
				return true
			}
		}
		return false
	}
	for _, p := range un.payloads {
		if scanLit(p) {
			return true
		}
	}
	for _, split := range un.splits {
		if denyStageLiteralDepth(append(tokenize(split), un.inner...), dc, 1) {
			return true
		}
	}
	if bodies, _ := stageCodeBodies(peeled, un); len(bodies) > 0 {
		for _, body := range bodies {
			if scanLit(body) {
				return true
			}
		}
	}
	checkCmdPayloads := func(cmd []string) bool {
		if len(cmd) == 0 {
			return false
		}
		name := commandName(cmd[0])
		for _, p := range commandStringPayloads(name, cmd) {
			if scanLit(p) {
				return true
			}
		}
		switch {
		case pipedShells[name]:
			if idx := shellInlineScriptIndex(cmd); idx >= 0 && scanLit(cmd[idx]) {
				return true
			}
			for i := 1; i+1 < len(cmd); i++ {
				if cmd[i] == "<<<" && scanLit(cmd[i+1]) {
					return true
				}
			}
		case name == "eval" && len(cmd) > 1:
			return scanLit(strings.Join(cmd[1:], " "))
		}
		return false
	}
	if checkCmdPayloads(peeled) {
		return true
	}
	if len(inner) > 0 && len(inner) != len(peeled) && checkCmdPayloads(inner) {
		return true
	}
	return false
}

// denyScanVars is denyScan with the shell variables earlier commands of the
// enclosing line assigned a statically known value, so `g=git; $g push` and
// `c=push; git $c` are matched as the commands they run. It also tracks
// aliases, command-table bindings (`hash -p`, `BASH_CMDS`), function
// definitions/calls, `set --` positional parameters, and static `for` loops.
func denyScanVars(cmd string, dc *denyCtx, depth int, inherited map[string]string, aliasSkip []string, as reading) bool {
	varsHash, hasVars := hashDenyVars(inherited, dc)
	return denyScanVarsWithHash(cmd, dc, depth, inherited, varsHash, hasVars, aliasSkip, as)
}

func denyScanVarsWithHash(cmd string, dc *denyCtx, depth int, inherited map[string]string, varsHash [32]byte, hasVars bool, aliasSkip []string, as reading) bool {
	if depth > maxSubstDepth {
		dc.cuts++
		return false
	}
	dc.walkBudget -= len(cmd)/64 + 1
	if dc.walkBudget < 0 {
		dc.cuts++
		return false
	}
	scanKey := hashDenyScanKeyWithVarsHash(cmd, varsHash, hasVars, aliasSkip, as)
	scan, mark := dc.firstVisit(scanKey, depth)
	if !scan {
		return false
	}
	defer dc.settle(scanKey, mark)
	main, subs := normalizeOpts(cmd, as)
	unquoted := unquotedVariableRefs(main)
	tokens, ops, quoted, _ := tokenizeMarkedFull(main)
	prog := parseShellQuoted(tokens, ops, quoted)

	cloneVars := func(src map[string]string) (map[string]string, int) {
		dst := make(map[string]string, len(src))
		total := 0
		for k, v := range src {
			dst[k] = v
			total += len(k) + len(v)
		}
		return dst, total
	}
	cloneFuncs := func(src map[string]*shNode) map[string]*shNode {
		dst := make(map[string]*shNode, len(src))
		for k, v := range src {
			dst[k] = v
		}
		return dst
	}

	runPass := func(mode denyCondMode) (bool, map[string]string) {
		if dc.walkBudget < 0 {
			dc.cuts++
			return false, nil
		}
		vars, varsBytes := cloneVars(inherited)
		aliases := newAliasTable()
		funcs := make(map[string]*shNode)
		funcRunning := make(map[string]bool)
		var activeLocals map[string]bool
		var condVals map[string][]string
		if mode == denyCondApply {
			condVals = make(map[string][]string)
		}

		withIsolated := func(fn func() bool) bool {
			cost := len(vars) + len(funcs) + aliases.size() + condValsCost(condVals) + 1
			if dc.walkBudget-cost < dc.loopReserve {
				dc.cuts++
				return false
			}
			dc.walkBudget -= cost
			savedVars, savedBytes, savedFuncs, savedAliases, savedCond := vars, varsBytes, funcs, aliases, condVals
			vars, varsBytes = cloneVars(savedVars)
			funcs = cloneFuncs(savedFuncs)
			aliases = savedAliases.clone()
			condVals, _ = cloneCondVals(savedCond)
			hit := fn()
			vars, varsBytes, funcs, aliases, condVals = savedVars, savedBytes, savedFuncs, savedAliases, savedCond
			return hit
		}

		forEachStageCondCombo := func(stage []string, fn func(exp []string) bool) bool {
			if len(condVals) == 0 || dc.walkBudget < 0 {
				return false
			}
			refNames := denyStageCondVars(stage, vars, condVals, dc)
			if len(refNames) == 0 {
				return false
			}
			// Linear single-variable pass across all referenced conditional vars
			// so unrelated conditional variables cannot mask a 5th variable.
			singleTries := 0
			for _, name := range refNames {
				if singleTries >= maxDenyCondSingleTries || dc.walkBudget < 0 {
					break
				}
				oldVal, hadOld := vars[name]
				for _, cand := range condVals[name] {
					if singleTries >= maxDenyCondSingleTries || dc.walkBudget < 0 {
						break
					}
					if hadOld && cand == oldVal {
						continue
					}
					singleTries++
					vars[name] = cand
					exp := denyExpand(stage, vars, &varsBytes, unquoted, dc, false, nil)
					if fn(exp) {
						if hadOld {
							vars[name] = oldVal
						} else {
							delete(vars, name)
						}
						return true
					}
				}
				if hadOld {
					vars[name] = oldVal
				} else {
					delete(vars, name)
				}
			}
			if len(refNames) < 2 {
				return false
			}
			comboNames := refNames
			if len(comboNames) > 4 {
				comboNames = comboNames[:4]
			}
			combos := 0
			var tryIdx func(k int) bool
			tryIdx = func(k int) bool {
				if combos >= maxDenyCondCombos || dc.walkBudget < 0 {
					return false
				}
				if k == len(comboNames) {
					combos++
					exp := denyExpand(stage, vars, &varsBytes, unquoted, dc, false, nil)
					return fn(exp)
				}
				name := comboNames[k]
				oldVal, hadOld := vars[name]
				for _, cand := range condVals[name] {
					if combos >= maxDenyCondCombos || dc.walkBudget < 0 {
						break
					}
					vars[name] = cand
					if tryIdx(k + 1) {
						if hadOld {
							vars[name] = oldVal
						} else {
							delete(vars, name)
						}
						return true
					}
				}
				if hadOld {
					vars[name] = oldVal
				} else {
					delete(vars, name)
				}
				return false
			}
			return tryIdx(0)
		}

		checkStageCondCombos := func(stage []string) bool {
			return forEachStageCondCombo(stage, func(exp []string) bool {
				if denyStage(exp, dc, depth) {
					return true
				}
				if exps, _ := aliases.expansions(exp, aliasSkip); len(exps) > 0 {
					for _, aexp := range exps {
						if dc.walkBudget < 0 {
							break
						}
						nextSkip := append(append([]string(nil), aliasSkip...), aexp.names...)
						if denyScanVars(aexp.text, dc, depth+1, vars, nextSkip, as) {
							return true
						}
					}
				}
				return false
			})
		}

		checkStage := func(stage []string, earlier [][]string, allowDefaultAssign, isolate, inCond bool) ([]string, bool) {
			stageBytes := 0
			for _, tok := range stage {
				stageBytes += len(tok)
			}
			dc.walkBudget -= stageBytes/64 + 1
			if dc.walkBudget < 0 {
				dc.cuts++
				return nil, false
			}
			var cv map[string][]string
			if inCond {
				cv = condVals
			}
			expanded := denyExpand(stage, vars, &varsBytes, unquoted, dc, allowDefaultAssign, cv)
			if denyStage(expanded, dc, depth) {
				return expanded, true
			}
			if checkStageCondCombos(stage) {
				return expanded, true
			}
			if stageHasParameterBrace(stage) && denyStage(stage, dc, depth) {
				return expanded, true
			}
			if len(earlier) > 0 && denyStaticPipeFeed(earlier, expanded, dc, depth) {
				return expanded, true
			}
			if denyArgvComposerFeed(earlier, expanded, dc, depth) {
				return expanded, true
			}
			// Alias and command-table (`hash -p`, `BASH_CMDS`) expansions.
			if exps, _ := aliases.expansions(expanded, aliasSkip); len(exps) > 0 {
				for _, exp := range exps {
					if dc.walkBudget < 0 {
						break
					}
					nextSkip := append(append([]string(nil), aliasSkip...), exp.names...)
					if denyScanVars(exp.text, dc, depth+1, vars, nextSkip, as) {
						return expanded, true
					}
				}
			}
			if isolate {
				return expanded, false
			}
			// Record alias, hash, and BASH_CMDS bindings for subsequent stages.
			inner, _ := unwrapWrappers(expanded)
			aliases.bindBashCmds(expanded, inner)
			if len(inner) > 0 {
				switch commandName(inner[0]) {
				case "alias":
					aliases.define(inner[1:])
				case "hash":
					aliases.bindHash(inner[1:])
				case "set":
					if pos, ok := setPositionalOperands(inner[1:]); ok {
						for k := 1; k <= 9; k++ {
							key := strconv.Itoa(k)
							if old, had := vars[key]; had {
								if inCond {
									recordDenyCondVal(condVals, key, old)
								}
								varsBytes -= len(key) + len(old)
								delete(vars, key)
							}
							if !inCond && condVals != nil {
								delete(condVals, key)
							}
						}
						for k := 1; k <= 9 && k <= len(pos); k++ {
							key := strconv.Itoa(k)
							if inCond {
								recordDenyCondVal(condVals, key, pos[k-1])
							}
							denySetVar(vars, &varsBytes, dc, key, pos[k-1])
						}
						atVal, atOK := joinCapped(pos, "\x00", maxStaticWordBytes)
						starVal, starOK := joinCapped(pos, " ", maxStaticWordBytes)
						if inCond {
							if old, had := vars["@"]; had {
								recordDenyCondVal(condVals, "@", old)
							}
							if old, had := vars["*"]; had {
								recordDenyCondVal(condVals, "*", old)
							}
							if atOK {
								recordDenyCondVal(condVals, "@", atVal)
							}
							if starOK {
								recordDenyCondVal(condVals, "*", starVal)
							}
						} else if condVals != nil {
							delete(condVals, "@")
							delete(condVals, "*")
						}
						if atOK {
							denySetVar(vars, &varsBytes, dc, "@", atVal)
						} else if old, had := vars["@"]; had {
							varsBytes -= 1 + len(old)
							delete(vars, "@")
						}
						if starOK {
							denySetVar(vars, &varsBytes, dc, "*", starVal)
						} else if old, had := vars["*"]; had {
							varsBytes -= 1 + len(old)
							delete(vars, "*")
						}
					}
				}
			}
			return expanded, false
		}

		var walkList func(shList, bool) bool
		var walkNode func(*shNode, bool, bool) bool
		walkNode = func(n *shNode, isolate, inCond bool) bool {
			if n == nil {
				return false
			}
			if dc.walkBudget--; dc.walkBudget < 0 {
				dc.cuts++
				return false
			}
			switch n.kind {
			case nodeFunc:
				if !isolate && n.name != "" && n.fn != nil {
					funcs[n.name] = n.fn
				}
				// Definition-time scan runs on a cloned environment so an uncalled
				// function body cannot clobber live variables or condVals in the outer scope.
				return withIsolated(func() bool { return walkNode(n.fn, false, false) })
			case nodeSubshell, nodeCoproc:
				return withIsolated(func() bool { return walkList(n.body, false) })
			case nodeGroup:
				if isolate {
					return withIsolated(func() bool { return walkList(n.body, false) })
				}
				return walkList(n.body, inCond)
			case nodeWhile:
				return withIsolated(func() bool { return walkList(n.cond, false) || walkList(n.body, false) })
			case nodeIf:
				for _, arm := range n.arms {
					if withIsolated(func() bool { return walkList(arm.cond, false) || walkList(arm.body, false) }) {
						return true
					}
				}
				if n.els != nil {
					if withIsolated(func() bool { return walkList(*n.els, false) }) {
						return true
					}
				}
			case nodeCase:
				for _, arm := range n.arms {
					if withIsolated(func() bool { return walkList(arm.body, false) }) {
						return true
					}
				}
			case nodeFor:
				runFor := func() bool {
					if n.name != "" && n.hasIn && len(n.words) > 0 {
						const maxForElems = 64
						hasJump := n.body.containsJump()
						trackCond := condVals != nil && (inCond || hasJump)
						if trackCond {
							if old, hadOld := vars[n.name]; hadOld {
								recordDenyCondVal(condVals, n.name, old)
							}
						}
						// Deduplicate repeated words before applying maxForElems so
						// padding cannot push out a distinct word or the final word.
						dedupWords := make([]string, 0, min(len(n.words), maxForElems+1))
						seenW := make(map[string]bool, min(len(n.words), maxForElems+1))
						lastRaw := n.words[len(n.words)-1]
						for i := 0; i < len(n.words)-1; i++ {
							w := n.words[i]
							if seenW[w] {
								continue
							}
							seenW[w] = true
							dedupWords = append(dedupWords, w)
						}
						dedupWords = append(dedupWords, lastRaw)
						rawWords := dedupWords
						if len(rawWords) > maxForElems {
							picked := make([]string, 0, maxForElems)
							picked = append(picked, rawWords[:maxForElems-1]...)
							picked = append(picked, rawWords[len(rawWords)-1])
							rawWords = picked
						}
						var elems []string
						seenElem := make(map[string]bool, maxForElems)
						for wi, w := range rawWords {
							if dc.walkBudget < dc.loopReserve {
								break
							}
							expW := denyExpand([]string{w}, vars, &varsBytes, unquoted, dc, false, nil)
							isLastWord := wi == len(rawWords)-1
							for idx, elem := range expW {
								isFinal := isLastWord && idx == len(expW)-1
								if !isFinal && seenElem[elem] {
									continue
								}
								seenElem[elem] = true
								if len(elems) < maxForElems {
									elems = append(elems, elem)
								} else if isFinal {
									elems[len(elems)-1] = elem
								}
							}
						}
						bodyCond := inCond || hasJump
						for _, elem := range elems {
							if dc.walkBudget < dc.loopReserve {
								// Keep reserve budget for top-level commands after the loop.
								dc.cuts++
								break
							}
							if trackCond {
								recordDenyCondVal(condVals, n.name, elem)
							}
							denySetVar(vars, &varsBytes, dc, n.name, elem)
							if walkList(n.body, bodyCond) {
								return true
							}
						}
						// Ensure final loop value is retained even if loop iterations stopped early.
						if len(elems) > 0 {
							lastElem := elems[len(elems)-1]
							if trackCond {
								recordDenyCondVal(condVals, n.name, lastElem)
							} else if condVals != nil {
								delete(condVals, n.name)
							}
							denySetVar(vars, &varsBytes, dc, n.name, lastElem)
						}
						return false
					}
					// A `for` with an empty word list executes 0 times in bash/sh;
					// scan its body in an isolated env so assignments never leak out.
					return withIsolated(func() bool { return walkList(n.body, false) })
				}
				if isolate {
					return withIsolated(runFor)
				}
				return runFor()
			}
			return false
		}

		dispatchFunc := func(exp []string, isolate, inCond bool) bool {
			call := functionCallAt(exp, funcs)
			if call < 0 {
				return false
			}
			fname := exp[call]
			if funcRunning[fname] {
				return false
			}
			funcRunning[fname] = true
			runFn := func() bool {
				cost := len(vars) + condValsCost(condVals) + 1
				if dc.walkBudget-cost < dc.loopReserve {
					dc.cuts++
					return false
				}
				dc.walkBudget -= cost
				saved, _ := cloneVars(vars)
				savedCond, _ := cloneCondVals(condVals)
				inlineNames := assignedNames(exp[:call])
				denyAssign(exp[:call], vars, &varsBytes, dc, false, nil, false, nil)
				if condVals != nil {
					for _, name := range inlineNames {
						delete(condVals, name)
					}
				}
				args := redirectFreeArguments(exp[call+1:])
				for k := 1; k <= 9; k++ {
					key := strconv.Itoa(k)
					if old, had := vars[key]; had {
						varsBytes -= len(key) + len(old)
						delete(vars, key)
					}
					if condVals != nil {
						delete(condVals, key)
					}
				}
				for k := 1; k <= 9 && k <= len(args); k++ {
					denySetVar(vars, &varsBytes, dc, strconv.Itoa(k), args[k-1])
				}
				if condVals != nil {
					delete(condVals, "@")
					delete(condVals, "*")
				}
				if atVal, ok := joinCapped(args, "\x00", maxStaticWordBytes); ok {
					denySetVar(vars, &varsBytes, dc, "@", atVal)
				} else if old, had := vars["@"]; had {
					varsBytes -= 1 + len(old)
					delete(vars, "@")
				}
				if starVal, ok := joinCapped(args, " ", maxStaticWordBytes); ok {
					denySetVar(vars, &varsBytes, dc, "*", starVal)
				} else if old, had := vars["*"]; had {
					varsBytes -= 1 + len(old)
					delete(vars, "*")
				}
				prevLocals := activeLocals
				myLocals := make(map[string]bool)
				activeLocals = myLocals
				hitFn := walkNode(funcs[fname], false, inCond)
				activeLocals = prevLocals
				restoreKey := func(key string) {
					if v, ok := saved[key]; ok {
						denySetVar(vars, &varsBytes, dc, key, v)
					} else if old, had := vars[key]; had {
						varsBytes -= len(key) + len(old)
						delete(vars, key)
					}
					if condVals != nil {
						if cv, ok := savedCond[key]; ok {
							condVals[key] = cv
						} else {
							delete(condVals, key)
						}
					}
				}
				for k := 1; k <= 9; k++ {
					restoreKey(strconv.Itoa(k))
				}
				for _, key := range []string{"@", "*"} {
					restoreKey(key)
				}
				for _, name := range inlineNames {
					restoreKey(name)
				}
				for name := range myLocals {
					restoreKey(name)
				}
				return hitFn
			}
			var hitFn bool
			if isolate {
				hitFn = withIsolated(runFn)
			} else {
				hitFn = runFn()
			}
			funcRunning[fname] = false
			return hitFn
		}

		walkList = func(list shList, outerCond bool) bool {
			for idx, item := range list.items {
				if dc.walkBudget--; dc.walkBudget < 0 {
					dc.cuts++
					return false
				}
				backgrounded := item.bg || (idx+1 < len(list.items) && list.items[idx+1].op == "&")
				conditional := outerCond || item.op == "&&" || item.op == "||"
				inSubshell := len(item.stages) > 1 || backgrounded
				isolate := inSubshell || (conditional && mode == denyCondIsolate)
				allowDefault := !isolate
				var earlier [][]string
				earlierBytes := 0
				for _, st := range item.stages {
					if st.comp != nil {
						if walkNode(st.comp, isolate, conditional && !isolate) {
							return true
						}
						earlier = append(earlier, []string{"cat"})
						earlierBytes += 3
						continue
					}
					expanded, hit := checkStage(st.words, earlier, allowDefault, isolate, conditional && !isolate)
					if hit {
						return true
					}
					if dispatchFunc(expanded, isolate, conditional && !isolate) {
						return true
					}
					if len(funcs) > 0 && len(condVals) > 0 {
						if forEachStageCondCombo(st.words, func(comboExp []string) bool {
							return dispatchFunc(comboExp, true, false)
						}) {
							return true
						}
					}
					stageBytes := 0
					for _, t := range expanded {
						stageBytes += len(t)
					}
					if earlierBytes+stageBytes <= maxDenyEarlierBytes {
						earlier = append(earlier, expanded)
						earlierBytes += stageBytes
					} else if len(expanded) > 0 {
						// Retain a compact prefix without holding oversized stages live.
						keep := min(len(expanded), 8)
						short := make([]string, 0, keep)
						for _, t := range expanded[:keep] {
							if len(t) <= 256 {
								short = append(short, t)
							}
						}
						if len(short) > 0 {
							earlier = append(earlier, short)
						}
					}
				}
				if !isolate && len(item.stages) == 1 && item.stages[0].comp == nil {
					denyAssign(item.stages[0].words, vars, &varsBytes, dc, allowDefault, condVals, conditional, activeLocals)
				}
			}
			return false
		}

		if walkList(prog.list, false) {
			return true, vars
		}
		if dc.walkBudget < 0 {
			if depth == 0 {
				// Even when loop/expansion budget is exhausted, still run a
				// linear O(N) literal scan over top-level stages so loops
				// cannot hide trailing denied commands.
				for _, stage := range commandStagesQuoted(tokens, ops, quoted) {
					if denyStageLiteral(stage, dc) {
						return true, vars
					}
				}
			}
			return false, vars
		}
		// Fallback flat scan in case compound parsing was partial/malformed.
		for _, stage := range commandStagesQuoted(tokens, ops, quoted) {
			if dc.walkBudget < 0 {
				if depth == 0 && denyStageLiteral(stage, dc) {
					return true, vars
				}
				continue
			}
			if denyStage(denyExpand(stage, vars, &varsBytes, unquoted, dc, false, nil), dc, depth) {
				return true, vars
			}
			if stageHasParameterBrace(stage) && denyStage(stage, dc, depth) {
				return true, vars
			}
		}
		return false, vars
	}

	hit, vars := runPass(denyCondApply)
	if hit {
		return true
	}
	var altVars []map[string]string
	if dc.walkBudget >= 0 && denyListHasConditional(prog.list) {
		hitIso, isoVars := runPass(denyCondIsolate)
		if hitIso {
			return true
		}
		if isoVars != nil {
			altVars = append(altVars, isoVars)
		}
	}
	// Precompute variable-map digests once before iterating substitutions so
	// repeated `$(...)` calls never re-hash the full vars map per substitution.
	subVarsHash, subHasVars := hashDenyVars(vars, dc)
	altHashes := make([][32]byte, len(altVars))
	altHasVars := make([]bool, len(altVars))
	for i, av := range altVars {
		altHashes[i], altHasVars[i] = hashDenyVars(av, dc)
	}
	unanalysable := false
	flatSubBytes := 4*len(cmd) + 4096
	for _, sub := range subs {
		if sub == unanalysableSubstitution {
			unanalysable = true
			continue
		}
		if dc.walkBudget < 0 {
			if depth == 0 && flatSubBytes > 0 {
				flatSubBytes -= len(sub) + 1
				subToks, subOps, subQuoted, _ := tokenizeMarkedFull(sub)
				for _, st := range commandStagesQuoted(subToks, subOps, subQuoted) {
					if denyStageLiteral(st, dc) {
						return true
					}
				}
			}
			continue
		}
		if denyScanVarsWithHash(sub, dc, depth+1, vars, subVarsHash, subHasVars, nil, as) {
			return true
		}
		for i, av := range altVars {
			if dc.walkBudget < 0 {
				break
			}
			if denyScanVarsWithHash(sub, dc, depth+1, av, altHashes[i], altHasVars[i], nil, as) {
				return true
			}
		}
	}
	// Only run the unanalysable-heredoc fallback when an actual unquoted `<<`
	// heredoc operator (not `<<<`, quoted `"<<"`, or `$(( 1 << 2 ))`) survives
	// line-continuation joining and consumeHeredocs; scan the consumed text so
	// already-consumed data heredocs (e.g. README.md) are never re-exposed.
	if unanalysable && dc.walkBudget >= 0 {
		joined := joinLineContinuationsOpts(cmd, as.dash)
		if hasUnquotedHeredocOp(joined) {
			consumed := consumeHeredocs(joined)
			if hasUnquotedHeredocOp(consumed) {
				if flat, changed := replaceHeredocOps(consumed); changed {
					if denyScanVarsWithHash(flat, dc, depth+1, vars, subVarsHash, subHasVars, nil, as) {
						return true
					}
					if sanitized := flattenUnanalysableHeredoc(consumed); sanitized != flat && dc.walkBudget >= 0 {
						if denyScanVarsWithHash(sanitized, dc, depth+1, vars, subVarsHash, subHasVars, nil, as) {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// maxDenyVarsBytes caps the total byte size of tracked variables in a single
// denyScanVars scope across both explicit assignments and `${name:=word}`
// default assignments.
const maxDenyVarsBytes = 512 << 10

// hasUnquotedHeredocOp reports whether s contains an unquoted `<<` heredoc
// operator outside quotes and non-command frames (ignoring `<<<`, quoted
// `"<<"`, and arithmetic bit-shifts like `$(( 1 << 2 ))`).
func hasUnquotedHeredocOp(s string) bool {
	if !strings.Contains(s, "<<") {
		return false
	}
	var lex shellLex
	for i := 0; i < len(s); {
		if !lex.single && !lex.double && !lex.inNonCommandFrame() &&
			s[i] == '<' && i+1 < len(s) && s[i+1] == '<' &&
			(i == 0 || s[i-1] != '<') && (i+2 >= len(s) || s[i+2] != '<') {
			return true
		}
		i += lex.advance(s, i)
	}
	return false
}

// replaceHeredocOps replaces every non-here-string `<<` operator with ` ; ` so
// a single flat denylist rescan of an unanalysable heredoc-in-$(...) command
// still inspects operator-line commands, heredoc bodies, and cross-line vars.
func replaceHeredocOps(cmd string) (string, bool) {
	if !strings.Contains(cmd, "<<") {
		return cmd, false
	}
	var b strings.Builder
	b.Grow(len(cmd))
	changed := false
	for i := 0; i < len(cmd); {
		if cmd[i] == '<' && i+1 < len(cmd) && cmd[i+1] == '<' {
			if i+2 < len(cmd) && cmd[i+2] == '<' {
				b.WriteString("<<<")
				i += 3
				continue
			}
			b.WriteString(" ; ")
			changed = true
			i += 2
			continue
		}
		b.WriteByte(cmd[i])
		i++
	}
	return b.String(), changed
}

// flattenUnanalysableHeredoc builds a single-pass sanitized copy of an
// unanalysable heredoc command so stray quotes, line continuations, or
// unmatched `)` inside a heredoc body cannot hide subsequent commands or
// cross-line variable assignments in the flat denylist rescan. Quote
// termination is tracked with shell quoting rules (`\'` is literal inside
// `'...'`, escaped inside `$'...'`, and `'` is literal inside `"..."`): lines
// with balanced quotes keep them intact, while lines leaving a quote open have
// that quote character neutralized, and `$(` / unmatched `)` become ` ; `.
func flattenUnanalysableHeredoc(cmd string) string {
	// Strip line continuations before replacing `<<` and `$(` so split
	// `$\`+`\n(cat <\`+`\n<X` inside an unanalysable heredoc cannot re-form
	// an unanalysable substitution on the flat rescan.
	if strings.Contains(cmd, "\\\n") {
		cmd = strings.ReplaceAll(cmd, "\\\n", "")
	}
	flat, _ := replaceHeredocOps(cmd)
	lines := strings.Split(flat, "\n")
	var out strings.Builder
	out.Grow(len(flat) + 16)
	parenDepth := 0
	for li, line := range lines {
		if li > 0 {
			out.WriteByte('\n')
		}
		inS, inANSI, inD, inBT := false, false, false, false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if inS {
				if inANSI && c == '\\' && i+1 < len(line) {
					i++
					continue
				}
				if c == '\'' {
					inS, inANSI = false, false
				}
				continue
			}
			if inD {
				if c == '\\' && i+1 < len(line) {
					i++
					continue
				}
				if c == '"' {
					inD = false
				}
				continue
			}
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == '$' && i+1 < len(line) && line[i+1] == '\'' {
				inS, inANSI = true, true
				i++
				continue
			}
			switch c {
			case '\'':
				inS = true
			case '"':
				inD = true
			case '`':
				inBT = !inBT
			}
		}
		stripQuotes := inS || inD || inBT
		for i := 0; i < len(line); i++ {
			c := line[i]
			if c == '$' && i+1 < len(line) && line[i+1] == '(' {
				out.WriteString(" ; ")
				i++
				continue
			}
			if stripQuotes && (c == '\'' || c == '"' || c == '`') {
				out.WriteByte(' ')
				continue
			}
			if c == '(' {
				parenDepth++
				out.WriteByte(c)
				continue
			}
			if c == ')' {
				if parenDepth > 0 {
					parenDepth--
					out.WriteByte(c)
				} else {
					out.WriteString(" ; ")
				}
				continue
			}
			out.WriteByte(c)
		}
	}
	return out.String()
}

// denyExpand substitutes known variables into a stage. An unquoted reference
// that is a whole word and whose value holds several words splits into those
// words, as the shell would, so `$cmd` with cmd="git push" is two tokens.
// Caps both token count and total expanded stage bytes to bound heap usage.
func denyExpand(stage []string, vars map[string]string, varsBytes *int, unquoted map[string]bool, dc *denyCtx, allowDefaultAssign bool, condVals map[string][]string) []string {
	if len(vars) == 0 && !stageHasParameterBrace(stage) {
		return stage
	}
	out := make([]string, 0, len(stage))
	totalBytes := 0
	appendParts := func(parts []string) bool {
		if dc != nil {
			dc.walkBudget -= len(parts)
			if dc.walkBudget < 0 {
				dc.cuts++
				return false
			}
		}
		if rem := maxDenyExpandTokens - len(out); len(parts) > rem {
			parts = parts[:rem]
		}
		for _, p := range parts {
			if totalBytes+len(p) > maxDenyExpandedStageBytes {
				return false
			}
			if dc != nil && len(p) >= 256 {
				dc.walkBudget -= len(p) / 256
				if dc.walkBudget < 0 {
					dc.cuts++
					return false
				}
			}
			totalBytes += len(p)
			out = append(out, p)
		}
		return true
	}
	for _, tok := range stage {
		if len(out) >= maxDenyExpandTokens || totalBytes >= maxDenyExpandedStageBytes {
			break
		}
		if strings.IndexByte(tok, '$') < 0 || isAssignment(tok) {
			if totalBytes+len(tok) > maxDenyExpandedStageBytes {
				break
			}
			totalBytes += len(tok)
			out = append(out, tok)
			continue
		}
		if tok == "$@" || tok == "${@}" {
			if raw, ok := vars["@"]; ok {
				if raw != "" {
					if !appendParts(strings.Split(raw, "\x00")) {
						break
					}
				}
				continue
			}
		}
		if tok == "$*" || tok == "${*}" {
			if raw, ok := vars["*"]; ok {
				if raw != "" {
					if !appendParts(strings.Fields(raw)) {
						break
					}
				}
				continue
			}
		}
		if name, end := variableReference(tok, 0); name != "" && end == len(tok) && tok[0] == '$' {
			if value, ok := vars[name]; ok && unquoted[name] && strings.ContainsAny(value, " \t\n") {
				if !appendParts(tokenize(value)) {
					break
				}
				continue
			}
		}
		sub := denySubstitute(tok, vars, varsBytes, dc, allowDefaultAssign, condVals, 0)
		if dc != nil && len(sub) >= 256 {
			dc.walkBudget -= len(sub) / 256
			if dc.walkBudget < 0 {
				dc.cuts++
				break
			}
		}
		if totalBytes+len(sub) > maxDenyExpandedStageBytes {
			break
		}
		totalBytes += len(sub)
		out = append(out, sub)
	}
	return out
}

// denySubstitute replaces each reference to a known variable inside one word,
// capping recursion depth, work budget, expanded output, and stored var bytes.
func denySubstitute(tok string, vars map[string]string, varsBytes *int, dc *denyCtx, allowDefaultAssign bool, condVals map[string][]string, recDepth int) string {
	if recDepth > maxSubstDepth || (dc != nil && dc.walkBudget < 0) {
		return tok
	}
	var b strings.Builder
	writeCapped := func(s string) bool {
		if b.Len()+len(s) > maxStaticWordBytes {
			return false
		}
		b.WriteString(s)
		return true
	}
	for pos := 0; pos < len(tok); {
		if dc != nil {
			dc.walkBudget--
			if dc.walkBudget < 0 {
				dc.cuts++
				return tok
			}
		}
		dollar := strings.IndexByte(tok[pos:], '$')
		if dollar < 0 {
			if !writeCapped(tok[pos:]) {
				return tok
			}
			break
		}
		dollar += pos
		if !writeCapped(tok[pos:dollar]) {
			return tok
		}
		name, end := variableReference(tok, dollar)
		if name == "" && dollar+1 < len(tok) && tok[dollar+1] == '{' {
			if d, isDefault := parseDefaultExpansion(tok, dollar); isDefault {
				if dc != nil {
					dc.walkBudget -= d.end - dollar
					if dc.walkBudget < 0 {
						dc.cuts++
						return tok
					}
				}
				value, known := vars[d.name]
				if text, resolved := d.resolve(value, known, func(w string) string {
					return denySubstitute(w, vars, varsBytes, dc, allowDefaultAssign, condVals, recDepth+1)
				}); resolved {
					if allowDefaultAssign && d.op == "=" && (!known || (value == "" && d.colon)) &&
						len(text) <= maxStaticWordBytes && !strings.Contains(text, dynamicSubstToken) && !strings.Contains(text, "$") {
						if condVals != nil {
							if known {
								recordDenyCondVal(condVals, d.name, value)
							}
							recordDenyCondVal(condVals, d.name, text)
						}
						denySetVar(vars, varsBytes, dc, d.name, text)
					}
					if !writeCapped(text) {
						return tok
					}
					pos = d.end
					continue
				}
				// Unresolved `${name:+word}`: skip past the closing `}` to
				// avoid O(N^2) rescanning of nested `${name:+...}` chains.
				if !writeCapped(tok[dollar:d.end]) {
					return tok
				}
				pos = d.end
				continue
			}
			// Charge unclosed `${...` scans so repeated `${a:-` cannot cause O(N^2) work.
			if dc != nil {
				dc.walkBudget -= len(tok) - dollar
				if dc.walkBudget < 0 {
					dc.cuts++
					return tok
				}
			}
		}
		value, ok := vars[name]
		if name == "" || !ok {
			if !writeCapped("$") {
				return tok
			}
			pos = dollar + 1
			continue
		}
		if !writeCapped(value) {
			return tok
		}
		pos = end
	}
	return b.String()
}

func hasDeclareGlobalFlag(args []string) bool {
	for _, tok := range args {
		if tok == "--" || !strings.HasPrefix(tok, "-") || tok == "-" {
			break
		}
		if strings.ContainsRune(tok[1:], 'g') {
			return true
		}
	}
	return false
}

// denyAssign records the assignments of a stage that only assigns (also
// through export/declare/readonly/local). A value that still holds a
// reference or a command-output marker is unknown, and so is any earlier
// value of that name. When condVals is active, conditional writes record
// candidates and unconditional writes referencing condVals propagate them
// (e.g. `true && a=rm; false && a=echo; b="$a"`). When locals is non-nil
// (inside a function body), `local` and non-`-g` `declare`/`typeset` names
// are recorded in locals so dispatchFunc restores the caller's values.
func denyAssign(stage []string, vars map[string]string, varsBytes *int, dc *denyCtx, allowDefaultAssign bool, condVals map[string][]string, inCond bool, locals map[string]bool) {
	delVar := func(name string) {
		if old, had := vars[name]; had {
			if inCond && condVals != nil {
				recordDenyCondVal(condVals, name, old)
			}
			if varsBytes != nil {
				*varsBytes -= len(name) + len(old)
			}
			delete(vars, name)
		}
		if !inCond && condVals != nil {
			delete(condVals, name)
		}
	}
	isLocalDecl := false
	if len(stage) > 0 {
		switch stage[0] {
		case "local":
			isLocalDecl = locals != nil
			stage = stage[1:]
		case "declare", "typeset":
			stage = stage[1:]
			if locals != nil && !hasDeclareGlobalFlag(stage) {
				isLocalDecl = true
			}
		case "export", "readonly":
			stage = stage[1:]
		}
	}
	if len(stage) > 0 && !isLocalDecl {
		switch stage[0] {
		case "read", "mapfile", "readarray", "getopts", "unset":
			// These rebind or remove the named variables at run time.
			for _, name := range stage[1:] {
				delVar(name)
			}
			return
		}
	}
	for _, tok := range stage {
		if _, _, _, _, ok := denyAssignmentWord(tok); !ok {
			if tok == dynamicSubstToken || tok == procSubstToken {
				// `name=$(cmd)` leaves the marker as a word after `name=`.
				for _, t := range stage {
					if name, _, _, _, ok := denyAssignmentWord(t); ok {
						if isLocalDecl {
							locals[name] = true
						}
						delVar(name)
					}
				}
			}
			if strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "+") {
				continue
			}
			if isLocalDecl && isValidVarName(tok) {
				continue
			}
			return
		}
	}
	var defCond map[string][]string
	if inCond {
		defCond = condVals
	}
	const maxDenyPropCombos = 16
	for _, tok := range stage {
		if isLocalDecl && isValidVarName(tok) {
			locals[tok] = true
			delVar(tok)
			continue
		}
		name, rawValue, appended, element, ok := denyAssignmentWord(tok)
		if !ok {
			continue
		}
		if isLocalDecl {
			locals[name] = true
		}
		if element == denyOtherElement {
			// Another element leaves what $NAME expands to alone.
			continue
		}
		if _, known := vars[name]; known && element == denyUnplacedElement {
			// The element may be any: a value the scan knows is kept.
			continue
		}
		// If rawValue references variables in condVals, evaluate bounded
		// candidate values so conditional assignments propagate through `b="$a"`.
		var propCands []string
		if condVals != nil && strings.IndexByte(rawValue, '$') >= 0 {
			refNames := denyStageCondVars([]string{rawValue}, vars, condVals, dc)
			if len(refNames) > 4 {
				refNames = refNames[:4]
			}
			if len(refNames) > 0 {
				combos := 0
				var evalCond func(k int)
				evalCond = func(k int) {
					if combos >= maxDenyPropCombos || (dc != nil && dc.walkBudget < 0) {
						return
					}
					if k == len(refNames) {
						combos++
						cand := denySubstitute(rawValue, vars, varsBytes, dc, false, nil, 0)
						if appended {
							if old, known := vars[name]; known || os.Getenv(name) == "" {
								cand = old + cand
							} else {
								return
							}
						}
						if !strings.ContainsAny(cand, "$`") && !strings.Contains(cand, dynamicSubstToken) && len(cand) <= maxStaticWordBytes {
							propCands = append(propCands, cand)
						}
						return
					}
					rn := refNames[k]
					oldV, hadV := vars[rn]
					for _, cv := range condVals[rn] {
						if combos >= maxDenyPropCombos || (dc != nil && dc.walkBudget < 0) {
							break
						}
						vars[rn] = cv
						evalCond(k + 1)
					}
					if hadV {
						vars[rn] = oldV
					} else {
						delete(vars, rn)
					}
				}
				evalCond(0)
			}
		}
		value := denySubstitute(rawValue, vars, varsBytes, dc, allowDefaultAssign, defCond, 0)
		if appended {
			// NAME+=value appends to a known value; to an unknown one it
			// leaves a value only known at run time.
			old, known := vars[name]
			if !known && os.Getenv(name) != "" {
				delVar(name)
				continue
			}
			value = old + value
		}
		if strings.ContainsAny(value, "$`") || strings.Contains(value, dynamicSubstToken) || len(value) > maxStaticWordBytes {
			delVar(name)
			continue
		}
		if condVals != nil {
			if inCond {
				if old, existed := vars[name]; existed {
					recordDenyCondVal(condVals, name, old)
				}
				recordDenyCondVal(condVals, name, value)
				for _, pc := range propCands {
					recordDenyCondVal(condVals, name, pc)
				}
			} else if len(propCands) > 0 {
				delete(condVals, name)
				recordDenyCondVal(condVals, name, value)
				for _, pc := range propCands {
					recordDenyCondVal(condVals, name, pc)
				}
			} else {
				delete(condVals, name)
			}
		}
		denySetVar(vars, varsBytes, dc, name, value)
	}
}

// denyElement says which part of a variable an assignment word writes.
type denyElement int

const (
	// denyWhole: NAME=value. Element 0 of an array is the same thing: it is
	// what $NAME expands to.
	denyWhole denyElement = iota
	// denyOtherElement: NAME[n]=value with a literal n other than 0.
	denyOtherElement
	// denyUnplacedElement: a subscript that is not a literal number (an
	// arithmetic name, an expansion), which may evaluate to 0.
	denyUnplacedElement
)

// denyAssignmentWord splits an assignment word: NAME=value, NAME+=value,
// which appends to the value (and assigns when NAME is unset), and the
// element forms NAME[sub]=value and NAME[sub]+=value.
func denyAssignmentWord(tok string) (name, value string, appended bool, element denyElement, ok bool) {
	end := 0
	for end < len(tok) && isShellVarByte(tok[end]) {
		end++
	}
	name, rest := tok[:end], tok[end:]
	if !isValidVarName(name) {
		return "", "", false, denyWhole, false
	}
	if strings.HasPrefix(rest, "[") {
		closing := strings.Index(rest, "]=")
		if at := strings.Index(rest, "]+="); at >= 0 && (closing < 0 || at < closing) {
			closing = at
		}
		if closing < 0 {
			return "", "", false, denyWhole, false
		}
		sub := rest[1:closing]
		switch {
		case sub != "" && strings.Trim(sub, "0") == "":
			element = denyWhole
		case sub != "" && isAllDigits(sub):
			element = denyOtherElement
		default:
			element = denyUnplacedElement
		}
		rest = rest[closing+1:]
	}
	if value, ok = strings.CutPrefix(rest, "+="); ok {
		return name, value, true, element, true
	}
	if value, ok = strings.CutPrefix(rest, "="); ok {
		return name, value, false, element, true
	}
	return "", "", false, denyWhole, false
}

// denyGroupWords are shell grammar words that may precede a command in the
// same segment without being part of it.
var denyGroupWords = map[string]bool{
	"{": true, "!": true, "if": true, "then": true, "else": true, "elif": true,
	"do": true, "while": true, "until": true,
}

// denyPeel removes grouping punctuation and grammar words around a stage so
// `(git push)`, `{ git push; }` and `then git push` expose the command.
func denyPeel(stage []string) []string {
	out := append([]string(nil), stage...)
	for len(out) > 0 {
		first := strings.TrimLeft(out[0], "(")
		if first != out[0] {
			out[0] = first
			if first == "" {
				out = out[1:]
			}
			continue
		}
		if denyGroupWords[out[0]] {
			out = out[1:]
			continue
		}
		break
	}
	if n := len(out); n > 0 {
		out[n-1] = strings.TrimRight(out[n-1], ")")
		if out[n-1] == "" || out[n-1] == "}" {
			out = out[:n-1]
		}
	}
	return out
}

func denyStage(stage []string, dc *denyCtx, depth int) bool {
	stage = denyPeel(stage)
	if len(stage) == 0 {
		return false
	}
	dc.stageEntries++
	stageKey := hashDenyStageKey(stage)
	scan, mark := dc.firstVisit(stageKey, depth)
	if !scan {
		return false
	}
	dc.stageScans++
	defer dc.settle(stageKey, mark)
	if denyMatchesAny(stage, dc.entries) || denyPayloads(stage, dc, depth) {
		return true
	}
	// unwrapWrappersFull strips every stacked wrapper and leading assignment
	// and surfaces the command strings a wrapper hands to a shell
	// (`watch 'git push'`, `script -c`, `nix-shell --run`), which must be
	// matched as command lines of their own.
	un := unwrapWrappersFull(stage)
	for _, payload := range un.payloads {
		if denyScan(payload, dc, depth+1) {
			return true
		}
	}
	// Code carried by environment assignments, printf -v / read into a code
	// variable and arithmetic operands is a command position of its own.
	codeBodies, _ := stageCodeBodies(stage, un)
	for _, body := range codeBodies {
		if denyScan(body, dc, depth+1) {
			return true
		}
	}
	// `env -S 'git push'` runs the split string as the command, ahead of any
	// remaining operands.
	for _, split := range un.splits {
		if denyStage(append(tokenize(split), un.inner...), dc, depth+1) {
			return true
		}
	}
	inner := denyPeel(un.inner)
	if len(inner) == 0 || len(inner) == len(stage) {
		return false
	}
	return denyMatchesAny(inner, dc.entries) || denyPayloads(inner, dc, depth)
}

// denyStaticPipeFeed scans the text a static producer pipes into a shell, which
// the shell executes as commands. The producer is an echo/printf stage, or a
// pass-through stage carrying a here-string, reached by walking back from the
// shell through pass-through stages that hand their input on unchanged.
func denyStaticPipeFeed(upstream [][]string, sink []string, dc *denyCtx, depth int) bool {
	cmd, _ := unwrapWrappers(sink)
	if len(cmd) == 0 || !pipedShells[commandName(cmd[0])] && !scriptSchedulers[commandName(cmd[0])] || shellInlineScriptIndex(cmd) >= 0 {
		return false
	}
	for j := len(upstream) - 1; j >= 0; j-- {
		stage := upstream[j]
		var text string
		var ok bool
		if passThroughStage(stage) {
			// A here-string replaces the piped input of its stage.
			if text, ok = hereStringText(stage); !ok {
				continue
			}
		} else if text, ok = staticPipeText([][]string{stage}); !ok {
			return false
		}
		text = strings.TrimSpace(strings.ReplaceAll(text, "\x00", " "))
		return text != "" && denyScan(text, dc, depth+1)
	}
	return false
}

// denyArgvComposerFeed scans the commands an argv composer (xargs, parallel)
// runs once its statically known input is composed in: a static echo/printf
// producer upstream, a here-string, or parallel's `:::` argument sources.
// `echo push | xargs git` runs `git push`; `echo 'git push' | parallel` and
// `parallel {} ::: 'git push'` run it too.
func denyArgvComposerFeed(upstream [][]string, sink []string, dc *denyCtx, depth int) bool {
	text, static := staticPipeText(upstream)
	if hs, ok := hereStringText(sink); ok {
		text, static = hs, true
	}
	comps, over := argvComposeBounded(sink, text, static)
	if over {
		// An oversized composition cannot be scanned in bounded time.
		return true
	}
	shellParallel := parallelUsesShell(sink)
	for _, composed := range comps {
		if denyStage(composed, dc, depth+1) {
			return true
		}
		if shellParallel && denyScan(strings.Join(composed, " "), dc, depth+1) {
			return true
		}
	}
	return false
}

// hereStringText returns the word a stage reads as its here-string.
func hereStringText(stage []string) (string, bool) {
	for i := 0; i+1 < len(stage); i++ {
		if stage[i] == "<<<" {
			return stage[i+1], true
		}
	}
	return "", false
}

// passThroughStage reports whether a pipe stage writes the data it reads (or
// its here-string) to standard output unchanged, or a line-subset of it: cat
// and tee, and the line filters sort, uniq, tac, head and tail. A file operand
// makes the stage read that file instead of standard input, so only flags (and
// the numeric counts of head/tail) are allowed; tee's operands are output files.
// Anything that rewrites the bytes (tr, sed, awk, base64, ...) is not listed.
func passThroughStage(stage []string) bool {
	cmd, _ := unwrapWrappers(stage)
	if len(cmd) == 0 {
		return false
	}
	name := commandName(cmd[0])
	switch name {
	case "cat", "tee", "sort", "uniq", "tac", "head", "tail":
	default:
		return false
	}
	for i := 1; i < len(cmd); i++ {
		tok := cmd[i]
		switch {
		case tok == "<<<":
			i++ // the here-string word
		case strings.HasPrefix(tok, "-"):
		case name == "tee":
		case (name == "head" || name == "tail") && isAllDigits(tok):
		default:
			return false
		}
	}
	return true
}

// denyPayloads matches commands carried inside a command's arguments.
func denyPayloads(inner []string, dc *denyCtx, depth int) bool {
	name := commandName(inner[0])
	for _, payload := range commandStringPayloads(name, inner) {
		if denyScan(payload, dc, depth+1) {
			return true
		}
	}
	if denyCommandCarrier(name, inner, dc, depth) {
		return true
	}
	switch {
	case pipedShells[name]:
		if idx := shellInlineScriptIndex(inner); idx >= 0 && inner[idx] != "" {
			return denyScan(inner[idx], dc, depth+1)
		}
		// A here-string is the script the shell reads from standard input.
		for i := 1; i+1 < len(inner); i++ {
			if inner[i] == "<<<" && inner[i+1] != "" && denyScan(inner[i+1], dc, depth+1) {
				return true
			}
		}
	case name == "eval" && len(inner) > 1:
		return denyScan(strings.Join(inner[1:], " "), dc, depth+1)
	case name == "trap":
		// The action string is run by the shell when the signal or
		// condition fires, like an eval operand.
		for i := 1; i < len(inner); i++ {
			tok := inner[i]
			if tok == "--" || (strings.HasPrefix(tok, "-") && tok != "-") {
				continue
			}
			if tok != "-" && tok != "" && denyScan(tok, dc, depth+1) {
				return true
			}
			// An escaped space (`trap git\ push EXIT`) reaches this walk as
			// separate words; the shell reads one action, so the operands
			// are scanned joined, as the operands of a script-running
			// builtin are.
			if i+1 < len(inner) && denyScan(strings.Join(inner[i:], " "), dc, depth+1) {
				return true
			}
			break
		}
	case name == "alias":
		// A body runs under the alias name on later lines.
		defs, _ := aliasDefinitions(inner[1:])
		for _, d := range defs {
			for _, body := range d.bodies {
				if denyScan(body, dc, depth+1) {
					return true
				}
			}
		}
	case name == "git":
		if payload := gitSubmoduleForeachInner(inner); payload != "" {
			return denyScan(payload, dc, depth+1)
		}
	case name == "mapfile" || name == "readarray":
		for i := 1; i < len(inner); i++ {
			tok := inner[i]
			if tok == "--" || !strings.HasPrefix(tok, "-") || tok == "-" {
				break
			}
			if tok == "-C" && i+1 < len(inner) {
				if inner[i+1] != "" && denyScan(inner[i+1], dc, depth+1) {
					return true
				}
				i++
				continue
			}
			if !strings.HasPrefix(tok, "--") {
				flags := tok[1:]
				for fi := 0; fi < len(flags); fi++ {
					switch flags[fi] {
					case 'C':
						cb := flags[fi+1:]
						if cb == "" && i+1 < len(inner) {
							i++
							cb = inner[i]
						}
						if cb != "" && denyScan(cb, dc, depth+1) {
							return true
						}
						fi = len(flags)
					case 'd', 'n', 'O', 's', 'c', 'u':
						if fi+1 == len(flags) && i+1 < len(inner) {
							i++
						}
						fi = len(flags)
					}
				}
			}
		}
	case name == "find" || name == "fd" || name == "fdfind":
		for i := 1; i < len(inner); i++ {
			switch inner[i] {
			case "-exec", "-execdir", "-ok", "-okdir", "--exec", "--exec-batch", "-x", "-X":
				end := len(inner)
				for j := i + 1; j < len(inner); j++ {
					if inner[j] == ";" || inner[j] == `\;` || inner[j] == "+" {
						end = j
						break
					}
				}
				if denyStage(inner[i+1:end], dc, depth+1) {
					return true
				}
				// The payload just scanned carries every -exec nested
				// inside it, so the outer loop resumes after it; re-entering
				// each inner position would build a memo key per position
				// and make a long chain quadratic.
				i = end
			}
		}
	}
	// A wrapper operand that is itself a whole command line (`watch 'git push'`).
	if len(inner) > 0 && strings.ContainsAny(inner[0], " \t") {
		return denyScan(inner[0], dc, depth+1)
	}
	return false
}

func denyMatchesAny(cand []string, entries [][]string) bool {
	if len(cand) == 0 {
		return false
	}
	canon := canonicalDenyTokens(cand)
	for _, entry := range entries {
		if len(canon) >= len(entry) {
			match := true
			for i := range entry {
				if canon[i] != entry[i] {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
	}
	return false
}

// denyGlobalFlags are the value-taking options of each tool that may precede
// its subcommand. docker-style and kubectl-style tables are shared with the
// classifier; the rest are the few other tools whose subcommand follows
// options.
var denyGlobalFlags = map[string]map[string]bool{
	"docker":    containerGlobalFlagsWithArg,
	"podman":    containerGlobalFlagsWithArg,
	"nerdctl":   containerGlobalFlagsWithArg,
	"kubectl":   infraFlagsWithValue["kubectl"],
	"helm":      infraFlagsWithValue["helm"],
	"npm":       {"--prefix": true, "-w": true, "--workspace": true, "--registry": true, "--userconfig": true, "--globalconfig": true, "--cache": true, "--loglevel": true},
	"cargo":     {"--config": true, "-C": true, "-Z": true, "--color": true},
	"terraform": {"-chdir": true},
	"tofu":      {"-chdir": true},
}

// denyStripGlobals removes a tool's global options (and the values they
// consume) from between the program and its subcommand, so `docker -H h push`
// compares as `docker push`. A rustup toolchain selector (`cargo +nightly`)
// is dropped as well.
func denyStripGlobals(name string, toks []string) []string {
	if name == "gh" {
		return denyStripGH(toks)
	}
	withValue, known := denyGlobalFlags[name]
	if !known {
		return toks
	}
	out := []string{toks[0]}
	i := 1
	for ; i < len(toks); i++ {
		t := toks[i]
		switch {
		case name == "cargo" && strings.HasPrefix(t, "+"):
		case t == "--" || !strings.HasPrefix(t, "-") || t == "-":
			return append(out, toks[i:]...)
		case strings.Contains(t, "="):
		case withValue[t]:
			i++
		}
	}
	return out
}

// denyStripGH removes gh's repository and host options ahead of the command.
func denyStripGH(toks []string) []string {
	out := []string{toks[0]}
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if !strings.HasPrefix(t, "-") || t == "-" || t == "--" {
			return append(out, toks[i:]...)
		}
		if takesNext, _ := ghTakesValue(t); takesNext {
			i++
		}
	}
	return out
}

// canonicalDenyTokens reduces a command word sequence to the form entries are
// compared in: the program by basename, and for git the subcommand directly
// after the program with global options removed; other tools lose their global
// options the same way.
func canonicalDenyTokens(toks []string) []string {
	if len(toks) == 0 {
		return nil
	}
	out := append([]string(nil), toks...)
	out[0] = commandName(out[0])
	if out[0] == "git" {
		if sub, args := gitSubcommandAndArgs(out); sub != "" {
			out = append([]string{"git", sub}, args...)
		}
		return out
	}
	return denyStripGlobals(out[0], out)
}

// stageHasParameterBrace reports whether a word of the stage holds a ${…}
// expansion.
func stageHasParameterBrace(stage []string) bool {
	for _, tok := range stage {
		if strings.Contains(tok, "${") {
			return true
		}
	}
	return false
}
