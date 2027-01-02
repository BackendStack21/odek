package redact

import (
	"strings"
	"testing"
)

func TestRedactSecrets_FineGrainedGitHubPAT_CompactJWT_ThreeSegSlack(t *testing.T) {
	ghPat := "github_pat_11ABCDEF0123456789abcd_XYZ9876543210abcdefGHIJKLMNOPQRSTUVWXYZ0123456789abcdef"
	got := RedactSecrets("token=" + ghPat)
	if strings.Contains(got, "XYZ9876543210") {
		t.Fatalf("fine-grained github_pat secret body leaked: %q", got)
	}

	slack3 := "xoxp-123456789012-123456789012-123456789012-abcdefghijklmnopqrstuvwxyz123456"
	got = RedactSecrets("slack=" + slack3)
	if strings.Contains(got, "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("3-segment xoxp Slack token leaked: %q", got)
	}

	compactJWT := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	got = RedactSecrets("jwt=" + compactJWT)
	if strings.Contains(got, "SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c") {
		t.Fatalf("compact JWT leaked: %q", got)
	}
}
