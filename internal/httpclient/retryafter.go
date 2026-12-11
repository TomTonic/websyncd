package httpclient

import (
	"net/http"
	"strconv"
	"time"
)

// maxRetryAfter bounds a Retry-After value so that absurd values cannot
// overflow a time.Duration; callers apply their own, smaller caps.
const maxRetryAfter = 24 * time.Hour

// RetryAfter parses the value of a Retry-After response header.
//
// v is the header value: either a number of seconds ("120") or an HTTP
// date ("Wed, 21 Oct 2015 07:28:00 GMT"). now is the reference time for a
// date, usually time.Now().
//
// Returns how long the server asks the client to wait, at most 24 hours.
// Returns 0 if v is empty, malformed, not positive, or a date that is not
// in the future.
//
// Callers that retry after 429 Too Many Requests or 503 Service Unavailable
// use it to wait at least as long as the server asks, typically as the
// lower bound of their own backoff delay.
func RetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, int64(maxRetryAfter/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return min(t.Sub(now), maxRetryAfter)
	}
	return 0
}
