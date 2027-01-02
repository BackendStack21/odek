package guard

import (
	"strings"
	"testing"
)

func TestSidecarWindows_InvalidUTF8DoesNotExplode(t *testing.T) {
	// 128 KiB of invalid UTF-8 continuation bytes (0x80) at limit=4096 must
	// produce a bounded number of windows rather than ~128k 1-byte windows.
	invalid := strings.Repeat("\x80", 128*1024)
	windows := sidecarWindows(invalid, 4096)
	bound := sidecarWindowBound(len(invalid), 4096)
	if len(windows) > bound {
		t.Fatalf("sidecarWindows produced %d windows for invalid UTF-8, exceeds bound %d", len(windows), bound)
	}
	for i, w := range windows {
		if len(w) == 0 || len(w) > 4096 {
			t.Fatalf("window %d invalid length %d", i, len(w))
		}
	}
}
