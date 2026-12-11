package app

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
)

// upstream is a versioned test resource that supports ETag validation and
// records every request it receives.
type upstream struct {
	mu       sync.Mutex
	version  int
	requests []string
}

func (u *upstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	version := u.version
	u.requests = append(u.requests, r.Method+" inm="+r.Header.Get("If-None-Match"))
	u.mu.Unlock()

	etag := fmt.Sprintf(`"v%d"`, version)
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodGet {
		_, _ = fmt.Fprintf(w, "content version %d\n", version)
	}
}

func (u *upstream) set(version int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.version = version
}

func (u *upstream) log() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.requests...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func probe(url string) int {
	resp, err := http.Get(url) //nolint:gosec,noctx // G107: loopback test URL
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestDaemonEndToEnd verifies the whole daemon as an operator would run it:
// the file appears at startup, a webhook brings in a new version, an
// unchanged resource costs only a conditional HEAD, and the probe endpoints
// report the state.
//
// This integration test covers app.Run with the real HTTP client, syncer,
// webhook and heartbeat endpoints against a local upstream server.
//
// It asserts the file content after startup and after an upstream change,
// that the request sequence is HEAD, GET / HEAD (If-None-Match), GET /
// HEAD (If-None-Match) answered with 304 and no further GET, that /readyz
// and /healthz return 200, and that Run returns nil on shutdown.
func TestDaemonEndToEnd(t *testing.T) {
	up := &upstream{version: 1}
	srv := httptest.NewServer(up)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "nested", "resource.txt")
	webhook, heartbeat := deadAddr(t), deadAddr(t)
	cfg := &config.Config{
		ResourceURL:              srv.URL + "/resource.txt",
		OutputPath:               out,
		PollInterval:             time.Hour,
		HTTPTimeout:              2 * time.Second,
		WebhookAddr:              webhook,
		HeartbeatAddr:            heartbeat,
		DownloadProgressInterval: time.Second,
		OutputFileMode:           0o644,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, log.New(io.Discard, "", 0)) }()

	fileIs := func(want string) func() bool {
		return func() bool {
			b, err := os.ReadFile(out) //nolint:gosec // G304: test temp path
			return err == nil && string(b) == want
		}
	}
	readyz := "http://" + heartbeat + "/readyz"
	waitFor(t, "startup sync", fileIs("content version 1\n"))
	waitFor(t, "readiness", func() bool { return probe(readyz) == http.StatusOK })

	postWebhook := func() {
		resp, err := http.Post("http://"+webhook+"/", "text/plain", nil) //nolint:gosec,noctx // G107: loopback test URL
		if err != nil {
			t.Fatalf("webhook: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("webhook status = %d", resp.StatusCode)
		}
	}

	up.set(2)
	postWebhook()
	waitFor(t, "updated file", fileIs("content version 2\n"))

	postWebhook()
	waitFor(t, "conditional HEAD", func() bool { return len(up.log()) == 5 })
	time.Sleep(50 * time.Millisecond) // a wrong extra GET would arrive now

	want := []string{"HEAD inm=", "GET inm=", `HEAD inm="v1"`, "GET inm=", `HEAD inm="v2"`}
	if got := up.log(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("upstream requests = %q, want %q", got, want)
	}
	if code := probe("http://" + heartbeat + "/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", code)
	}
	if code := probe(readyz); code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", code)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
