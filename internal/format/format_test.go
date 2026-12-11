package format

import (
	"testing"
	"time"
)

// TestBytes verifies that file sizes in websyncd log lines are shown in
// human-readable binary units so operators can judge download sizes at a
// glance.
//
// This test covers the shared format package used by the app and syncer
// packages for all size output.
//
// It checks plain bytes, KiB and MiB scaling, and the "unknown" marker for
// negative (unknown) sizes.
func TestBytes(t *testing.T) {
	cases := []struct {
		name string
		in   int64
		want string
	}{
		{"zero is plain bytes", 0, "0 B"},
		{"below one KiB is plain bytes", 512, "512 B"},
		{"exactly one KiB", 1024, "1.0 KiB"},
		{"fractional MiB", 1536 * 1024, "1.5 MiB"},
		{"negative means unknown", -1, "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Bytes(tc.in); got != tc.want {
				t.Fatalf("Bytes(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestBytesSigned verifies that size changes between two versions of the
// synced file are logged with an explicit direction.
//
// This test covers the size-delta helper of the shared format package.
//
// It asserts a "+" prefix for growth and zero and a "-" prefix for shrinkage.
func TestBytesSigned(t *testing.T) {
	cases := []struct {
		name string
		in   int64
		want string
	}{
		{"growth has plus prefix", 1024, "+1.0 KiB"},
		{"shrinkage has minus prefix", -1024, "-1.0 KiB"},
		{"zero has plus prefix", 0, "+0 B"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BytesSigned(tc.in); got != tc.want {
				t.Fatalf("BytesSigned(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRate verifies that download throughput is shown in readable units and
// that meaningless rates are marked as not available.
//
// This test covers the rate helper of the shared format package.
//
// It checks KiB/s and MiB/s output and "n/a" for zero and negative rates.
func TestRate(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want string
	}{
		{"KiB per second", 1024, "1.0 KiB/s"},
		{"MiB per second", 1024 * 1024, "1.0 MiB/s"},
		{"zero is n/a", 0, "n/a"},
		{"negative is n/a", -1, "n/a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Rate(tc.in); got != tc.want {
				t.Fatalf("Rate(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestAge verifies that probe responses report how long ago an event
// happened, or "never" if it did not happen yet.
//
// This test covers the age helper of the shared format package used by the
// heartbeat endpoints.
//
// It checks the "never" marker, second truncation and clamping of future
// timestamps to zero.
func TestAge(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		at   time.Time
		want string
	}{
		{"zero time is never", time.Time{}, "never"},
		{"truncates to seconds", now.Add(-30*time.Second - 400*time.Millisecond), "30s"},
		{"future is clamped to zero", now.Add(time.Minute), "0s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Age(tc.at, now); got != tc.want {
				t.Fatalf("Age() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDuration verifies that elapsed times and delays in log lines are
// short and readable, with a precision that fits their size.
//
// This test covers Duration in the format package, used by the daemon's
// one-line sync summaries.
//
// It checks each magnitude band, the dropping of zero units and rounding at
// band boundaries.
func TestDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{-time.Second, "<1ms"},
		{0, "<1ms"},
		{87 * time.Millisecond, "87ms"},
		{999 * time.Millisecond, "999ms"},
		{time.Second, "1s"},
		{7591 * time.Millisecond, "7.6s"},
		{59 * time.Second, "59s"},
		{150 * time.Second, "2m30s"},
		{5 * time.Minute, "5m"},
		{3 * time.Hour, "3h"},
		{150 * time.Minute, "2h30m"},
		{3*time.Hour + 29*time.Second, "3h"},
		{59*time.Minute + 59*time.Second + 600*time.Millisecond, "60m"},
	}
	for _, tc := range cases {
		if got := Duration(tc.in); got != tc.want {
			t.Errorf("Duration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
