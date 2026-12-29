package bgproc

import (
	"testing"
	"time"
)

func TestMaxTimeoutEnforcedWhenTimeoutOmittedOrZero(t *testing.T) {
	m := newTestManager(t, func(c *Config) {
		c.MaxTimeout = 250 * time.Millisecond
	})
	job, err := m.Start("sess-max-timeout-zero", "sleep 30", "", 0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := m.Get("sess-max-timeout-zero", job.ID)
		if !ok {
			t.Fatal("job missing from manager")
		}
		if got.Status != StatusRunning {
			if got.Status != StatusTimeout {
				t.Fatalf("status = %s, want %s", got.Status, StatusTimeout)
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("job with timeout=0 was not killed by MaxTimeout")
}
