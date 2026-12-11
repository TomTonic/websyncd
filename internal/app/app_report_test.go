package app

import (
	"log"
	"strings"
	"testing"
	"time"

	"github.com/TomTonic/websyncd/internal/syncer"
)

// TestLogSyncReportDownloadPerformed verifies that the sync report logger
// correctly formats download summary logs with protocol, bytes, and rate.
//
// This test covers the logSyncReport function in the app package, which
// produces human-readable operational logs for successful downloads.
//
// It constructs a SyncReport with download performed and asserts the log
// message contains all key metrics.
func TestLogSyncReportDownloadPerformed(t *testing.T) {
	var logged []string
	testLogger := log.New(&testLogWriter{lines: &logged}, "", 0)

	report := &syncer.SyncReport{
		DownloadPerformed:       true,
		DownloadDecision:        "HEAD indicates possible resource change",
		Protocol:                "HTTP/2.0 with TLS 1.3",
		TransferBytes:           2048,
		TransferDuration:        1 * time.Second,
		TransferRateBytesPerSec: 2048,
		PreviousFileSize:        1024,
		NewFileSize:             2048,
		SizeDeltaBytes:          1024,
	}

	logSyncReport(testLogger, "poll", 2*time.Second, report)

	joined := strings.Join(logged, "\n")
	for _, want := range []string{
		"sync download:",
		"poll",
		"HTTP/2.0 with TLS 1.3",
		"2.0 KiB",
		"2.0 KiB/s",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("log missing %q, got:\n%s", want, joined)
		}
	}
}

// TestLogSyncReportDownloadSkipped verifies that the sync report logger
// correctly formats skip logs when no new download was required.
//
// This test covers the logSyncReport function in the app package for the
// case where the resource was already up-to-date.
//
// It constructs a SyncReport with DownloadPerformed=false and asserts the log
// indicates "skipped" and includes the reason.
func TestLogSyncReportDownloadSkipped(t *testing.T) {
	var logged []string
	testLogger := log.New(&testLogWriter{lines: &logged}, "", 0)

	report := &syncer.SyncReport{
		DownloadPerformed:  false,
		DownloadSkipReason: "HEAD ETag matches previous sync",
		Protocol:           "HTTP/2.0 with TLS 1.3",
		PreviousFileSize:   1024,
		NewFileSize:        1024,
		SizeDeltaBytes:     0,
	}

	logSyncReport(testLogger, "webhook", 100*time.Millisecond, report)

	joined := strings.Join(logged, "\n")
	for _, want := range []string{
		"sync download skipped:",
		"webhook",
		"skipped",
		"HEAD ETag matches",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("log missing %q, got:\n%s", want, joined)
		}
	}
}

// TestLogSyncReportFileReplaced verifies that the sync report logger correctly
// formats file replacement logs with size deltas and freshness information.
//
// This test covers the logSyncReport function in the app package for the case
// where the downloaded content was different from the local file.
//
// It constructs a SyncReport with LocalReplacePerformed=true and FreshnessKnown=true,
// and asserts the log includes size change and freshness information.
func TestLogSyncReportFileReplaced(t *testing.T) {
	var logged []string
	testLogger := log.New(&testLogWriter{lines: &logged}, "", 0)

	now := time.Now()
	report := &syncer.SyncReport{
		DownloadPerformed:       true,
		LocalReplacePerformed:   true,
		Protocol:                "HTTP/3 (QUIC) with TLS 1.3",
		TransferBytes:           512,
		TransferDuration:        500 * time.Millisecond,
		TransferRateBytesPerSec: 1024,
		PreviousFileSize:        1024,
		NewFileSize:             512,
		SizeDeltaBytes:          -512,
		RemoteLastModified:      now.Add(-1 * time.Hour),
		FreshnessKnown:          true,
		FreshnessDelta:          -1 * time.Hour,
	}

	logSyncReport(testLogger, "sse", 1500*time.Millisecond, report)

	joined := strings.Join(logged, "\n")
	for _, want := range []string{
		"sync file result:",
		"action=replaced",
		"new content differs",
		"-512",
		"older",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("log missing %q, got:\n%s", want, joined)
		}
	}
}

// TestLogSyncReportFileSkipped verifies that the sync report logger correctly
// formats file-skip logs when the downloaded content was identical to the
// existing local file.
//
// This test covers the logSyncReport function in the app package for the
// case where no file replacement was needed.
//
// It constructs a SyncReport with DownloadPerformed=true but LocalReplacePerformed=false,
// and asserts the log indicates "skipped" with the reason.
func TestLogSyncReportFileSkipped(t *testing.T) {
	var logged []string
	testLogger := log.New(&testLogWriter{lines: &logged}, "", 0)

	report := &syncer.SyncReport{
		DownloadPerformed:       true,
		LocalReplacePerformed:   false,
		LocalReplaceSkipReason:  "downloaded content is identical to local file",
		Protocol:                "HTTP/1.1 with TLS 1.2",
		TransferBytes:           1024,
		TransferDuration:        100 * time.Millisecond,
		TransferRateBytesPerSec: 10240,
		PreviousFileSize:        1024,
		NewFileSize:             1024,
		SizeDeltaBytes:          0,
		FreshnessKnown:          false,
	}

	logSyncReport(testLogger, "startup", 150*time.Millisecond, report)

	joined := strings.Join(logged, "\n")
	for _, want := range []string{
		"sync file result:",
		"action=skipped",
		"identical",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("log missing %q, got:\n%s", want, joined)
		}
	}
}

// testLogWriter captures log lines for test assertions.
type testLogWriter struct {
	lines *[]string
}

func (w *testLogWriter) Write(p []byte) (int, error) {
	*w.lines = append(*w.lines, string(p))
	return len(p), nil
}
