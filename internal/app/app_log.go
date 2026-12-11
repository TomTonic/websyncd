package app

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// reporter is implemented by errors that carry a multi-line diagnostic,
// such as *syncer.OutputAccessError. The first line repeats Error().
type reporter interface {
	Report() []string
}

// syncLog writes the log lines meant for operators: one sentence per sync
// that says what happened to which file, and for a failure the details and
// advice only the first time the same error occurs.
//
// Its methods are called only from the sync loop goroutine.
type syncLog struct {
	info       *log.Logger
	host       string // host of RESOURCE_URL, named in "downloaded ... from <host>"
	outputPath string
	polls      *pollSchedule // nil if unknown
	now        func() time.Time

	lastErr      string    // error of the current failure streak
	failures     int       // failed attempts in the current streak
	failingSince time.Time // first failure of the current streak
}

// newSyncLog returns a syncLog for the configured resource and output.
func newSyncLog(info *log.Logger, resourceURL, outputPath string, polls *pollSchedule) *syncLog {
	host := resourceURL
	if u, err := url.Parse(resourceURL); err == nil && u.Host != "" {
		host = u.Host
	}
	return &syncLog{info: info, host: host, outputPath: outputPath, polls: polls, now: time.Now}
}

// checkLabel names a sync for the log by what started it; attempt is the
// number of the retry when source is "retry".
func checkLabel(source string, attempt int) string {
	switch source {
	case "startup":
		return "Startup check"
	case "poll":
		return "Scheduled check"
	case "webhook":
		return "Check requested by webhook"
	case "sse":
		return "Check triggered by event stream"
	case "retry":
		return fmt.Sprintf("Retry %d", attempt)
	default:
		return "Check (" + source + ")"
	}
}

// succeeded logs a successful sync, ends a failure streak and names the
// next scheduled check.
func (l *syncLog) succeeded(label string, elapsed time.Duration, r *syncer.SyncReport) {
	msg := label + ": " + l.describeOutcome(elapsed, r)
	if l.failures > 0 {
		msg += fmt.Sprintf(" Recovered after %d failed %s over %s.",
			l.failures, plural(l.failures, "attempt", "attempts"), format.Duration(l.now().Sub(l.failingSince)))
		l.failures, l.lastErr = 0, ""
	}
	l.info.Print(msg + l.nextCheck())
}

// failed logs a failed sync and when it will be retried. The error and its
// details are logged in full only when they differ from the previous
// failure; a repetition gets one short line.
func (l *syncLog) failed(label string, err error, retryIn time.Duration) {
	text := err.Error()
	if l.failures == 0 {
		l.failingSince = l.now()
	}
	l.failures++
	if text == l.lastErr {
		l.info.Printf("%s failed again with the same error. Next attempt in %s.", label, format.Duration(retryIn))
		return
	}
	l.lastErr = text
	l.info.Printf("%s failed: %s. Next attempt in %s.", label, text, format.Duration(retryIn))
	l.details(err)
}

// fatal logs an error that stops the daemon, with its details.
func (l *syncLog) fatal(err error) {
	l.info.Printf("Cannot start: %s.", err)
	l.details(err)
}

// details logs the diagnostic lines of err below its summary, if it has any.
func (l *syncLog) details(err error) {
	var r reporter
	if !errors.As(err, &r) {
		return
	}
	lines := r.Report()
	for _, line := range lines[min(1, len(lines)):] {
		l.info.Print(line)
	}
}

// describeOutcome says in one sentence what the sync did with the file.
func (l *syncLog) describeOutcome(elapsed time.Duration, r *syncer.SyncReport) string {
	proto := shortProtocol(r.Protocol)
	if !r.DownloadPerformed {
		return fmt.Sprintf("the server reports no change since the last download (%s, %s); kept %s.",
			proto, format.Duration(elapsed), l.outputPath)
	}
	downloaded := fmt.Sprintf("downloaded %s from %s in %s (%s)",
		format.Bytes(r.TransferBytes), l.host, format.Duration(elapsed), proto)
	switch {
	case !r.LocalReplacePerformed:
		return fmt.Sprintf("%s; the content is identical to %s, so the file was left unchanged.", downloaded, l.outputPath)
	case r.PreviousFileSize < 0:
		return fmt.Sprintf("%s and created %s.", downloaded, l.outputPath)
	default:
		return fmt.Sprintf("%s and replaced %s (previous version: %s, change: %s).",
			downloaded, l.outputPath, format.Bytes(r.PreviousFileSize), format.BytesSigned(r.SizeDeltaBytes))
	}
}

// nextCheck returns " Next scheduled check in 3h (at 17:54:16)." or "" if
// the schedule is unknown.
func (l *syncLog) nextCheck() string {
	if l.polls == nil {
		return ""
	}
	next := l.polls.next()
	if next.IsZero() {
		return ""
	}
	now := l.now()
	return fmt.Sprintf(" Next scheduled check in %s (at %s).", format.Duration(next.Sub(now)), clock(next, now))
}

// clock renders t as a time of day, with the date if t is not on the same
// day as now.
func clock(t, now time.Time) string {
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04:05")
	}
	return t.Format("2006-01-02 15:04:05")
}

// shortProtocol reduces a protocol label such as "HTTP/2.0 with TLS 1.3"
// or "HTTP/3 (QUIC) with TLS 1.3" to "HTTP/2" or "HTTP/3".
func shortProtocol(p string) string {
	p, _, _ = strings.Cut(p, " ")
	if p == "HTTP/2.0" {
		p = "HTTP/2"
	}
	if p == "" || p == "unknown" {
		return "HTTP"
	}
	return p
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// pollSchedule records when the next scheduled check is due, so the log
// can name it; the poll goroutine writes it, the sync loop reads it.
type pollSchedule struct {
	at atomic.Int64 // unix nanoseconds; 0 means unknown
}

func (p *pollSchedule) set(t time.Time) { p.at.Store(t.UnixNano()) }

func (p *pollSchedule) next() time.Time {
	if ns := p.at.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}
