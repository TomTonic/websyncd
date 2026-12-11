package app

import (
	"strings"
	"testing"
	"time"
)

// FuzzReadSSE verifies that an arbitrary event stream from an untrusted
// server never crashes websyncd and cannot trigger more syncs than it has
// event boundaries.
//
// This fuzz test covers the SSE parser readSSE in the app package.
//
// For every input it asserts: no panic; the number of triggers is at most
// the number of empty lines (event boundaries); a server-requested retry delay is never
// negative and never above the backoff cap.
func FuzzReadSSE(f *testing.F) {
	for _, seed := range []string{
		"data: x\n\n", ": ping\n\n", "event: e\r\n\r\n", "retry: 100\n\n", "retry: -5\n\n",
		"data\n\n", "data: a\ndata: b\n", "\n\n\n", ":\n", "retry: 99999999999999999999\n\n",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, stream string) {
		triggers := 0
		retry, _ := readSSE(strings.NewReader(stream), func() { triggers++ })
		// CRLF, LF and a lone CR all end a line (WHATWG SSE); the parser may
		// see fewer boundaries than this upper bound, never more.
		normalized := strings.ReplaceAll(strings.ReplaceAll(stream, "\r\n", "\n"), "\r", "\n")
		lines := strings.Split(normalized, "\n")
		blanks := 0
		for _, l := range lines[:len(lines)-1] {
			if l == "" {
				blanks++
			}
		}
		if triggers > blanks {
			t.Fatalf("%d triggers for %d event boundaries in %q", triggers, blanks, stream)
		}
		if retry < 0 || retry > sseMaxBackoff+time.Millisecond {
			t.Fatalf("retry %s out of range for %q", retry, stream)
		}
	})
}
