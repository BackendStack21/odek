package skills

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSkillTruncationPreservesValidUTF8(t *testing.T) {
	// Prefix with a 1-byte ASCII char so MaxSkillBodySize (1 MiB, even) lands
	// mid-rune inside a 2-byte "é", and also test 3-byte "中" (1 MiB % 3 == 1).
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "odd-aligned-2byte", body: "a" + strings.Repeat("é", MaxSkillBodySize)},
		{name: "3byte-cjk", body: strings.Repeat("中", MaxSkillBodySize/2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capped := capSkillBody(tc.body)
			if !utf8.ValidString(capped) {
				t.Fatalf("capSkillBody(%s) produced invalid UTF-8", tc.name)
			}
			const marker = "\n[skill body truncated to fit size cap]\n"
			if !strings.HasSuffix(capped, marker) {
				t.Fatalf("capSkillBody(%s) missing truncation marker", tc.name)
			}
			prefix := strings.TrimSuffix(capped, marker)
			if len(prefix) >= MaxSkillBodySize {
				t.Fatalf("capSkillBody(%s) prefix len=%d, expected < %d after UTF-8 backoff", tc.name, len(prefix), MaxSkillBodySize)
			}
		})
	}

	// Test FormatSkills at caps that cut both inside the multibyte body (>217)
	// and inside the 3-byte box-drawing runes of the closing fence (204..206).
	body := "a" + strings.Repeat("中", 200)
	for _, maxBytes := range []int{204, 205, 206, 249, 250, 251} {
		formatted := FormatSkills([]Skill{{Name: "utf8", Body: body}}, maxBytes)
		if !utf8.ValidString(formatted) {
			t.Fatalf("FormatSkills(maxBytes=%d) produced invalid UTF-8", maxBytes)
		}
		if len(formatted) > maxBytes {
			t.Fatalf("FormatSkills(maxBytes=%d) len=%d > %d", maxBytes, len(formatted), maxBytes)
		}
	}
}
