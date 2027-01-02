package schedule

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewScheduler_NegativeRunTimeoutDefaultsToPositive(t *testing.T) {
	st, err := NewStoreAt(t.TempDir())
	if err != nil {
		t.Fatalf("NewStoreAt: %v", err)
	}
	s := New(st, nil, nil, Options{RunTimeout: -10 * time.Second})
	if s.opts.RunTimeout != defaultRunTimeout {
		t.Fatalf("RunTimeout = %v, want %v", s.opts.RunTimeout, defaultRunTimeout)
	}
}

type stubRunner struct {
	fired *atomic.Int32
}

func (r stubRunner) Run(ctx context.Context, j Job) (string, int64, error) {
	r.fired.Add(1)
	return "ok", 1, nil
}

func TestScheduler_ReloadsOnBackwardModTimeChange(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStoreAt(dir)
	if err != nil {
		t.Fatalf("NewStoreAt: %v", err)
	}

	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	var fired atomic.Int32
	s := New(st, stubRunner{fired: &fired}, nil, Options{
		Now:         func() time.Time { return now },
		ReloadEvery: 15 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	// Give Scheduler.Run a moment to record initial lastMod (zero or file mtime).
	time.Sleep(40 * time.Millisecond)

	// Add a job and set a future mtime, let the scheduler observe it, then add
	// a second job and backdate mtime to prove !m.Equal(lastMod) reloads.
	j := Job{
		ID:      "backdated-job",
		Name:    "backdated",
		Cron:    "* * * * *",
		Task:    "ping",
		Enabled: true,
		Deliver: Delivery{Kind: DeliverLog},
	}
	if _, err := st.Add(j); err != nil {
		t.Fatalf("Add: %v", err)
	}
	schedPath := filepath.Join(dir, "schedules.json")
	future := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(schedPath, future, future); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	j2 := Job{
		ID:      "second-job",
		Name:    "second",
		Cron:    "0 0 1 1 *",
		Task:    "yearly",
		Enabled: true,
		Deliver: Delivery{Kind: DeliverLog},
	}
	if _, err := st.Add(j2); err != nil {
		t.Fatalf("Add second: %v", err)
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(schedPath, past, past); err != nil {
		t.Fatal(err)
	}

	// Wait for reload loop to observe the backward mtime jump.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		_, hasSecond := s.next["second-job"]
		s.mu.Unlock()
		if hasSecond {
			cancel()
			<-done
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatal("scheduler did not reload schedules.json after backward mtime change")
}
