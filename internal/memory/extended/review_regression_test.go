package extended

import (
	"context"
	"testing"

	"github.com/BackendStack21/odek/internal/guard"
)

type fakeDenyGuard struct{ substring string }

func (f fakeDenyGuard) Detect(_ context.Context, text string) (guard.Result, error) {
	if len(f.substring) > 0 && containsSub(text, f.substring) {
		return guard.Result{Injected: true, Label: "INJECTION", Score: 0.99}, nil
	}
	return guard.Result{Injected: false, Label: "BENIGN", Score: 0.01}, nil
}
func (f fakeDenyGuard) DetectBatch(ctx context.Context, texts []string) ([]guard.Result, error) {
	out := make([]guard.Result, len(texts))
	for i, s := range texts {
		r, err := f.Detect(ctx, s)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}
func (f fakeDenyGuard) DetectLong(ctx context.Context, text string) (guard.Result, error) {
	return f.Detect(ctx, text)
}
func (fakeDenyGuard) Close() error { return nil }

func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestUserModelSetGuardRescansLoadedStyle(t *testing.T) {
	dir := t.TempDir()
	store := NewUserStateStore(dir)
	initial := UserState{
		Style: StyleState{
			Verbosity: "secret-semantic-payload",
			Tone:      "direct",
		},
	}
	if err := store.Save(initial); err != nil {
		t.Fatal(err)
	}
	um := NewUserModelWithStore(dir, nil, Config{})
	if err := um.Load(); err != nil {
		t.Fatal(err)
	}
	// Before guard is installed, local regexes do not catch the semantic payload.
	if um.State().Style.Verbosity != "secret-semantic-payload" {
		t.Fatalf("expected initial loaded verbosity, got %q", um.State().Style.Verbosity)
	}
	// Installing a sidecar guard must rescan already-loaded state.
	um.SetGuard(fakeDenyGuard{substring: "secret-semantic-payload"}, guard.Config{
		Provider: guard.ProviderPiguard,
	})
	if um.State().Style.Verbosity != "" {
		t.Fatalf("SetGuard did not drop sidecar-rejected style field: %q", um.State().Style.Verbosity)
	}
	if um.State().Style.Tone != "direct" {
		t.Fatalf("benign style field was dropped: %q", um.State().Style.Tone)
	}
}

type fakeConsolidateLLM struct{ resp string }

func (f fakeConsolidateLLM) SimpleCall(_ context.Context, _, _ string) (string, error) {
	return f.resp, nil
}

func TestMergeGroupPreservesPinAfterTaintedMember(t *testing.T) {
	dir := t.TempDir()
	enabled := true
	em := New(dir, fakeConsolidateLLM{resp: "merged statement"}, Config{Enabled: &enabled})
	defer em.Close()

	group := []MemoryAtom{
		{ID: "a1", Text: "tainted first", Type: TypeFact, Confidence: 0.7, SourceClass: SourceToolOutput, Pin: false},
		{ID: "a2", Text: "pinned second", Type: TypeFact, Confidence: 0.9, SourceClass: SourceUserSaid, Pin: true},
	}
	for _, a := range group {
		if err := em.store.Add(a, em.cfg.AtomMaxChars); err != nil {
			t.Fatalf("store.Add(%s): %v", a.ID, err)
		}
	}
	if ok := em.mergeGroup(context.Background(), group); !ok {
		t.Fatal("mergeGroup returned false, want true")
	}
	// Because one input was tainted, addAtoms routes the merged atom to
	// quarantine rather than laundering it into the live store.
	if live, err := em.store.List(); err != nil || len(live) != 0 {
		t.Fatalf("expected 0 live atoms after tainted merge, got %d (err=%v)", len(live), err)
	}
	q, err := em.quarantine.List()
	if err != nil {
		t.Fatalf("quarantine.List: %v", err)
	}
	if len(q) != 1 {
		t.Fatalf("expected 1 quarantined merged atom, got %d", len(q))
	}
	merged := q[0]
	if !merged.Pin {
		t.Fatal("mergeGroup dropped Pin: true when tainted member appeared first")
	}
	if !IsTaintedSourceClass(merged.SourceClass) {
		t.Fatalf("mergeGroup failed to preserve tainted SourceClass, got %q", merged.SourceClass)
	}
}

func TestUserModelSetGuardConcurrentWithApplyDiffAndSummary(t *testing.T) {
	dir := t.TempDir()
	um := NewUserModelWithStore(dir, nil, Config{})
	if err := um.Load(); err != nil {
		t.Fatal(err)
	}
	g := fakeDenyGuard{substring: "forbidden-payload"}
	cfg := guard.Config{Provider: guard.ProviderPiguard}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 15 {
			um.SetGuard(g, cfg)
		}
	}()

	for i := range 15 {
		um.SetAtomChecker(func(string) bool { return true })
		_ = um.Load()
		_ = um.applyDiff(context.Background(), userStateDiff{
			Style: &StyleState{Tone: "direct"},
			Pending: []PendingReview{{
				Field: "style.verbosity",
				Value: "concise",
			}},
		})
		_ = um.Summary()
		_ = um.State()
		_ = i
	}
	<-done
}

func TestConfirmPendingReviewRejectsGuardBlockedValue(t *testing.T) {
	dir := t.TempDir()
	store := NewUserStateStore(dir)
	initial := UserState{
		PendingReview: []PendingReview{{
			ID:    "p1",
			Field: "style.verbosity",
			Value: "forbidden-payload",
		}},
	}
	if err := store.Save(initial); err != nil {
		t.Fatal(err)
	}
	um := NewUserModelWithStore(dir, nil, Config{})
	um.SetGuard(fakeDenyGuard{substring: "forbidden-payload"}, guard.Config{Provider: guard.ProviderPiguard})
	if err := um.ConfirmPendingReview("p1"); err == nil {
		t.Fatal("ConfirmPendingReview accepted a guard-rejected pending review value")
	}
	disk, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if disk.Style.Verbosity != "" {
		t.Fatalf("poisoned pending value was persisted to disk: %q", disk.Style.Verbosity)
	}
	if len(disk.PendingReview) != 1 || disk.PendingReview[0].ID != "p1" {
		t.Fatalf("rejected pending entry should remain untouched on disk, got %+v", disk.PendingReview)
	}
}

func TestApplyDiffRejectsPoisonedPendingFieldAndEvidence(t *testing.T) {
	dir := t.TempDir()
	um := NewUserModelWithStore(dir, nil, Config{})
	um.SetGuard(fakeDenyGuard{substring: "forbidden-payload"}, guard.Config{Provider: guard.ProviderPiguard})

	if err := um.applyDiff(context.Background(), userStateDiff{
		Pending: []PendingReview{
			{Field: "forbidden-payload", Value: "benign"},
			{Field: "style.tone", Value: "benign", Evidence: "contains forbidden-payload"},
			{Field: "style.tone", Value: "direct", Evidence: "clean"},
		},
	}); err != nil {
		t.Fatalf("applyDiff: %v", err)
	}
	disk, err := NewUserStateStore(dir).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(disk.PendingReview) != 1 || disk.PendingReview[0].Value != "direct" {
		t.Fatalf("expected only clean pending entry on disk, got %+v", disk.PendingReview)
	}
}
