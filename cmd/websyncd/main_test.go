package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// TestRunCommandLine verifies the command-line contract operators and
// container runtimes rely on: --version, the healthcheck command, and
// clear exit codes for mistakes.
//
// This test covers run in the websyncd main package without starting a
// process.
//
// Each case runs the given arguments and asserts exit code and output.
func TestRunCommandLine(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "status=error\nreason=initial_sync_pending\n")
			return
		}
		_, _ = io.WriteString(w, "status=ok\n")
	}))
	defer healthy.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(healthy.URL, "http://"))
	probeEnv := map[string]string{"HEARTBEAT_ADDR": ":" + port}

	cases := []struct {
		name       string
		args       []string
		env        map[string]string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{"version flag", []string{"--version"}, nil, 0, "websyncd ", ""},
		{"unknown flag", []string{"--nope"}, nil, 2, "", "flag provided but not defined"},
		{"unknown command", []string{"sync"}, nil, 2, "", `unknown command "sync"`},
		{"healthcheck healthy", []string{"healthcheck"}, probeEnv, 0, "status=ok", ""},
		{"healthcheck readyz failing", []string{"healthcheck", "readyz"}, probeEnv, 1, "initial_sync_pending", "returned 503"},
		{"healthcheck without probes is skipped", []string{"healthcheck"}, nil, 0, "", "skipped"},
		{"healthcheck unknown probe", []string{"healthcheck", "status"}, probeEnv, 2, "", "unknown probe"},
		{"healthcheck too many args", []string{"healthcheck", "healthz", "x"}, probeEnv, 2, "", "usage"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tc.args, envMap(tc.env), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr: %s)", code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want %q", stdout.String(), tc.wantStdout)
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

// TestRunDaemon verifies that starting websyncd without arguments runs the
// daemon from environment variables, syncs the file and exits with 0 on
// shutdown, and exits with 1 on configuration errors.
//
// This test covers the daemon path of run in the websyncd main package.
//
// It first runs with a missing RESOURCE_URL, then with a local test server
// until the output file appears, and cancels the context.
func TestRunDaemon(t *testing.T) {
	t.Run("configuration error exits 1", func(t *testing.T) {
		t.Setenv("RESOURCE_URL", "")
		t.Setenv("OUTPUT_PATH", "")
		var stderr bytes.Buffer
		if code := run(context.Background(), nil, envMap(nil), io.Discard, &stderr); code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stderr.String(), "RESOURCE_URL is required") {
			t.Fatalf("stderr = %q", stderr.String())
		}
	})
	t.Run("syncs and exits 0 on shutdown", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "content")
		}))
		defer srv.Close()
		out := filepath.Join(t.TempDir(), "out.txt")
		t.Setenv("RESOURCE_URL", srv.URL)
		t.Setenv("OUTPUT_PATH", out)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() { done <- run(ctx, nil, envMap(nil), io.Discard, io.Discard) }()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if b, err := os.ReadFile(out); err == nil && string(b) == "content" { //nolint:gosec // G304: test temp path
				break
			}
			if time.Now().After(deadline) {
				cancel()
				t.Fatal("output file not written")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if code := <-done; code != 0 {
			t.Fatalf("exit code = %d, want 0", code)
		}
	})
}
