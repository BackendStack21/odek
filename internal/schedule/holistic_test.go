package schedule

import (
	"testing"
	"time"
)

func TestScheduleNextDSTFallBackDoesNotSkipFirstHour(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("Europe/Berlin tzdata unavailable: %v", err)
	}
	sched, err := ParseInLocation("*/15 2 * * *", loc)
	if err != nil {
		t.Fatal(err)
	}
	// On 2026-10-25 in Europe/Berlin, clocks fall back at 03:00 CEST (+02:00) → 02:00 CET (+01:00).
	// 01:58 CEST is 2026-10-24 23:58:00 UTC. The next match MUST be 02:00 CEST (00:00 UTC),
	// NOT 02:00 CET (01:00 UTC).
	after := time.Date(2026, 10, 24, 23, 58, 0, 0, time.UTC).In(loc)
	want := time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC).In(loc)
	got := sched.Next(after)
	if !got.Equal(want) {
		t.Fatalf("Next(%v) = %v (UTC %v), want %v (UTC %v)", after, got, got.UTC(), want, want.UTC())
	}
	// Monotonicity: Next(01:58) <= Next(01:59).
	after2 := after.Add(time.Minute)
	got2 := sched.Next(after2)
	if got.After(got2) {
		t.Fatalf("non-monotonic: Next(%v)=%v > Next(%v)=%v", after, got, after2, got2)
	}
}
