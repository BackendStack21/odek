package memory

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type stubLLM struct {
	fn func(ctx context.Context, sys, user string) (string, error)
}

func (s stubLLM) SimpleCall(ctx context.Context, sys, user string) (string, error) {
	return s.fn(ctx, sys, user)
}

func TestLLMRankerDoesNotTurnNoneOrProseIntoIndexZero(t *testing.T) {
	eps := []EpisodeMeta{
		{SessionID: "ep0", Summary: "first episode"},
		{SessionID: "ep1", Summary: "second episode"},
	}
	for _, resp := range []string{"None", "NONE", "none."} {
		ranker := NewLLMRanker(stubLLM{fn: func(context.Context, string, string) (string, error) {
			return resp, nil
		}})
		got, err := ranker("unrelated", eps)
		if !errors.Is(err, errNoRelevantEpisodes) || len(got) != 0 {
			t.Errorf("resp=%q: got (%v, %v), want (nil, errNoRelevantEpisodes)", resp, got, err)
		}
	}
	// Prose with no digits must NOT parse as index 0; it should fall back to defaultRanker (all episodes).
	ranker := NewLLMRanker(stubLLM{fn: func(context.Context, string, string) (string, error) {
		return "No relevant episodes found.", nil
	}})
	got, err := ranker("query", eps)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) == 1 && got[0].SessionID == "ep0" {
		t.Fatal("prose without digits was misparsed as index 0 (returned only [ep0])")
	}
}

func TestCapConsolidateDoesNotSpinForeverOnError(t *testing.T) {
	var calls atomic.Int32
	var m *MemoryManager
	llm := stubLLM{fn: func(context.Context, string, string) (string, error) {
		n := calls.Add(1)
		if n == 1 {
			// Simulate a concurrent AddFact setting the pending bit mid-LLM-call.
			m.markCapPending("user")
		}
		if n > 5 {
			return "", errors.New("stop spinning")
		}
		return "", errors.New("simulated 500")
	}}
	pct := 50
	m = NewMemoryManager(t.TempDir(), llm, MemoryConfig{
		Enabled:             BoolPtr(true),
		FactsLimitUser:      200,
		ConsolidateAtCapPct: &pct,
	})

	_ = m.AddFact("user", "fact one with enough bytes to cross the 50 percent threshold easily right now")
	_ = m.AddFact("user", "fact two with enough bytes to trigger cap consolidation immediately right now")

	done := make(chan struct{})
	go func() {
		m.WaitForBackground(5 * time.Second)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("cap consolidation spun endlessly (%d LLM calls) and WaitForBackground never drained", calls.Load())
	}
	if got := calls.Load(); got > 2 {
		t.Fatalf("cap consolidation retried %d times on persistent error, want <= 2", got)
	}
}
