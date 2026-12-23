package bgproc

import (
	"testing"
)

func TestAudit202612_OutputRingWriteHonorsIOWriterContract(t *testing.T) {
	r := &outputRing{limit: 1024}
	// Normal oversized write (> limit) must return full len(p), nil.
	payload := make([]byte, 4096)
	n, err := r.Write(payload)
	if err != nil {
		t.Fatalf("Write error: %v", err)
	}
	if n != len(payload) {
		t.Fatalf("Write returned n=%d, want %d", n, len(payload))
	}
	if r.size() != int64(len(payload)) {
		t.Fatalf("size() = %d, want %d", r.size(), len(payload))
	}
}
