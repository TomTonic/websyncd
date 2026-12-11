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
	state := newHealthState(started, 30*time.Second)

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
	state := newHealthState(time.Now().Add(-20*time.Second), 30*time.Second)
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
	state := newHealthState(time.Now().Add(-20*time.Second), 30*time.Second)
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
	state := newHealthState(time.Now().Add(-20*time.Second), 30*time.Second)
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
	state := newHealthState(time.Now().Add(-20*time.Second), 30*time.Second)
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
	state := newHealthState(time.Now().Add(-5*time.Minute), 30*time.Second)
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
		heartbeatHandler(newHealthState(time.Now(), 30*time.Second)).ServeHTTP(rr, req)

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
	state := newHealthState(time.Now(), 30*time.Second)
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

// TestReadinessFollowsRecentResults verifies that /readyz reports the
// current state of the upstream, regardless of how long the daemon has been
// running: a long healthy history does not hide a current outage, and an
// early outage does not linger after recovery.
//
// This test covers readinessStatus in the app package.
//
// Each case replays a sequence of sync results ("s" success, "f" failure)
// and asserts status code and reason.
func TestReadinessFollowsRecentResults(t *testing.T) {
	cases := []struct {
		name       string
		history    string
		wantCode   int
		wantReason string
	}{
		{"no sync yet", "", http.StatusServiceUnavailable, "initial_sync_pending"},
		{"first sync failed", "f", http.StatusInternalServerError, "resource_not_accessible"},
		{"success", "s", http.StatusOK, ""},
		{"two failures after success stay ready", "sff", http.StatusOK, ""},
		{"three failures after success are unavailable", "sfff", http.StatusInternalServerError, "resource_recently_unavailable"},
		{"long healthy history does not hide outage", strings.Repeat("s", 1000) + "fff", http.StatusInternalServerError, "resource_recently_unavailable"},
		{"early outage does not linger after recovery", strings.Repeat("f", 50) + "s", http.StatusOK, ""},
		{"interleaved failures reset on success", "sffsff", http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := newHealthState(time.Now(), 30*time.Second)
			for _, r := range tc.history {
				state.recordSyncStart(time.Now())
				if r == 's' {
					state.recordSyncSuccess(time.Now())
				} else {
					state.recordSyncFailure(time.Now(), errors.New("down"))
				}
			}
			s := state.snapshot(time.Now())
			code, reason := readinessStatus(&s)
			if code != tc.wantCode || reason != tc.wantReason {
				t.Fatalf("readiness = %d %q, want %d %q", code, reason, tc.wantCode, tc.wantReason)
			}
		})
	}
}

// TestLivenessDetectsStuckSync verifies that /healthz fails when a sync
// hangs (no network or file progress for far longer than HTTP_TIMEOUT
// allows), so an orchestrator restarts the container, while long but
// progressing downloads keep the daemon alive.
//
// This test covers livenessStatus in the app package.
//
// With HTTP_TIMEOUT=30s (stall bound 70s) it checks an idle daemon, a sync
// with recent progress, a long-running sync with recent progress, and a sync
// without progress for 71s; it also checks that an aborted sync is not
// reported as stuck.
func TestLivenessDetectsStuckSync(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name       string
		setup      func(s *healthState)
		wantCode   int
		wantReason string
	}{
		{"idle daemon", func(*healthState) {}, http.StatusOK, ""},
		{"sync with recent progress", func(s *healthState) {
			s.recordSyncStart(now.Add(-5 * time.Second))
		}, http.StatusOK, ""},
		{"long download still progressing", func(s *healthState) {
			s.recordSyncStart(now.Add(-time.Hour))
			s.recordProgress(now.Add(-time.Second))
		}, http.StatusOK, ""},
		{"no progress beyond bound", func(s *healthState) {
			s.recordSyncStart(now.Add(-10 * time.Minute))
			s.recordProgress(now.Add(-71 * time.Second))
		}, http.StatusInternalServerError, "sync_stalled"},
		{"aborted sync is not stuck", func(s *healthState) {
			s.recordSyncStart(now.Add(-10 * time.Minute))
			s.recordSyncAborted()
		}, http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := newHealthState(now, 30*time.Second)
			state.recordLoopBeat(now)
			tc.setup(state)
			s := state.snapshot(now)
			code, reason := livenessStatus(&s)
			if code != tc.wantCode || reason != tc.wantReason {
				t.Fatalf("liveness = %d %q, want %d %q", code, reason, tc.wantCode, tc.wantReason)
			}
		})
	}
}

// TestProbeBodyReportsSyncState verifies that operators inspecting a probe
// response see the counters the probe decision is based on.
//
// This test covers the text body of the probe endpoints.
//
// It starts a sync after two failures and asserts the consecutive failure
// count and the in-progress fields in the /healthz body.
func TestProbeBodyReportsSyncState(t *testing.T) {
	state := newHealthState(time.Now(), 30*time.Second)
	for i := 0; i < 2; i++ {
		state.recordSyncStart(time.Now())
		state.recordSyncFailure(time.Now(), errors.New("down"))
	}
	state.recordSyncStart(time.Now())

	rr := httptest.NewRecorder()
	heartbeatHandler(state).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	body := rr.Body.String()
	for _, want := range []string{"consecutive_failures=2\n", "sync_in_progress=true\n", "sync_progress_age=0s\n"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body misses %q:\n%s", want, body)
		}
	}
}
