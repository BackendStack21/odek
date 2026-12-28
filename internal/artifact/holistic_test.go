package artifact

import "testing"

func TestParseEnvelopeBOMWithWhitespace(t *testing.T) {
	raw := "\uFEFF\n  {\"schema\":\"odek.tool-result/v1\",\"text\":\"ok\",\"artifacts\":[]}"
	env, err := ParseEnvelope(raw)
	if err != nil {
		t.Fatalf("ParseEnvelope returned error: %v", err)
	}
	if env == nil {
		t.Fatal("ParseEnvelope returned nil for BOM + whitespace prefixed envelope")
	}
	if env.Text != "ok" {
		t.Fatalf("env.Text = %q, want %q", env.Text, "ok")
	}

	// Multiple leading BOMs (with interspersed whitespace) must also be stripped.
	multi := "\uFEFF \uFEFF{\"schema\":\"odek.tool-result/v1\",\"text\":\"multi\",\"artifacts\":[]}"
	env2, err := ParseEnvelope(multi)
	if err != nil || env2 == nil || env2.Text != "multi" {
		t.Fatalf("ParseEnvelope(multi-BOM) = (%+v, %v), want text=\"multi\"", env2, err)
	}
}
