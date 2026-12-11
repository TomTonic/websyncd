package httpclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/version"
)

// TestRequestsCarryWebsyncdUserAgent verifies that upstream servers see a
// descriptive websyncd User-Agent on every request websyncd sends: the HEAD
// check, the GET download and the event-stream subscription.
//
// This test covers the User-Agent handling of the httpclient package for
// both the TCP-only client and the HTTP/3-capable client.
//
// It records the User-Agent of each request at a local test server and
// asserts it equals version.UserAgent(), and that a caller-provided
// User-Agent is left untouched.
func TestRequestsCarryWebsyncdUserAgent(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.Method+" "+r.URL.Path] = r.UserAgent()
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	for _, h3 := range []bool{false, true} {
		client, closeFn := New(5*time.Second, h3)
		requests := []struct {
			ctx    context.Context
			method string
			path   string
			ua     string
		}{
			{context.Background(), http.MethodHead, "/head", ""},
			{context.Background(), http.MethodGet, "/get", ""},
			{WithStreaming(context.Background()), http.MethodGet, "/sse", ""},
			{context.Background(), http.MethodGet, "/custom", "custom/1"},
		}
		for _, r := range requests {
			req, _ := http.NewRequestWithContext(r.ctx, r.method, srv.URL+r.path, nil)
			if r.ua != "" {
				req.Header.Set("User-Agent", r.ua)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("http3=%t %s %s: %v", h3, r.method, r.path, err)
			}
			_ = resp.Body.Close()
		}
		_ = closeFn()

		want := version.UserAgent()
		for _, key := range []string{"HEAD /head", "GET /get", "GET /sse"} {
			if seen[key] != want {
				t.Fatalf("http3=%t %s User-Agent = %q, want %q", h3, key, seen[key], want)
			}
		}
		if seen["GET /custom"] != "custom/1" {
			t.Fatalf("http3=%t caller User-Agent overwritten: %q", h3, seen["GET /custom"])
		}
	}
}
