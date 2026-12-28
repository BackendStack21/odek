//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/BackendStack21/odek/internal/artifact"
	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/config"
	"github.com/BackendStack21/odek/internal/danger"
)

func TestShellTTYApproverRefreshesContextAcrossBatches(t *testing.T) {
	ask := "prompt"
	st := &shellTool{
		dangerousConfig: danger.DangerousConfig{DefaultAction: &ask},
		ttyPath:         "/dev/null", // immediate EOF (non-context error) when prompt actually runs
	}
	// First call caches TTYApprover with ctx1, then ctx1 is cancelled.
	ctx1, cancel1 := context.WithCancel(context.Background())
	st.SetContext(ctx1)
	_ = st.promptUserGated("echo 1", "desc", nil)
	cancel1()

	// Second call has a live ctx2: must NOT fail with context.Canceled from stale ctx1.
	ctx2 := context.Background()
	st.SetContext(ctx2)
	err := st.promptUserGated("echo 2", "desc", nil)
	if errors.Is(err, context.Canceled) {
		t.Fatalf("second prompt failed with stale context.Canceled: %v", err)
	}
}

func TestDelegateTasksAcquireSemRespectsContextCancellation(t *testing.T) {
	sem := make(chan struct{}, 1)
	sem <- struct{}{} // fill the only slot

	ctx, cancel := context.WithCancel(context.Background())
	dt := &delegateTasksTool{sharedSem: sem}
	dt.SetContext(ctx)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = dt.Call(`{"tasks":[{"goal":"do work"}]}`)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("delegate_tasks wedged in acquireSem after context cancellation")
	}
}

func TestDelegateTasksPreSpawnFailureCallsOnSubagentDone(t *testing.T) {
	var doneCalls []string
	dt := &delegateTasksTool{
		profiles: map[string]config.ProfileConfig{
			"reader": {},
		},
		OnSubagentDone: func(_ int, taskID, status string) {
			doneCalls = append(doneCalls, taskID+":"+status)
		},
	}
	_, err := dt.Call(`{"tasks":[{"goal":"do work","profile":"does-not-exist"}]}`)
	if err != nil {
		t.Fatalf("unexpected Call error: %v", err)
	}
	if len(doneCalls) != 1 {
		t.Fatalf("OnSubagentDone called %d times (%v), want 1", len(doneCalls), doneCalls)
	}
}

func TestArtifactRegistryEvictionDeletesZeroOccEntries(t *testing.T) {
	resetArtifactRegistryForTest()
	defer resetArtifactRegistryForTest()

	for i := range artifactRegistryCap + 20 {
		registerSubagentArtifact(artifactEntry{
			Ref:    artifact.Ref{ID: fmt.Sprintf("a%d", i)},
			TaskID: fmt.Sprintf("t%d", i),
			Path:   fmt.Sprintf("/tmp/art-%d", i),
		})
	}
	artifactRegistry.mu.Lock()
	occLen := len(artifactRegistry.occ)
	byIDLen := len(artifactRegistry.byID)
	artifactRegistry.mu.Unlock()
	if occLen > byIDLen {
		t.Fatalf("artifactRegistry.occ leaked zero entries: len(occ)=%d > len(byID)=%d", occLen, byIDLen)
	}
}

func TestLimitWriterAndBoundedStderrConcurrentReadWrite(t *testing.T) {
	var buf bytes.Buffer
	lw := &limitWriter{buf: &buf, limit: 1024}
	bs := &boundedStderr{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			_, _ = lw.Write([]byte("hello "))
			_, _ = bs.Write([]byte("err"))
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			_ = lw.String()
			_ = bs.Bytes()
		}
	}()
	wg.Wait()
}

func TestSubagentWireBudgetResolvesModelPrices(t *testing.T) {
	lim := budget.Limits{
		MaxCostUSD: 1.5,
		ModelPrices: map[string]budget.ModelPrice{
			"custom-model": {InputCostPerMillionUSD: 2, OutputCostPerMillionUSD: 8},
		},
	}
	wb := newSubagentWireBudget(lim.ResolveForModel("custom-model"), 60, 10)
	if wb.CostUSD != 1.5 {
		t.Fatalf("CostUSD = %v, want 1.5", wb.CostUSD)
	}
}
