// Package artifact implements parsing, validation, and model-facing rendering
// of odek.artifact-ref/v1 references carried inside odek.tool-result/v1
// envelopes (see docs/EXTENSIONS.md).
//
// An artifact ref points at a file produced by an extension (MCP) server whose
// full output is too large or too binary for the model context. Refs are
// validated fail-closed against the server's configured artifact roots, and
// artifact content is NEVER read into the model context — the model sees only
// the compact envelope text plus per-artifact metadata lines (id, media type,
// size, short hash prefix, summary). Raw absolute paths are never rendered.
package artifact

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Schema names carried in the "schema" field of structured payloads. These
// are the canonical definitions; internal/mcpclient aliases them so the
// extension contract has a single source of truth.
const (
	// SchemaToolResult names the odek tool-result envelope: a JSON text
	// content item with a compact model-facing "text" plus out-of-band
	// artifact references.
	SchemaToolResult = "odek.tool-result/v1"

	// SchemaArtifactRef names a single artifact reference inside a
	// tool-result envelope.
	SchemaArtifactRef = "odek.artifact-ref/v1"
)

// MaxArtifactsPerEnvelope caps how many artifact refs one tool-result
// envelope may carry. Every validated ref becomes a model-facing metadata
// line appended AFTER the envelope text has passed the server's
// max_result_chars cap, so the count must itself be bounded. Combined with
// MaxFieldRunes and the full-output cap enforced by the mcpclient call
// site, the metadata block cannot smuggle unbounded server-controlled
// bytes into the model context.
const MaxArtifactsPerEnvelope = 64

// MaxFieldRunes bounds each server-controlled field (id, media_type,
// summary) that Render inlines into a metadata line. The per-server
// max_result_chars cap is enforced on the FULL rendered output by the
// mcpclient call site (see mcpclient.renderCappedEnvelope); this bound is
// the defense-in-depth floor that keeps any Render caller — and the
// metadata block alone — from surfacing megabyte-sized fields
// (audit 2026-08: a 9 MiB id rendered verbatim past the configured cap).
const MaxFieldRunes = 4096

// Ref is a single odek.artifact-ref/v1 object. Unknown fields are ignored
// per the contract's additive rule. SizeBytes is a pointer so "absent" is
// distinguishable from an explicit zero (verification is skipped when absent,
// enforced when present).
type Ref struct {
	Schema    string `json:"schema"`
	ID        string `json:"id"`
	URI       string `json:"uri"`
	MediaType string `json:"media_type"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
	Summary   string `json:"summary,omitempty"`
}

// Envelope is the odek.tool-result/v1 envelope shape. Unknown fields are
// ignored per the contract's additive rule.
type Envelope struct {
	Schema    string `json:"schema"`
	Text      string `json:"text"`
	Artifacts []Ref  `json:"artifacts,omitempty"`
}

// ParseEnvelope detects and parses an odek.tool-result/v1 envelope carried as
// the text of a tool result.
//
// A result that is not a JSON object, or whose "schema" field does not match
// SchemaToolResult exactly, is a plain text result: ParseEnvelope returns
// (nil, nil) and the caller forwards the text unchanged. A result that claims
// the envelope schema but is structurally malformed (e.g. "artifacts" is not
// an array of objects) fails closed with an error — the schema marker is a
// claim the payload must back up.
func ParseEnvelope(text string) (*Envelope, error) {
	trimmed := strings.TrimSpace(text)
	// Strip any leading UTF-8 BOMs: some tooling (including MCP servers)
	// prepends one, and a BOM would make the '{' probe miss so the raw
	// envelope JSON with file:// refs reaches the model as "plain text"
	// without artifact-root validation.
	for strings.HasPrefix(trimmed, "\uFEFF") {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "\uFEFF"))
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	var probe struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		// Not JSON at all → plain text result, delivered unchanged.
		return nil, nil
	}
	if probe.Schema != SchemaToolResult {
		return nil, nil
	}
	var env Envelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return nil, fmt.Errorf("malformed %s envelope: %w", SchemaToolResult, err)
	}
	// Cap the artifact count (audit 2026-08): each ref costs one metadata
	// line in Render AFTER the envelope text has already passed
	// max_result_chars, so an unbounded count was a context-stuffing /
	// cost-DoS channel for an approved server.
	if len(env.Artifacts) > MaxArtifactsPerEnvelope {
		return nil, fmt.Errorf("%s envelope carries %d artifacts; the cap is %d", SchemaToolResult, len(env.Artifacts), MaxArtifactsPerEnvelope)
	}
	return &env, nil
}

// renderedArtifactPrefix begins every per-artifact metadata line produced by
// Render. CountRendered uses it to recover the artifact count from a rendered
// result string without re-parsing the envelope.
const renderedArtifactPrefix = "- artifact "

// Render produces the model-facing form of a validated envelope: the compact
// text plus one metadata line per artifact (id, media type, size, short hash
// prefix, summary). It NEVER includes the resolved filesystem path or any
// artifact content. Server-controlled strings are flattened to a single line
// each so one artifact cannot forge additional metadata lines, bounded to
// MaxFieldRunes so one huge field cannot dominate the context, and any
// envelope-text line that would itself look like a metadata line is
// indented so text cannot forge artifact entries (CountRendered counts
// exactly the real metadata lines).
func Render(env *Envelope) string {
	var b strings.Builder
	b.WriteString(sanitizeText(env.Text))
	for i := range env.Artifacts {
		a := &env.Artifacts[i]
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "%s%q (%s", renderedArtifactPrefix, boundOneLine(a.ID), boundOneLine(a.MediaType))
		if a.SizeBytes != nil {
			fmt.Fprintf(&b, ", %d bytes", *a.SizeBytes)
		}
		if a.SHA256 != "" {
			fmt.Fprintf(&b, ", sha256 %s", shortHash(a.SHA256))
		}
		b.WriteString(")")
		if a.Summary != "" {
			b.WriteString(": ")
			b.WriteString(boundOneLine(a.Summary))
		}
	}
	return b.String()
}

// boundField truncates a server-controlled field to MaxFieldRunes runes,
// keeping a usable prefix (audit 2026-08: a 9 MiB id rendered verbatim).
func boundField(s string) string {
	t, cut := truncateRunes(s, MaxFieldRunes)
	if !cut {
		return s
	}
	return t + "…"
}

// boundOneLine is boundField(oneLine(s)) without mapping the discarded tail:
// oneLine is rune-for-rune, so bounding first yields the same result while
// touching at most MaxFieldRunes runes of a hostile multi-megabyte field.
func boundOneLine(s string) string {
	t, cut := truncateRunes(s, MaxFieldRunes)
	t = oneLine(t)
	if cut {
		return t + "…"
	}
	return t
}

// TruncateRunes returns s cut to at most n runes without splitting a
// multi-byte character. It walks to the byte offset instead of converting
// the whole string, so a huge input costs no allocation. Invalid UTF-8 bytes
// count as one rune each and, like a []rune round trip, are rewritten as
// U+FFFD in the truncated prefix; an input that already fits is returned
// unchanged. A non-positive n yields "".
func TruncateRunes(s string, n int) string {
	t, _ := truncateRunes(s, n)
	return t
}

func truncateRunes(s string, n int) (string, bool) {
	if n <= 0 {
		return "", s != ""
	}
	count := 0
	for i := range s {
		if count == n {
			prefix := s[:i]
			if !utf8.ValidString(prefix) {
				prefix = string([]rune(prefix))
			}
			return prefix, true
		}
		count++
	}
	return s, false
}

// sanitizeText indents any envelope-text line that would otherwise be
// indistinguishable from a per-artifact metadata line. Without this, a
// text line beginning with "- artifact " forges an extra metadata entry in
// the rendered output and inflates the loop-side artifact_count
// (CountRendered). Line content is preserved — only the one-space indent
// is added.
// SanitizeText neutralizes lines of server-supplied text that would otherwise
// read as rendered artifact metadata entries.
func SanitizeText(text string) string { return sanitizeText(text) }

func sanitizeText(text string) string {
	if !strings.HasPrefix(text, renderedArtifactPrefix) && !strings.Contains(text, "\n"+renderedArtifactPrefix) {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, renderedArtifactPrefix) {
			lines[i] = " " + line
		}
	}
	return strings.Join(lines, "\n")
}

// CountRendered returns the number of artifact metadata lines in a string
// produced by Render — 0 for plain-text results. Used by the runtime event
// stream to report artifact_count without re-parsing the envelope.
func CountRendered(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(line, renderedArtifactPrefix) {
			n++
		}
	}
	return n
}

// oneLine flattens a server-controlled field onto a single plain line: C0/C1
// controls (CR/LF and tab included), bidi controls (U+061C, U+200E/F,
// U+202A-E, U+2066-9), the Unicode line/paragraph separators and the BOM
// become spaces, so they can neither start a forged metadata line nor reorder
// text on a terminal or UI. Joiners (ZWJ, ZWNJ) and the soft hyphen are kept:
// Persian and Indic shaping and emoji sequences depend on them.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r),
			r == '\u061C', r == '\u200E', r == '\u200F',
			r >= '\u202A' && r <= '\u202E',
			r >= '\u2066' && r <= '\u2069',
			r == '\u2028', r == '\u2029', r == '\uFEFF':
			return ' '
		}
		return r
	}, s)
}

// shortHash returns the first 12 hex characters of a digest, enough to
// identify the artifact without dumping the full hash into the context.
func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12] + "…"
	}
	return h
}
