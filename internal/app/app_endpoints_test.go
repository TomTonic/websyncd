package app

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
	"github.com/TomTonic/websyncd/internal/lock"
)

// TestRunFailsWhenListenerPortIsBusy verifies that an operator who
// configured a webhook or probe address gets a failing start instead of a
// daemon that looks healthy but silently lacks the endpoint.
//
// This test covers listener binding in app.Run.
//
// For WEBHOOK_ADDR and HEARTBEAT_ADDR it occupies the port first and asserts
// that Run returns promptly with an error naming the endpoint and address,
// and that the instance lock is released again.
func TestRunFailsWhenListenerPortIsBusy(t *testing.T) {
	cases := []struct {
		name string
		set  func(cfg *config.Config, addr string)
		want string
	}{
		{"webhook", func(cfg *config.Config, addr string) { cfg.WebhookAddr = addr }, "WEBHOOK_ADDR"},
		{"heartbeat", func(cfg *config.Config, addr string) { cfg.HeartbeatAddr = addr }, "HEARTBEAT_ADDR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			busy, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer func() { _ = busy.Close() }()

			cfg := &config.Config{
				ResourceURL:              "http://" + deadAddr(t) + "/r",
				OutputPath:               filepath.Join(t.TempDir(), "out"),
				PollInterval:             time.Hour,
				HTTPTimeout:              time.Second,
				DownloadProgressInterval: time.Second,
			}
			tc.set(cfg, busy.Addr().String())

			done := make(chan error, 1)
			go func() { done <- Run(context.Background(), cfg, log.New(io.Discard, "", 0)) }()
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not fail on a busy port")
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), busy.Addr().String()) {
				t.Fatalf("Run error = %v, want error naming %s and the address", err, tc.want)
			}
			l, err := lock.Acquire(cfg.ResourceURL, cfg.OutputPath)
			if err != nil {
				t.Fatalf("lock not released after failed start: %v", err)
			}
			_ = l.Release()
		})
	}
}

// TestBindEndpointsClosesEarlierListenersOnFailure verifies that a failed
// start does not leave a half-open webhook port behind.
//
// This test covers bindEndpoints in the app package.
//
// It binds the webhook to a free port and the heartbeat to a busy one, and
// asserts an error and that the webhook port can be bound again.
func TestBindEndpointsClosesEarlierListenersOnFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = busy.Close() }()
	free := deadAddr(t)

	cfg := &config.Config{WebhookAddr: free, HeartbeatAddr: busy.Addr().String()}
	if _, err = bindEndpoints(cfg, func(string) {}, newHealthState(time.Now(), 30*time.Second), log.New(io.Discard, "", 0)); err == nil {
		t.Fatal("bindEndpoints succeeded with a busy heartbeat port")
	}
	again, err := net.Listen("tcp", free)
	if err != nil {
		t.Fatalf("webhook port still bound after failure: %v", err)
	}
	_ = again.Close()
}

// TestEndpointServesUntilShutdown verifies that a bound endpoint answers
// requests on the real address and stops when the daemon shuts down.
//
// This test covers endpoint.serve in the app package, using an ephemeral
// port so the actual address is read from the listener.
//
// It serves the heartbeat handler, requests /healthz, cancels the context
// and asserts that serve returns and the address no longer accepts requests.
func TestEndpointServesUntilShutdown(t *testing.T) {
	ep, err := bindEndpoint("HEARTBEAT_ADDR", "Health probes listening on %s.", "127.0.0.1:0", heartbeatHandler(newHealthState(time.Now(), 30*time.Second)))
	if err != nil {
		t.Fatalf("bindEndpoint: %v", err)
	}
	var logs syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ep.serve(ctx, log.New(&logs, "", 0)); close(done) }()

	url := "http://" + ep.ln.Addr().String() + "/healthz"
	resp, err := http.Get(url) //nolint:gosec,noctx // G107: loopback test URL
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(logs.String(), "listening on "+ep.ln.Addr().String()) {
		t.Fatalf("startup log does not name the bound address: %q", logs.String())
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after shutdown")
	}
	if resp, err := http.Get(url); err == nil { //nolint:gosec,noctx // G107: loopback test URL
		_ = resp.Body.Close()
		t.Fatal("endpoint still answers after shutdown")
	}
}
