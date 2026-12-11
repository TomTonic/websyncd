package syncer

import (
	"fmt"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
)

// StatusError reports that the server answered the download with a status
// that ends the sync, such as 404 Not Found or 503 Service Unavailable.
//
// Callers use errors.As to react to the status: app explains it to the
// operator and waits at least RetryAfter before the next attempt.
type StatusError struct {
	// Method is the HTTP method of the failed request, e.g. "GET".
	Method string
	// URL is the requested URL with credentials and query values redacted.
	URL string
	// StatusCode is the numeric status, e.g. 404.
	StatusCode int
	// Status is the status line text, e.g. "404 Not Found".
	Status string
	// RetryAfter is the delay requested by a Retry-After header, or 0.
	RetryAfter time.Duration
}

// Error returns "GET <url> failed: <status>".
func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s failed: %s", e.Method, e.URL, e.Status)
}

// TooLargeError reports that the response body exceeded MaxDownloadBytes;
// the partial download was discarded and the local file left unchanged.
type TooLargeError struct {
	// Limit is the configured MaxDownloadBytes.
	Limit int64
}

// Error returns "response body exceeds maximum download size <limit>".
func (e *TooLargeError) Error() string {
	return "response body exceeds maximum download size " + format.Bytes(e.Limit)
}
