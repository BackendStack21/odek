package main

import (
	"strings"
	"testing"
)

// photoVisionPrompt: caption focuses the model; empty caption uses the default.
func TestPhotoVisionPrompt(t *testing.T) {
	def := photoVisionPrompt("")
	if !strings.Contains(def, "Describe this image in detail.") {
		t.Errorf("default prompt missing describe instruction: %q", def)
	}
	if strings.Contains(def, "Pay special attention") {
		t.Errorf("default prompt should not mention caption focus: %q", def)
	}
	if strings.Contains(def, "<untrusted_content_") {
		t.Errorf("default prompt should not contain an untrusted wrapper: %q", def)
	}

	withCap := photoVisionPrompt("what breed is this dog?")
	if !strings.Contains(withCap, "Pay special attention to anything relevant to the user-provided caption below") {
		t.Errorf("captioned prompt missing focus clause: %q", withCap)
	}
	if !strings.Contains(withCap, "what breed is this dog?") {
		t.Errorf("captioned prompt missing the caption text: %q", withCap)
	}
	if !strings.Contains(withCap, "<untrusted_content_") {
		t.Errorf("captioned prompt should wrap the caption as untrusted: %q", withCap)
	}
}

// photoFallbackMessage: includes the path always, and the caption when present.
func TestPhotoFallbackMessage(t *testing.T) {
	path := "/home/odek/.odek/media/photo_abc123.jpg"

	noCap := photoFallbackMessage(path, "", true)
	if !strings.Contains(noCap, path) {
		t.Errorf("fallback dropped the path: %q", noCap)
	}
	if strings.Contains(noCap, "message from the user") {
		t.Errorf("no-caption fallback should not reference a user message: %q", noCap)
	}

	withCap := photoFallbackMessage(path, "what is this?", true)
	if !strings.Contains(withCap, path) {
		t.Errorf("captioned fallback dropped the path: %q", withCap)
	}
	if !strings.Contains(withCap, "what is this?") {
		t.Errorf("captioned fallback dropped the caption: %q", withCap)
	}
}
