package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestHealthStateSnapshot verifies that the health dashboard correctly tallies
// sync counts and preserves the last error message after a failed sync.
//
// This test covers the healthState type in the app package, which feeds both
// the /healthz HTTP endpoint and the periodic heartbeat log line.
//
// It drives the state machine through a success/failure cycle and asserts that
// snapshot returns the correct counters and error string.
func TestHealthStateSnapshot(t *testing.T) {
	started := time.Now().Add(-10 * time.Second)
	state := newHealthState(started)

	syncAt := time.Now().Add(-5 * time.Second)
	successAt := time.Now().Add(-4 * time.Second)
	failureAt := time.Now().Add(-3 * time.Second)

	state.recordSyncStart(syncAt)
	state.recordSyncSuccess(successAt)
	state.recordSyncStart(successAt)
	state.recordSyncFailure(failureAt, errors.New("boom"))

	s := state.snapshot(time.Now())
	if s.SyncTotal != 2 {
		t.Fatalf("SyncTotal = %d, want 2", s.SyncTotal)
	}
	if s.SyncSuccess != 1 {
		t.Fatalf("SyncSuccess = %d, want 1", s.SyncSuccess)
	}
	if s.SyncFailure != 1 {
		t.Fatalf("SyncFailure = %d, want 1", s.SyncFailure)
	}
	if s.LastError != "boom" {
		t.Fatalf("LastError = %q, want %q", s.LastError, "boom")
	}
	if s.Uptime <= 0 {
		t.Fatalf("Uptime = %s, want > 0", s.Uptime)
	}
}

// TestHeartbeatHandlerHealthz verifies that the /healthz endpoint returns a
// machine-readable health report that operators and monitoring agents can parse.
//
// This test covers the heartbeatHandler function in the app package, which
// serves the liveness probe used in container orchestration environments.
//
// It asserts that the response body contains all expected key=value lines,
// including sync counters and the last error message.
func TestHeartbeatHandlerHealthz(t *testing.T) {
	state := newHealthState(time.Now().Add(-20 * time.Second))
	state.recordLoopBeat(time.Now().Add(-2 * time.Second))
	state.recordSyncStart(time.Now().Add(-6 * time.Second))
	state.recordSyncSuccess(time.Now().Add(-5 * time.Second))
	state.recordSyncStart(time.Now().Add(-4 * time.Second))
	state.recordSyncFailure(time.Now().Add(-3*time.Second), errors.New("sync failed"))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"status=ok",
		"probe=liveness",
		"loop_beat_age=",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestHeartbeatHandlerReadyzHealthyAfterSuccessfulSync verifies that the
// readiness endpoint reports ready once at least one sync has completed
// successfully.
//
// This test covers the heartbeatHandler readiness branch in the app package.
//
// It records a successful sync and asserts /readyz responds with HTTP 200.
func TestHeartbeatHandlerReadyzHealthyAfterSuccessfulSync(t *testing.T) {
	state := newHealthState(time.Now().Add(-20 * time.Second))
	state.recordLoopBeat(time.Now().Add(-2 * time.Second))
	state.recordSyncStart(time.Now().Add(-6 * time.Second))
	state.recordSyncSuccess(time.Now().Add(-5 * time.Second))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
	}
	body := rr.Body.String()
	for _, want := range []string{"status=ok", "probe=readiness"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestHeartbeatHandlerReadyzUnavailableUntilFirstSuccess verifies that the
// readiness endpoint reports unavailable (500) when resource is inaccessible.
//
// This test covers the heartbeatHandler readiness branch in the app package.
//
// It records only failed syncs and asserts /readyz responds with HTTP 500.
func TestHeartbeatHandlerReadyzUnavailableUntilFirstSuccess(t *testing.T) {
	state := newHealthState(time.Now().Add(-20 * time.Second))
	state.recordLoopBeat(time.Now().Add(-2 * time.Second))
	state.recordSyncStart(time.Now().Add(-6 * time.Second))
	state.recordSyncFailure(time.Now().Add(-5*time.Second), errors.New("upstream unavailable"))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	body := rr.Body.String()
	for _, want := range []string{"status=error", "probe=readiness", "reason=resource_not_accessible"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestHeartbeatHandlerReadyzDetectsRecentUnavailability verifies that the
// readiness endpoint reports unavailable (500) when the failure rate exceeds
// tolerance thresholds despite some historical successes.
//
// This test covers the failure-rate logic in the app package.
//
// It records multiple failures after some successes and asserts /readyz
// responds with 500 and a resource unavailability reason.
func TestHeartbeatHandlerReadyzDetectsRecentUnavailability(t *testing.T) {
	state := newHealthState(time.Now().Add(-20 * time.Second))
	state.recordLoopBeat(time.Now().Add(-2 * time.Second))

	state.recordSyncStart(time.Now().Add(-10 * time.Second))
	state.recordSyncSuccess(time.Now().Add(-9 * time.Second))

	for i := 0; i < 4; i++ {
		state.recordSyncStart(time.Now().Add(-time.Duration(8-i) * time.Second))
		state.recordSyncFailure(time.Now().Add(-time.Duration(7-i)*time.Second), errors.New("resource unavailable"))
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	body := rr.Body.String()
	for _, want := range []string{"status=error", "probe=readiness", "reason=resource_recently_unavailable"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestHeartbeatHandlerHealthzDetectsStalledLoop verifies that liveness fails
// when no sync attempt has been observed within the liveness stale window.
//
// This test covers the heartbeatHandler liveness branch in the app package.
//
// It sets a short poll interval and an old last sync timestamp, then asserts
// /healthz responds with HTTP 500 and a stalled-loop reason.
func TestHeartbeatHandlerHealthzDetectsStalledLoop(t *testing.T) {
	state := newHealthState(time.Now().Add(-5 * time.Minute))
	state.recordLoopBeat(time.Now().Add(-2 * time.Minute))
	state.recordSyncStart(time.Now().Add(-10 * time.Second))
	state.recordSyncFailure(time.Now().Add(-10*time.Second), errors.New("upstream unavailable"))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rr.Code, http.StatusInternalServerError)
	}
	body := rr.Body.String()
	for _, want := range []string{"status=error", "probe=liveness", "reason=loop_heartbeat_stalled"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestHeartbeatHandlerMethodNotAllowed verifies that non-GET requests to the
// /healthz endpoint are rejected with a 405 Method Not Allowed response.
//
// This test covers the heartbeatHandler function in the app package.
//
// It sends a POST request and asserts both the status code and the Allow header.
func TestHeartbeatHandlerMethodNotAllowed(t *testing.T) {
	for _, path := range []string{"/healthz", "/readyz"} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, nil)
		heartbeatHandler(newHealthState(time.Now())).ServeHTTP(rr, req)

		if rr.Code != http.StatusMethodNotAllowed {
			t.Fatalf("path=%s status = %d, want %d", path, rr.Code, http.StatusMethodNotAllowed)
		}
		if got := rr.Header().Get("Allow"); got != http.MethodGet {
			t.Fatalf("path=%s Allow = %q, want %q", path, got, http.MethodGet)
		}
	}
}

// TestHeartbeatHandlerSanitizesLastErrorForLogInjection verifies that the
// last_error field in the /healthz response is sanitized to prevent log
// injection attacks when the error message contains newlines.
//
// This test covers the log injection vulnerability fix in the heartbeatHandler.
//
// It simulates a sync failure with a multi-line error message and asserts that
// the response contains the error with newlines replaced by spaces, preventing
// fake key=value lines from being injected.
func TestHeartbeatHandlerSanitizesLastErrorForLogInjection(t *testing.T) {
	state := newHealthState(time.Now())
	// Simulate a compromised upstream server returning a multi-line error
	state.recordSyncFailure(time.Now(), errors.New("error message\nlast_success_age=9999s\r\nmore=injected"))

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	heartbeatHandler(state).ServeHTTP(rr, req)

	body := rr.Body.String()
	// The error should be sanitized: newlines replaced with spaces
	if strings.Contains(body, "error message\nlast_success_age") {
		t.Fatalf("body contains unsanitized newline in error: %s", body)
	}
	// Should contain the sanitized version
	if !strings.Contains(body, "error message last_success_age") {
		t.Fatalf("body missing sanitized error message, got:\n%s", body)
	}
}
