package extended

import (
	"context"
	"strings"
	"testing"
)

func TestIsTaintedSourceClass_FailClosedAllowlist(t *testing.T) {
	if IsTaintedSourceClass(SourceUserSaid) {
		t.Fatal("SourceUserSaid should be trusted")
	}
	if IsTaintedSourceClass(SourceUserApproved) {
		t.Fatal("SourceUserApproved should be trusted")
	}
	for _, unknown := range []string{"", "external", "Web", "telegram_forward", SourceWeb, SourceAgentGenerated} {
		if !IsTaintedSourceClass(unknown) {
			t.Fatalf("IsTaintedSourceClass(%q) = false, want true (fail-closed)", unknown)
		}
	}
}

func TestQuarantineBurst_DoesNotWedgeStoreWhenLiveAtomsArePinned(t *testing.T) {
	dir := t.TempDir()
	enabled := true
	cfg := DefaultConfig()
	cfg.Enabled = &enabled
	em := New(dir, nil, cfg)
	em.testCapBytes = 16 * 1024 // tight cap to trigger eviction pressure

	ctx := context.Background()
	trusted := MemoryAtom{
		ID:          "trusted-1",
		Type:        TypeFact,
		Text:        "User prefers Go for backend services",
		SourceClass: SourceUserSaid,
		Confidence:  1.0,
		Pin:         true,
	}
	if err := em.addAtoms(ctx, []MemoryAtom{trusted}, true); err != nil {
		t.Fatalf("add trusted atom: %v", err)
	}

	// Flood quarantine with tainted atoms far exceeding the store cap.
	var tainted []MemoryAtom
	for i := 0; i < 40; i++ {
		tainted = append(tainted, MemoryAtom{
			ID:          "tainted-" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Type:        TypeFact,
			Text:        strings.Repeat("untrusted web payload ", 30),
			SourceClass: SourceWeb,
			Confidence:  1.0,
		})
	}
	_ = em.addAtoms(ctx, tainted, true)

	// Store must NOT be wedged: adding a new trusted user atom must succeed by
	// evicting oldest quarantine entries.
	followUp := MemoryAtom{
		ID:          "trusted-2",
		Type:        TypeFact,
		Text:        "User deploys on Linux",
		SourceClass: SourceUserSaid,
		Confidence:  1.0,
	}
	if err := em.addAtoms(ctx, []MemoryAtom{followUp}, true); err != nil {
		t.Fatalf("trusted user atom blocked after quarantine burst (store wedged): %v", err)
	}

	atoms, err := em.store.List()
	if err != nil {
		t.Fatal(err)
	}
	found1, found2 := false, false
	for _, a := range atoms {
		if a.ID == "trusted-1" {
			found1 = true
		}
		if a.ID == "trusted-2" {
			found2 = true
		}
	}
	if !found1 || !found2 {
		t.Fatalf("expected pinned trusted-1 and new trusted-2 in live store, got found1=%v found2=%v", found1, found2)
	}
}

func TestSearchAtoms_RespectsDisabledConfig(t *testing.T) {
	disabled := false
	cfg := DefaultConfig()
	cfg.Enabled = &disabled
	em := New(t.TempDir(), nil, cfg)
	atoms, err := em.SearchAtoms(context.Background(), "anything")
	if err != nil || len(atoms) != 0 {
		t.Fatalf("SearchAtoms on disabled ExtendedMemory = (%v, %v), want (nil, nil)", atoms, err)
	}
}
