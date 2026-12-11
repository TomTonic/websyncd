package app

import (
	"bytes"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// TestRunRefusesUnwritableOutput verifies that websyncd does not start when
// it could not store the synced file, explains in the log why and how to fix
// it, and does not contact the server at all.
//
// This test covers the startup output check in app.Run.
//
// It runs the daemon with OUTPUT_PATH in a read-only directory against a
// counting test server and asserts an *OutputAccessError, a log with the
// running user, the container advice and the manual link, and zero
// requests.
func TestRunRefusesUnwritableOutput(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not restrict root")
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil { //nolint:gosec // G302: read-only test directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o750) }) //nolint:gosec // G302: restore test directory for cleanup

	cfg := &config.Config{
		ResourceURL:  server.URL,
		OutputPath:   filepath.Join(dir, "out.txt"),
		PollInterval: time.Hour,
		HTTPTimeout:  2 * time.Second,
		InContainer:  true,
	}
	var buf bytes.Buffer
	err := Run(t.Context(), cfg, log.New(&buf, "", 0))

	var accessErr *syncer.OutputAccessError
	if !errors.As(err, &accessErr) {
		t.Fatalf("Run() error = %v, want *syncer.OutputAccessError", err)
	}
	logs := buf.String()
	for _, want := range []string{
		"output check failed: cannot create files in " + dir + ": permission denied",
		"running as: uid=",
		"on the Docker host: chown",
		`user: "0:0"`,
		"see " + syncer.PermissionsManualURL,
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log lacks %q:\n%s", want, logs)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("server received %d requests, want 0", n)
	}
}
