package httpclient

import (
	"testing"
	"time"
)

// TestRetryAfter verifies that websyncd waits as long as a busy or
// rate-limiting server asks, whether the server states seconds or a date,
// and ignores values it cannot use.
//
// This test covers RetryAfter in the httpclient package, used for sync
// retries and event stream reconnects.
//
// It parses seconds, dates, the 24h cap and invalid values.
func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty means no request", "", 0},
		{"seconds", "120", 2 * time.Minute},
		{"zero seconds", "0", 0},
		{"negative seconds", "-5", 0},
		{"huge seconds are capped", "99999999999", 24 * time.Hour},
		{"future date", "Fri, 11 Dec 2026 12:01:30 GMT", 90 * time.Second},
		{"past date", "Fri, 11 Dec 2026 11:00:00 GMT", 0},
		{"far future date is capped", "Fri, 11 Dec 2099 12:00:00 GMT", 24 * time.Hour},
		{"garbage", "soon", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RetryAfter(tc.in, now); got != tc.want {
				t.Fatalf("RetryAfter(%q) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}
