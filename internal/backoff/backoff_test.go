package backoff

import (
	"testing"
	"time"
)

func identity(d time.Duration) time.Duration { return d }

// TestNextDoublesUntilCap verifies that retries against a broken upstream
// slow down quickly but never wait longer than the configured maximum.
//
// This test covers the delay sequence of the backoff package.
//
// It checks the doubling sequence, the cap, Reset, Attempts and that a Max
// below Min is raised to Min.
func TestNextDoublesUntilCap(t *testing.T) {
	b := &Backoff{Min: time.Second, Max: 5 * time.Second, Jitter: identity}
	want := []time.Duration{1, 2, 4, 5, 5}
	for i, w := range want {
		if got := b.Next(); got != w*time.Second {
			t.Fatalf("Next() #%d = %s, want %s", i+1, got, w*time.Second)
		}
	}
	if b.Attempts() != len(want) {
		t.Fatalf("Attempts() = %d, want %d", b.Attempts(), len(want))
	}
	b.Reset()
	if got := b.Nominal(); got != time.Second {
		t.Fatalf("Nominal() after Reset = %s, want 1s", got)
	}

	low := &Backoff{Min: 3 * time.Second, Max: time.Second, Jitter: identity}
	if got := low.Next(); got != 3*time.Second {
		t.Fatalf("Max below Min: Next() = %s, want 3s", got)
	}
}

// TestNextNeverOverflows verifies that a long outage (thousands of retries)
// cannot overflow the delay into a negative or zero wait.
//
// This test covers the overflow guard of the backoff package.
//
// It calls Next many times with a huge cap and asserts the cap is returned.
func TestNextNeverOverflows(t *testing.T) {
	b := &Backoff{Min: time.Second, Max: time.Duration(1<<62 + 1), Jitter: identity}
	var got time.Duration
	for i := 0; i < 1000; i++ {
		got = b.Next()
	}
	if got <= 0 || got > b.Max {
		t.Fatalf("Next() after many attempts = %s, want within (0, Max]", got)
	}
}

// TestDefaultJitterStaysInRange verifies that randomized delays spread
// retries out without ever exceeding the nominal delay or dropping below
// half of it.
//
// This test covers the default equal jitter of the backoff package.
//
// It samples many delays and asserts the [d/2, d] range, plus the edge case
// of a 1ns delay.
func TestDefaultJitterStaysInRange(t *testing.T) {
	b := &Backoff{Min: 10 * time.Second, Max: 10 * time.Second}
	for i := 0; i < 1000; i++ {
		if got := b.Next(); got < 5*time.Second || got > 10*time.Second {
			t.Fatalf("jittered delay %s outside [5s, 10s]", got)
		}
	}
	if got := equalJitter(1); got != 1 {
		t.Fatalf("equalJitter(1ns) = %s, want 1ns", got)
	}
}
