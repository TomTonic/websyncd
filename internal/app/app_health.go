package app

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
)

const (
	// readinessFailureThreshold is the number of consecutive failed syncs
	// after which /readyz reports the resource as unavailable although an
	// earlier sync succeeded.
	readinessFailureThreshold = 3
	// syncStallGrace is added to twice HTTP_TIMEOUT to get the time a
	// running sync may go without progress before /healthz fails.
	syncStallGrace = 10 * time.Second
)

// healthState tracks the daemon's loop heartbeat and sync history for the
// probe endpoints. All methods are safe for concurrent use.
type healthState struct {
	mu sync.RWMutex
	// syncStallAfter is how long a running sync may make no progress before
	// liveness fails; derived from HTTP_TIMEOUT.
	syncStallAfter      time.Duration
	startedAt           time.Time
	lastLoopBeat        time.Time
	lastSyncAt          time.Time
	lastSuccessAt       time.Time
	lastFailureAt       time.Time
	lastError           string
	syncInProgress      bool
	lastProgressAt      time.Time
	consecutiveFailures uint64
	syncTotal           uint64
	syncSuccess         uint64
	syncFailure         uint64
}

// newHealthState creates the state at process start. httpTimeout is
// HTTP_TIMEOUT; a running sync that shows no progress for
// 2×httpTimeout+10s is considered stuck.
func newHealthState(now time.Time, httpTimeout time.Duration) *healthState {
	return &healthState{
		startedAt:      now,
		lastLoopBeat:   now,
		syncStallAfter: 2*httpTimeout + syncStallGrace,
	}
}

func (s *healthState) recordSyncStart(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncTotal++
	s.lastSyncAt = now
	s.syncInProgress = true
	s.lastProgressAt = now
}

// recordProgress notes that the running sync made progress (a protocol
// step completed or body data arrived).
func (s *healthState) recordProgress(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastProgressAt = now
}

func (s *healthState) recordSyncSuccess(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncInProgress = false
	s.syncSuccess++
	s.consecutiveFailures = 0
	s.lastSuccessAt = now
	s.lastError = ""
}

func (s *healthState) recordSyncFailure(now time.Time, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncInProgress = false
	s.syncFailure++
	s.consecutiveFailures++
	s.lastFailureAt = now
	if err != nil {
		s.lastError = err.Error()
	}
}

// recordSyncAborted ends a sync that was interrupted by shutdown without
// counting it as success or failure.
func (s *healthState) recordSyncAborted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncInProgress = false
}

func (s *healthState) recordLoopBeat(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastLoopBeat = now
}

// healthSnapshot is a point-in-time view of health metrics.
type healthSnapshot struct {
	Now                 time.Time
	Uptime              time.Duration
	SyncStallAfter      time.Duration
	LastLoopBeat        time.Time
	LastSyncAt          time.Time
	LastSuccessAt       time.Time
	LastFailureAt       time.Time
	LastError           string
	SyncInProgress      bool
	LastProgressAt      time.Time
	ConsecutiveFailures uint64
	SyncTotal           uint64
	SyncSuccess         uint64
	SyncFailure         uint64
}

func (s *healthState) snapshot(now time.Time) healthSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return healthSnapshot{
		Now:                 now,
		Uptime:              now.Sub(s.startedAt),
		SyncStallAfter:      s.syncStallAfter,
		LastLoopBeat:        s.lastLoopBeat,
		LastSyncAt:          s.lastSyncAt,
		LastSuccessAt:       s.lastSuccessAt,
		LastFailureAt:       s.lastFailureAt,
		LastError:           s.lastError,
		SyncInProgress:      s.syncInProgress,
		LastProgressAt:      s.lastProgressAt,
		ConsecutiveFailures: s.consecutiveFailures,
		SyncTotal:           s.syncTotal,
		SyncSuccess:         s.syncSuccess,
		SyncFailure:         s.syncFailure,
	}
}

// livenessStatus fails if the daemon's internal ticker stopped or if a
// running sync has made no progress for longer than SyncStallAfter. HTTP
// timeouts abort stalled transfers after HTTP_TIMEOUT, so a sync stuck for
// that long indicates a hang that only a restart can fix.
func livenessStatus(s *healthSnapshot) (int, string) {
	if s.LastLoopBeat.IsZero() {
		return http.StatusInternalServerError, "loop_heartbeat_missing"
	}
	if s.Now.Sub(s.LastLoopBeat) > livenessStaleAfter(daemonHeartbeatInterval) {
		return http.StatusInternalServerError, "loop_heartbeat_stalled"
	}
	if s.SyncInProgress && s.SyncStallAfter > 0 && s.Now.Sub(s.LastProgressAt) > s.SyncStallAfter {
		return http.StatusInternalServerError, "sync_stalled"
	}
	return http.StatusOK, ""
}

// readinessStatus reflects recent sync results, independent of uptime:
// 503 before the first sync finished, 500 if no sync ever succeeded or the
// last readinessFailureThreshold syncs failed in a row, 200 otherwise.
func readinessStatus(s *healthSnapshot) (int, string) {
	if s.SyncSuccess == 0 {
		if s.SyncFailure > 0 {
			return http.StatusInternalServerError, "resource_not_accessible"
		}
		return http.StatusServiceUnavailable, "initial_sync_pending"
	}
	if s.ConsecutiveFailures >= readinessFailureThreshold {
		return http.StatusInternalServerError, "resource_recently_unavailable"
	}
	return http.StatusOK, ""
}

func livenessStaleAfter(heartbeatInterval time.Duration) time.Duration {
	if heartbeatInterval <= 0 {
		heartbeatInterval = daemonHeartbeatInterval
	}
	staleAfter := 3*heartbeatInterval + 2*time.Second
	if staleAfter < 10*time.Second {
		return 10 * time.Second
	}
	return staleAfter
}

func heartbeatHandler(state *healthState) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		serveHeartbeatProbe(w, r, state, "liveness")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		serveHeartbeatProbe(w, r, state, "readiness")
	})
	return mux
}

func serveHeartbeatProbe(w http.ResponseWriter, r *http.Request, state *healthState, probe string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	s := state.snapshot(time.Now())
	var statusCode int
	var reason string
	if probe == "liveness" {
		statusCode, reason = livenessStatus(&s)
	} else {
		statusCode, reason = readinessStatus(&s)
	}
	statusText := "ok"
	if statusCode != http.StatusOK {
		statusText = "error"
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(statusCode)
	lines := []string{"status=" + statusText, "probe=" + probe}
	if reason != "" {
		lines = append(lines, "reason="+reason)
	}
	lines = append(lines,
		"loop_beat_age="+format.Age(s.LastLoopBeat, s.Now),
		"last_success_age="+format.Age(s.LastSuccessAt, s.Now),
		"last_failure_age="+format.Age(s.LastFailureAt, s.Now),
		"consecutive_failures="+strconv.FormatUint(s.ConsecutiveFailures, 10),
		"sync_in_progress="+strconv.FormatBool(s.SyncInProgress),
	)
	if s.SyncInProgress {
		lines = append(lines, "sync_progress_age="+format.Age(s.LastProgressAt, s.Now))
	}
	if s.LastError != "" {
		// Sanitise the error string: server-controlled content may contain
		// newlines that would inject fake key=value lines into the response.
		lines = append(lines, "last_error="+strings.NewReplacer("\n", " ", "\r", " ").Replace(s.LastError))
	}
	_, _ = io.WriteString(w, strings.Join(lines, "\n")+"\n")
}
