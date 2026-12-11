package app

import (
	"bytes"
	"context"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// deadAddr returns a loopback address on which nothing listens.
func deadAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// TestRunRedactsURLSecretsInLogs verifies that credentials and access tokens
// embedded in RESOURCE_URL and RESOURCE_EVENT_URL never show up in the
// daemon's log output, even when requests fail and net/http reports the
// full URL.
//
// This test covers the end-to-end logging of the app package together with
// the redaction done in httpclient, syncer and app.
//
// It runs the daemon with debug logging against an upstream whose HEAD redirects to a dead
// address carrying a token and whose GET fails with 500, plus an event URL
// that cannot be reached. It asserts that the startup line, HEAD, GET and
// SSE failures are logged, and that no log line contains the secrets.
func TestRunRedactsURLSecretsInLogs(t *testing.T) {
	dead := deadAddr(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			http.Redirect(w, r, "http://"+dead+"/next?token=redirsecret", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	cfg := &config.Config{
		ResourceURL:              "http://alice:hunter2@" + host + "/feed?token=s3cr3t",
		ResourceEventURL:         "http://bob:pw2@" + dead + "/events?key=evsecret",
		OutputPath:               filepath.Join(t.TempDir(), "out.txt"),
		PollInterval:             time.Hour,
		HTTPTimeout:              2 * time.Second,
		DownloadProgressInterval: time.Second,
		// Debug logging covers the step-by-step lines as well.
		LogLevel: config.LogLevelDebug,
	}

	var logs syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, log.New(&logs, "", 0)) }()

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "Startup check failed") || !strings.Contains(logs.String(), "Event stream: cannot connect") {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("expected failures were not logged in time:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	out := logs.String()
	for _, secret := range []string{"hunter2", "alice", "s3cr3t", "redirsecret", "pw2", "bob", "evsecret"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log output leaks %q:\n%s", secret, out)
		}
	}
	for _, want := range []string{"/feed?token=REDACTED", "/next?token=REDACTED", "/events?key=REDACTED"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log output misses redacted URL %q:\n%s", want, out)
		}
	}
}
