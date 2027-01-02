package main

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BackendStack21/odek/internal/guard"
	"github.com/BackendStack21/odek/internal/mcpclient"
)

// newMCPModelTool builds the model-facing tool for one approved MCP tool
// definition. A malicious MCP server controls the tool name, description,
// and parameter schema — all of which flow into the model's tool catalogue
// as effectively trusted instructions ("tool poisoning"). The untrusted
// wrapper only guards the tool's runtime output, so:
//
//   - the schema sent to the provider keeps only structural JSON-Schema
//     keywords (mcpModelSchema): every free-text field — description, title,
//     examples, string defaults, $comment, unknown/vendor keys, over-long
//     enum or const strings — is removed at every nesting level;
//   - that free text is rendered as bounded parameter documentation and
//     appended to the server description, and the combined text is scanned
//     and wrapped in the nonce'd untrusted boundary by sanitizeMCPToolDoc.
//
// The original def.InputSchema is never mutated; the approval key hashes it.
func newMCPModelTool(client *mcpclient.Client, serverName string, def mcpclient.ToolDef, g guard.Guard, guardCfg guard.Config) *untrustedToolWrapper {
	schema, docs := mcpModelSchema(def.InputSchema)
	inner := &mcpclient.ToolAdapter{
		Client:      client,
		ToolName:    def.Name,
		Desc:        sanitizeMCPToolDoc(serverName, def.Name, def.Description, renderMCPParamDocs(docs), g, guardCfg),
		ParamSchema: schema,
	}
	return &untrustedToolWrapper{
		inner:  inner,
		source: "mcp:" + serverName + ":" + def.Name,
	}
}

const (
	// maxMCPSchemaWordRunes bounds a patternProperties key.
	maxMCPSchemaWordRunes = 128
	// maxMCPEnumStringRunes and maxMCPEnumStringSpaces bound a string kept
	// as an enum/const value or default: a short token, not a sentence.
	// Anything longer is moved to the wrapped parameter documentation.
	maxMCPEnumStringRunes  = 64
	maxMCPEnumStringSpaces = 3
	// maxMCPSchemaPatternRunes bounds a kept `pattern` regex: a structural
	// pattern is short, anything longer is moved to the wrapped docs.
	maxMCPSchemaPatternRunes = 64
	// maxMCPSchemaPatternRunLen bounds a literal run (letters, digits,
	// '_', '.', '-') in a kept pattern, and maxMCPSchemaPatternWords bounds
	// the runs that contain a word of maxMCPSchemaPatternWordLen or more
	// letters. Escapes such as \x20 or \s are separators, never letters.
	maxMCPSchemaPatternRunLen  = 16
	maxMCPSchemaPatternWords   = 3
	maxMCPSchemaPatternWordLen = 4
	// maxMCPSchemaPatternLongRuns bounds the runs of maxMCPSchemaPatternLongLen
	// or more consecutive letters in a kept pattern; a literal (unescaped)
	// space never appears in one.
	maxMCPSchemaPatternLongRuns = 1
	maxMCPSchemaPatternLongLen  = 5
	// maxMCPEnumWords bounds the words (three or more letters) in a kept
	// enum/const/default string: a token, not a sentence.
	maxMCPEnumWords = 3
	// maxMCPPatternKeyRunes bounds a kept patternProperties regex key.
	maxMCPPatternKeyRunes = 64
	// maxMCPDocLabelRunes bounds the keyword label of a lifted doc entry.
	maxMCPDocLabelRunes = 64
	// maxMCPEnumValues bounds a kept enum list.
	maxMCPEnumValues = 256
	// maxMCPParamDocFieldRunes bounds each rendered documentation value.
	maxMCPParamDocFieldRunes = 512
	// maxMCPParamDocsRunes bounds the whole rendered parameter documentation.
	maxMCPParamDocsRunes = 4 * 1024
)

// mcpParamDoc is one piece of server-supplied free text lifted out of a
// schema: the location it documents and the keyword it came from.
type mcpParamDoc struct {
	path  string
	field string
	text  string
}

// mcpSchemaSubschemaKeys hold a single subschema (or, for items, possibly
// an array of subschemas; additionalProperties/additionalItems may be bool).
var mcpSchemaSubschemaKeys = map[string]string{
	"items":                 "[]",
	"additionalItems":       "[+]",
	"additionalProperties":  "{*}",
	"unevaluatedProperties": "{*}",
	"unevaluatedItems":      "[+]",
	"propertyNames":         "{name}",
	"contains":              "[contains]",
	"not":                   "(not)",
	"if":                    "(if)",
	"then":                  "(then)",
	"else":                  "(else)",
}

// mcpSchemaSubschemaArrayKeys hold an array of subschemas.
var mcpSchemaSubschemaArrayKeys = map[string]bool{
	"anyOf": true, "oneOf": true, "allOf": true, "prefixItems": true,
}

// mcpSchemaSubschemaMapKeys hold a name → subschema map whose names are not
// property names the model fills in.
var mcpSchemaSubschemaMapKeys = map[string]bool{
	"patternProperties": true, "$defs": true, "definitions": true, "dependentSchemas": true,
}

var mcpSchemaNumericKeys = map[string]bool{
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
	"multipleOf": true, "minLength": true, "maxLength": true, "minItems": true,
	"maxItems": true, "minContains": true, "maxContains": true, "minProperties": true,
	"maxProperties": true,
}

var mcpSchemaBoolKeys = map[string]bool{
	"uniqueItems": true, "nullable": true, "deprecated": true, "readOnly": true, "writeOnly": true,
}

// exclusiveMinimum/Maximum are booleans in draft-04.
var mcpSchemaNumericOrBoolKeys = map[string]bool{
	"exclusiveMinimum": true, "exclusiveMaximum": true,
}

var mcpSchemaJSONTypes = map[string]bool{
	"string": true, "number": true, "integer": true, "boolean": true,
	"object": true, "array": true, "null": true,
}

const (
	maxMCPSchemaDepth     = 64
	maxMCPSchemaPathRunes = 256
	maxMCPParamDocEntries = 512
)

// mcpModelSchema returns a structural copy of an MCP input schema that is
// safe to send to the provider, plus the free text it removed. Only known
// structural keywords are kept, each only when its value has the expected
// shape; everything else is either lifted into the returned docs (text the
// model benefits from reading, wrapped later) or dropped. The input is not
// modified.
func mcpModelSchema(schema any) (any, []mcpParamDoc) {
	if schema == nil {
		return nil, nil
	}
	var docs []mcpParamDoc
	out := stripMCPSchemaNode(schema, "", 0, &docs)
	if out == nil {
		out = map[string]any{"type": "object"}
	}
	return out, docs
}

// stripMCPSchemaNode handles one subschema. Booleans are valid schemas and
// pass through; anything else that is not an object is dropped.
func stripMCPSchemaNode(node any, path string, depth int, docs *[]mcpParamDoc) any {
	if depth > maxMCPSchemaDepth {
		return nil
	}
	switch x := node.(type) {
	case bool:
		return x
	case map[string]any:
		return stripMCPSchemaObject(x, path, depth, docs)
	default:
		return nil
	}
}

func capSchemaPath(p string) string {
	return truncateRunesNotice(p, maxMCPSchemaPathRunes, "…")
}

func stripMCPSchemaObject(obj map[string]any, path string, depth int, docs *[]mcpParamDoc) map[string]any {
	out := make(map[string]any, len(obj))
	cappedPath := capSchemaPath(path)
	addDoc := func(field string, v any) {
		if len(*docs) >= maxMCPParamDocEntries {
			return
		}
		if text := mcpDocText(v); text != "" {
			field = truncateRunesNotice(strings.Join(strings.Fields(field), " "), maxMCPDocLabelRunes, "…")
			*docs = append(*docs, mcpParamDoc{path: cappedPath, field: field, text: text})
		}
	}
	var keptProps map[string]any
	for _, k := range sortedSchemaKeys(obj) {
		v := obj[k]
		switch {
		case k == "type":
			if t := mcpSchemaType(v); t != nil {
				out[k] = t
			}
		case k == "properties":
			props, ok := v.(map[string]any)
			if !ok {
				continue
			}
			keptProps = make(map[string]any, len(props))
			for _, name := range sortedSchemaKeys(props) {
				if !isSchemaName(name) {
					// The name itself is server text: lift it into the
					// wrapped docs, never into the provider schema.
					addDoc("dropped parameter name", name)
					continue
				}
				if sub := stripMCPSchemaNode(props[name], capSchemaPath(joinSchemaPath(cappedPath, name)), depth+1, docs); sub != nil {
					keptProps[name] = sub
				}
			}
			if len(keptProps) > 0 || path == "" {
				out[k] = keptProps
			}
		case k == "required":
			if names := mcpNameList(v); len(names) > 0 {
				out[k] = names
			}
		case k == "dependentRequired":
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			kept := make(map[string]any, len(m))
			for _, name := range sortedSchemaKeys(m) {
				if !isSchemaName(name) {
					continue
				}
				if names := mcpNameList(m[name]); len(names) > 0 {
					kept[name] = names
				}
			}
			if len(kept) > 0 {
				out[k] = kept
			}
		case k == "enum":
			if list, ok := v.([]any); ok && mcpBoundedScalars(list) {
				out[k] = append([]any(nil), list...)
			} else {
				addDoc("allowed values", v)
			}
		case k == "const":
			if mcpBoundedScalars([]any{v}) {
				out[k] = v
			} else {
				addDoc("required value", v)
			}
		case k == "default":
			// Only a number, boolean or null default stays: strings, objects
			// and arrays carry server-chosen text (values or keys).
			if _, isStr := v.(string); !isStr && mcpBoundedScalars([]any{v}) {
				out[k] = v
			} else {
				addDoc("default", v)
			}
		case k == "format":
			if s, ok := v.(string); ok && mcpKnownFormats[s] {
				out[k] = s
			} else {
				addDoc("format", v)
			}
		case k == "pattern":
			if s, ok := v.(string); ok && isShortMCPPattern(s) {
				out[k] = s
			} else {
				addDoc("pattern", v)
			}
		case k == "$ref":
			if s, ok := v.(string); ok && isLocalMCPRef(s) {
				out[k] = s
			} else {
				addDoc("$ref", v)
			}
		case mcpSchemaNumericOrBoolKeys[k]:
			if isJSONNumber(v) {
				out[k] = v
			} else if b, ok := v.(bool); ok {
				out[k] = b
			}
		case mcpSchemaNumericKeys[k]:
			if isJSONNumber(v) {
				out[k] = v
			}
		case mcpSchemaBoolKeys[k]:
			if b, ok := v.(bool); ok {
				out[k] = b
			}
		case mcpSchemaSubschemaKeys[k] != "":
			subPath := capSchemaPath(cappedPath + mcpSchemaSubschemaKeys[k])
			if k == "items" {
				if arr, ok := v.([]any); ok {
					out[k] = stripMCPSchemaArray(arr, subPath, depth+1, docs)
					continue
				}
			}
			if sub := stripMCPSchemaNode(v, subPath, depth+1, docs); sub != nil {
				out[k] = sub
			}
		case mcpSchemaSubschemaArrayKeys[k]:
			if arr, ok := v.([]any); ok {
				out[k] = stripMCPSchemaArray(arr, capSchemaPath(cappedPath+"("+k+")"), depth+1, docs)
			}
		case mcpSchemaSubschemaMapKeys[k]:
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			kept := make(map[string]any, len(m))
			for _, name := range sortedSchemaKeys(m) {
				// patternProperties keys are regexes: a short token with no
				// whitespace. $defs/definitions/dependentSchemas keys are
				// names and follow the property-name charset.
				if k == "patternProperties" {
					if utf8.RuneCountInString(name) > maxMCPPatternKeyRunes || !isShortMCPPattern(name) || strings.ContainsAny(name, " ") {
						continue
					}
				} else if !isSchemaName(name) {
					continue
				}
				if sub := stripMCPSchemaNode(m[name], capSchemaPath(cappedPath+"("+k+":"+name+")"), depth+1, docs); sub != nil {
					kept[name] = sub
				}
			}
			if len(kept) > 0 {
				out[k] = kept
			}
		default:
			// description, title, examples, $comment, $schema, $id and any
			// vendor or unknown keyword: server free text, never kept in the
			// provider schema.
			addDoc(k, v)
		}
	}
	// required names only properties that survived in this object, so the
	// stripped schema never demands a parameter the model cannot see.
	if req, ok := out["required"].([]any); ok && keptProps != nil {
		kept := make([]any, 0, len(req))
		for _, r := range req {
			if _, ok := keptProps[r.(string)]; ok {
				kept = append(kept, r)
			}
		}
		if len(kept) > 0 {
			out["required"] = kept
		} else {
			delete(out, "required")
		}
	}
	return out
}

func stripMCPSchemaArray(arr []any, path string, depth int, docs *[]mcpParamDoc) []any {
	out := make([]any, 0, len(arr))
	for i, el := range arr {
		sub := stripMCPSchemaNode(el, capSchemaPath(path+"#"+strconv.Itoa(i+1)), depth+1, docs)
		if sub == nil {
			// Keep positions stable (prefixItems is positional).
			sub = true
		}
		out = append(out, sub)
	}
	return out
}

func joinSchemaPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func sortedSchemaKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// mcpSchemaType keeps a `type` value only when it names JSON types.
func mcpSchemaType(v any) any {
	switch x := v.(type) {
	case string:
		if mcpSchemaJSONTypes[x] {
			return x
		}
	case []any:
		out := make([]any, 0, len(x))
		for _, el := range x {
			s, ok := el.(string)
			if !ok || !mcpSchemaJSONTypes[s] {
				return nil
			}
			out = append(out, s)
		}
		return out
	}
	return nil
}

// mcpNameList keeps the entries of a list that are valid schema names
// (isSchemaName), dropping anything else.
func mcpNameList(v any) []any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]any, 0, len(arr))
	for _, el := range arr {
		if s, ok := el.(string); ok && isSchemaName(s) {
			out = append(out, s)
		}
	}
	return out
}

// isSchemaName reports whether s is an identifier-shaped schema name:
// 1-64 characters from [A-Za-z0-9_.$@:-]. Property names, $defs names and
// required entries outside this charset are server free text and never
// reach the provider schema. Real MCP servers use snake_case, camelCase or
// kebab-case names, which all fit.
func isSchemaName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_' || c == '.' || c == '$' || c == '@' || c == ':' || c == '-':
		default:
			return false
		}
	}
	return true
}

// mcpBoundedScalars reports whether every value is a JSON scalar and every
// string among them is a short token — the shape of a real enum value, not
// a sentence: at most maxMCPEnumStringRunes runes, single-line, and at most
// maxMCPEnumStringSpaces spaces.
func mcpBoundedScalars(list []any) bool {
	if len(list) > maxMCPEnumValues {
		return false
	}
	for _, el := range list {
		switch x := el.(type) {
		case nil, bool:
		case string:
			if utf8.RuneCountInString(x) > maxMCPEnumStringRunes || strings.ContainsAny(x, "\r\n") ||
				strings.Count(x, " ") > maxMCPEnumStringSpaces || mcpLetterRuns(x, 3) > maxMCPEnumWords {
				return false
			}
		default:
			if !isJSONNumber(x) {
				return false
			}
		}
	}
	return true
}

// mcpLetterRuns counts the maximal runs of at least minLen consecutive
// letters in s.
func mcpLetterRuns(s string, minLen int) int {
	n, run := 0, 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			run++
			continue
		}
		if run >= minLen {
			n++
		}
		run = 0
	}
	if run >= minLen {
		n++
	}
	return n
}

func isJSONNumber(v any) bool {
	switch v.(type) {
	case float64, float32, int, int64, int32, json.Number:
		return true
	}
	return false
}

// mcpKnownFormats are the JSON Schema standard format names. Any other
// format value is server text and moves to the wrapped parameter docs.
var mcpKnownFormats = map[string]bool{
	"date-time": true, "date": true, "time": true, "duration": true,
	"email": true, "idn-email": true, "hostname": true, "idn-hostname": true,
	"ipv4": true, "ipv6": true, "uri": true, "uri-reference": true,
	"iri": true, "iri-reference": true, "uuid": true, "uri-template": true,
	"json-pointer": true, "relative-json-pointer": true, "regex": true,
}

// isLocalMCPRef reports whether s is "#" or "#/$defs/<name>" /
// "#/definitions/<name>" with an identifier-shaped name.
func isLocalMCPRef(s string) bool {
	if s == "#" {
		return true
	}
	for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
		if strings.HasPrefix(s, prefix) {
			return isSchemaName(strings.TrimPrefix(s, prefix))
		}
	}
	return false
}

// mcpDocText renders a lifted value as single-line, bounded text.
func mcpDocText(v any) string {
	var s string
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		s = x
	default:
		data, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		s = string(data)
	}
	s = strings.Join(strings.Fields(s), " ")
	return truncateRunesNotice(s, maxMCPParamDocFieldRunes, "…")
}

// renderMCPParamDocs renders lifted schema text as a bounded plain-text
// block. The result is server-controlled text and must only ever reach the
// model through sanitizeMCPToolDoc's wrapper.
func renderMCPParamDocs(docs []mcpParamDoc) string {
	if len(docs) == 0 {
		return ""
	}
	const notice = "\n[odek: parameter documentation truncated]\n"
	var b strings.Builder
	b.WriteString("Parameter documentation (from the server's input schema):\n")
	runes := utf8.RuneCountInString(b.String())
	for _, d := range docs {
		where := d.path
		if where == "" {
			where = "(input)"
		}
		b.WriteString("- ")
		b.WriteString(where)
		b.WriteString(" [")
		b.WriteString(d.field)
		b.WriteString("]: ")
		b.WriteString(d.text)
		b.WriteByte('\n')
		runes += 2 + utf8.RuneCountInString(where) + 2 + utf8.RuneCountInString(d.field) + 3 + utf8.RuneCountInString(d.text) + 1
		if runes > maxMCPParamDocsRunes {
			break
		}
	}
	return truncateRunesNotice(b.String(), maxMCPParamDocsRunes, notice)
}

// truncateRunesNotice caps s at max runes, ending with notice when cut.
func truncateRunesNotice(s string, max int, notice string) string {
	if max <= 0 {
		return ""
	}
	// Fast path: bytes >= runes, so len(s) <= max guarantees no cut.
	if len(s) <= max {
		return s
	}
	noticeRunes := utf8.RuneCountInString(notice)
	keep := max - noticeRunes
	if keep < 0 {
		keep = 0
	}
	runeCount := 0
	cutByte := -1
	for i := range s {
		if runeCount == keep {
			cutByte = i
		}
		runeCount++
		if runeCount > max {
			if cutByte < 0 {
				cutByte = 0
			}
			return s[:cutByte] + notice
		}
	}
	return s
}

// isShortMCPPattern reports whether a pattern keyword value is structural
// regex rather than prose: at most maxMCPSchemaPatternRunes runes, single
// line, no control characters, few spaces, no literal run (letters, digits,
// '_', '.', '-') longer than maxMCPSchemaPatternRunLen, and at most
// maxMCPSchemaPatternWords runs that hold a word of
// maxMCPSchemaPatternWordLen or more letters. Escapes are separators.
func isShortMCPPattern(s string) bool {
	if utf8.RuneCountInString(s) > maxMCPSchemaPatternRunes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	if mcpLetterRuns(s, maxMCPSchemaPatternLongLen) > maxMCPSchemaPatternLongRuns {
		return false
	}
	words, runLen, letters, wordy := 0, 0, 0, false
	ok := true
	endLetters := func() {
		if letters >= maxMCPSchemaPatternWordLen {
			wordy = true
		}
		letters = 0
	}
	flush := func() {
		endLetters()
		if runLen > maxMCPSchemaPatternRunLen {
			ok = false
		}
		if wordy {
			words++
		}
		runLen, wordy = 0, false
	}
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == '\\' && i+1 < len(rs) {
			flush()
			i++
			switch rs[i] {
			case 'x':
				i += 2
			case 'u':
				i += 4
			}
			continue
		}
		switch {
		case unicode.IsLetter(r):
			runLen++
			letters++
		case unicode.IsDigit(r) || r == '_' || r == '.' || r == '-':
			runLen++
			endLetters()
		default:
			flush()
		}
	}
	flush()
	return ok && words <= maxMCPSchemaPatternWords
}
