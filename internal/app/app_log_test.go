package app

import (
	"bytes"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/syncer"
)

// reportErr is an error with a multi-line diagnostic, like
// syncer.OutputAccessError.
type reportErr struct{}

func (reportErr) Error() string { return "cannot create files in /data: permission denied" }

func (reportErr) Report() []string {
	return []string{"cannot create files in /data: permission denied", "  running as: uid=1", "  see manual"}
}

// newTestSyncLog returns a syncLog writing to buf with a fixed clock and a
// next scheduled check three hours after it.
func newTestSyncLog(buf *bytes.Buffer) *syncLog {
	now := time.Date(2026, 12, 11, 14, 54, 16, 0, time.Local)
	polls := &pollSchedule{}
	polls.set(now.Add(3 * time.Hour))
	l := newSyncLog(log.New(buf, "", 0), "https://user:pw@raw.example.com/hosts?token=x", "/data/hosts.txt", polls)
	l.now = func() time.Time { return now }
	return l
}

// TestSyncLogDescribesEachSyncInOneSentence verifies that an operator who
// did not write websyncd can read from a single log line what a sync did:
// what started it, whether the server had something new, what happened to
// which file, and when the next scheduled check runs.
//
// This test covers the one-line sync summary of the app package.
//
// For each kind of result it logs a success and compares the full line.
func TestSyncLogDescribesEachSyncInOneSentence(t *testing.T) {
	cases := []struct {
		name   string
		label  string
		report syncer.SyncReport
		want   string
	}{
		{"unchanged on the server", "Scheduled check",
			syncer.SyncReport{Protocol: "HTTP/2.0 with TLS 1.3"},
			"Scheduled check: the server reports no change since the last download (HTTP/2, 120ms); kept /data/hosts.txt. Next scheduled check in 3h (at 17:54:16)."},
		{"downloaded but identical", "Startup check",
			syncer.SyncReport{DownloadPerformed: true, Protocol: "HTTP/2.0 with TLS 1.3", TransferBytes: 2621440, PreviousFileSize: 2621440},
			"Startup check: downloaded 2.5 MiB from raw.example.com in 120ms (HTTP/2); the content is identical to /data/hosts.txt, so the file was left unchanged. Next scheduled check in 3h (at 17:54:16)."},
		{"downloaded and created", "Startup check",
			syncer.SyncReport{DownloadPerformed: true, LocalReplacePerformed: true, Protocol: "HTTP/1.1", TransferBytes: 512, PreviousFileSize: -1},
			"Startup check: downloaded 512 B from raw.example.com in 120ms (HTTP/1.1) and created /data/hosts.txt. Next scheduled check in 3h (at 17:54:16)."},
		{"downloaded and replaced", "Check requested by webhook",
			syncer.SyncReport{DownloadPerformed: true, LocalReplacePerformed: true, Protocol: "HTTP/3 (QUIC) with TLS 1.3", TransferBytes: 2048, PreviousFileSize: 1024, SizeDeltaBytes: 1024},
			"Check requested by webhook: downloaded 2.0 KiB from raw.example.com in 120ms (HTTP/3) and replaced /data/hosts.txt (previous version: 1.0 KiB, change: +1.0 KiB). Next scheduled check in 3h (at 17:54:16)."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			newTestSyncLog(&buf).succeeded(tc.label, 120*time.Millisecond, &tc.report)
			if got := strings.TrimSpace(buf.String()); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// TestSyncLogShowsAnErrorOnceAndTheRecovery verifies that a failing sync
// does not flood the log: the error and its advice appear once, repeats get
// a short line, a different error is shown in full again, and the eventual
// success says how long the outage lasted.
//
// This test covers the failure handling of the app package's sync log.
//
// It logs two identical failures, a different one and a success, and
// compares the lines.
func TestSyncLogShowsAnErrorOnceAndTheRecovery(t *testing.T) {
	var buf bytes.Buffer
	l := newTestSyncLog(&buf)
	start := l.now()
	l.failed("Startup check", reportErr{}, 5*time.Second)
	l.now = func() time.Time { return start.Add(5 * time.Second) }
	l.failed("Retry 1", reportErr{}, 7600*time.Millisecond)
	l.failed("Retry 2", errors.New("GET https://raw.example.com/hosts failed: 503 Service Unavailable"), 20*time.Second)
	l.now = func() time.Time { return start.Add(38 * time.Second) }
	l.succeeded("Retry 3", 90*time.Millisecond, &syncer.SyncReport{Protocol: "HTTP/2.0"})

	want := []string{
		"Startup check failed: cannot create files in /data: permission denied. Next attempt in 5s.",
		"  running as: uid=1",
		"  see manual",
		"Retry 1 failed again with the same error. Next attempt in 7.6s.",
		"Retry 2 failed: GET https://raw.example.com/hosts failed: 503 Service Unavailable. Next attempt in 20s.",
		"Retry 3: the server reports no change since the last download (HTTP/2, 90ms); kept /data/hosts.txt. Recovered after 3 failed attempts over 38s. Next scheduled check in 2h59m (at 17:54:16).",
	}
	if got := strings.Split(strings.TrimSpace(buf.String()), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestSyncLogFatalExplainsWhyTheDaemonDoesNotStart verifies that a startup
// refusal is logged as a sentence followed by its diagnostic.
//
// This test covers syncLog.fatal in the app package.
//
// It logs an error with a report and one without, and checks the lines.
func TestSyncLogFatalExplainsWhyTheDaemonDoesNotStart(t *testing.T) {
	var buf bytes.Buffer
	l := newTestSyncLog(&buf)
	l.fatal(reportErr{})
	l.fatal(errors.New("plain"))
	want := "Cannot start: cannot create files in /data: permission denied.\n  running as: uid=1\n  see manual\nCannot start: plain.\n"
	if buf.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

// TestSyncLogHelpers verifies the small wording helpers of the sync log:
// labels for each trigger, short protocol names, the clock format and the
// handling of an unknown schedule.
//
// This test covers checkLabel, shortProtocol, clock and nextCheck.
//
// It checks each helper against fixed inputs.
func TestSyncLogHelpers(t *testing.T) {
	labels := map[string]string{
		"startup": "Startup check", "poll": "Scheduled check", "webhook": "Check requested by webhook",
		"sse": "Check triggered by event stream", "retry": "Retry 4", "other": "Check (other)",
	}
	for source, want := range labels {
		if got := checkLabel(source, 4); got != want {
			t.Errorf("checkLabel(%q) = %q, want %q", source, got, want)
		}
	}
	protocols := map[string]string{
		"HTTP/2.0 with TLS 1.3": "HTTP/2", "HTTP/3 (QUIC) with TLS 1.3": "HTTP/3",
		"HTTP/1.1": "HTTP/1.1", "": "HTTP", "unknown": "HTTP",
	}
	for in, want := range protocols {
		if got := shortProtocol(in); got != want {
			t.Errorf("shortProtocol(%q) = %q, want %q", in, got, want)
		}
	}
	now := time.Date(2026, 12, 11, 23, 0, 0, 0, time.Local)
	if got := clock(now.Add(2*time.Hour), now); got != "2026-12-12 01:00:00" {
		t.Errorf("clock(next day) = %q", got)
	}
	l := &syncLog{now: time.Now}
	if got := l.nextCheck(); got != "" {
		t.Errorf("nextCheck without schedule = %q, want empty", got)
	}
	l.polls = &pollSchedule{}
	if got := l.nextCheck(); got != "" {
		t.Errorf("nextCheck with unset schedule = %q, want empty", got)
	}
	if got := newSyncLog(nil, "::bad", "/x", nil).host; got != "::bad" {
		t.Errorf("host of unparsable URL = %q", got)
	}
	if got := effectivePollInterval(7 * time.Second); got != 10*time.Second {
		t.Errorf("effectivePollInterval(7s) = %s, want 10s", got)
	}
	if got := effectivePollInterval(time.Second); got != 5*time.Second {
		t.Errorf("effectivePollInterval(1s) = %s, want 5s", got)
	}
}
