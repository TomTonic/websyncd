package app

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// fakeTimers replaces real timers in a retryScheduler: it records requested
// delays and, if fire is set, runs the callback immediately.
type fakeTimers struct {
	delays  []time.Duration
	stopped int
	fire    bool
}

func (f *fakeTimers) install(r *retryScheduler) {
	r.backoff.Jitter = func(d time.Duration) time.Duration { return d }
	r.after = func(d time.Duration, cb func()) func() bool {
		f.delays = append(f.delays, d)
		if f.fire {
			cb()
		}
		return func() bool { f.stopped++; return true }
	}
}

// TestRetrySchedulerBacksOffAndResets verifies that after a failed sync
// websyncd retries soon, then less and less often, never waits longer than
// the poll interval or five minutes, and starts over after a success.
//
// This test covers the retry scheduler of the app package with injected
// timers (no real waiting).
//
// It checks the delay sequence, the POLL_INTERVAL cap, cancellation of a
// pending retry on success, and the reset of the sequence.
func TestRetrySchedulerBacksOffAndResets(t *testing.T) {
	cases := []struct {
		name         string
		pollInterval time.Duration
		want         []time.Duration
	}{
		{"capped at five minutes", time.Hour, []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 5 * time.Minute, 5 * time.Minute}},
		{"capped at poll interval", 15 * time.Second, []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second, 15 * time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var triggered []string
			r := newRetryScheduler(tc.pollInterval, func(s string) { triggered = append(triggered, s) })
			var ft fakeTimers
			ft.install(r)
			for range tc.want {
				r.onFailure(0)
			}
			for i, d := range tc.want {
				if ft.delays[i] != d {
					t.Fatalf("delays = %v, want %v", ft.delays, tc.want)
				}
			}
			stoppedBefore := ft.stopped
			r.onSuccess()
			if ft.stopped != stoppedBefore+1 {
				t.Fatal("success did not cancel the pending retry")
			}
			r.onFailure(0)
			if last := ft.delays[len(ft.delays)-1]; last != retryMinBackoff {
				t.Fatalf("first delay after success = %s, want %s", last, retryMinBackoff)
			}
		})
	}
}

// TestRunSyncLoopRetriesUntilSuccess verifies that a sync failing for a
// transient reason is retried on its own, without waiting for the next poll.
//
// This test covers the interplay of runSyncLoop, handleTrigger and the retry
// scheduler in the app package.
//
// The syncer fails twice and then succeeds; retries fire immediately via
// fake timers. The test asserts three sync attempts, the retry delays
// 5s and 10s, and a healthy state afterwards.
func TestRunSyncLoopRetriesUntilSuccess(t *testing.T) {
	triggers := make(chan string, 1)
	logger := log.New(io.Discard, "", 0)
	trigger := makeTriggerSender(triggers, logger)
	r := newRetryScheduler(time.Hour, trigger)
	ft := fakeTimers{fire: true}
	ft.install(r)
	s := &mockReportSyncer{errs: []error{errors.New("dns not ready"), errors.New("upstream 503")}}
	health := newHealthState(time.Now(), 30*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	trigger("startup")
	go func() {
		runSyncLoop(ctx, triggers, s, health, r, newSyncLog(logger, "https://example.invalid/x", "/data/x", nil), logger)
		close(done)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for health.snapshot(time.Now()).SyncSuccess == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sync never succeeded")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done

	if s.calls != 3 {
		t.Fatalf("sync attempts = %d, want 3", s.calls)
	}
	if len(ft.delays) != 2 || ft.delays[0] != 5*time.Second || ft.delays[1] != 10*time.Second {
		t.Fatalf("retry delays = %v, want [5s 10s]", ft.delays)
	}
}

// TestRunRetriesFailedStartupSync verifies end to end that a container
// starting before the network or the upstream is ready still gets its file
// quickly instead of after a full POLL_INTERVAL.
//
// This test covers app.Run with real timers and a real HTTP server; the
// minimum retry delay is shortened for the test.
//
// The upstream fails the first two GETs with 503 and then serves content;
// with POLL_INTERVAL=1h the file must appear within a few seconds.
func TestRunRetriesFailedStartupSync(t *testing.T) {
	old := retryMinBackoff
	retryMinBackoff = 20 * time.Millisecond
	t.Cleanup(func() { retryMinBackoff = old })

	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if gets.Add(1) <= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "finally")
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "out.txt")
	cfg := &config.Config{
		ResourceURL:              srv.URL,
		OutputPath:               out,
		PollInterval:             time.Hour,
		HTTPTimeout:              2 * time.Second,
		DownloadProgressInterval: time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, log.New(io.Discard, "", 0)) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(out); err == nil && string(data) == "finally" { //nolint:gosec // G304: test temp path
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("file did not appear via retries (GETs: %d)", gets.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if gets.Load() != 3 {
		t.Fatalf("GET requests = %d, want 3", gets.Load())
	}
}

// TestRetrySchedulerHonorsRetryAfter verifies that websyncd does not retry
// sooner than a rate-limiting or busy server asked, but also never waits
// longer than until the next scheduled check.
//
// This test covers retryAfter and onFailure of the retry scheduler.
//
// It schedules retries with and without a server-requested delay and
// checks the resulting delays, including the cap at the poll interval.
func TestRetrySchedulerHonorsRetryAfter(t *testing.T) {
	r := newRetryScheduler(time.Hour, func(string) {})
	var ft fakeTimers
	ft.install(r)
	busy := &syncer.StatusError{StatusCode: 429, Status: "429 Too Many Requests", RetryAfter: 30 * time.Second}
	if got := r.onFailure(retryAfter(busy)); got != 30*time.Second {
		t.Fatalf("delay with Retry-After 30s = %s, want 30s", got)
	}
	if got := r.onFailure(retryAfter(errors.New("plain"))); got != 10*time.Second {
		t.Fatalf("delay without Retry-After = %s, want the backoff 10s", got)
	}
	if got := r.onFailure(3 * time.Hour); got != time.Hour {
		t.Fatalf("delay with Retry-After 3h = %s, want the poll interval 1h", got)
	}
}
