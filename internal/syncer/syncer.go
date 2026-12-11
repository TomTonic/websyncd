// Package syncer downloads a remote resource to a local file using conditional
// HTTP requests (ETag / Last-Modified) to avoid redundant transfers.
package syncer

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
	"github.com/TomTonic/websyncd/internal/httpclient"
	"github.com/TomTonic/websyncd/internal/redact"
)

// HTTPDoer is the minimal HTTP interface required by Syncer. *http.Client and
// httpclient.Doer both satisfy this interface.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Syncer downloads a remote resource to a local file, using HTTP conditional
// requests (ETag / Last-Modified) to avoid redundant transfers.
//
// Client must be set before calling Sync; all other fields are optional.
// Resource is the URL of the remote resource. OutputPath is the absolute path
// where the downloaded content is written atomically.
//
// A single Syncer instance should be reused across calls so that it can
// accumulate cache validators between syncs.
type Syncer struct {
	// Client performs the HTTP requests; required.
	Client HTTPDoer
	// Resource is the URL to sync (RESOURCE_URL).
	Resource string
	// OutputPath is the local file to keep in sync (OUTPUT_PATH).
	OutputPath string
	// Logf receives diagnostic log lines; nil disables logging.
	Logf func(format string, args ...any)
	// ProgressLogInterval is the interval of download progress log lines
	// (DOWNLOAD_PROGRESS_INTERVAL); <= 0 means 5s.
	ProgressLogInterval time.Duration
	// MaxDownloadBytes limits the body size (MAX_DOWNLOAD_BYTES); 0 means no
	// limit.
	MaxDownloadBytes int64
	// OutputFileAttributesSet reports whether OUTPUT_FILE_ATTRIBUTES was
	// given; only then are OutputFileMode, OutputFileUID and OutputFileGID
	// applied to the file and to created parent directories.
	OutputFileAttributesSet bool
	OutputFileMode          os.FileMode
	OutputFileUID           int
	OutputFileGID           int
	// Progress, if set, is called whenever a running sync makes progress:
	// DNS, connection and TLS steps, a request written, response headers
	// received, body data read, and the final file operations. It is called
	// from the syncing goroutine and must be cheap. app uses it to detect
	// hung syncs for the liveness probe.
	Progress func()
	// InContainer selects container-specific advice (host paths, the
	// container user) in the diagnostics of a failed output check
	// (WEBSYNCD_IN_CONTAINER, set by the image).
	InContainer bool

	etag         string
	lastModified string
}

// SyncReport describes what happened during a sync attempt.
//
// It is intended for operational logging and troubleshooting so callers can
// explain why downloads or local file replacements were performed or skipped.
type SyncReport struct {
	DownloadPerformed       bool
	DownloadSkipReason      string
	DownloadDecision        string
	LocalReplacePerformed   bool
	LocalReplaceSkipReason  string
	Protocol                string
	TransferBytes           int64
	TransferDuration        time.Duration
	TransferRateBytesPerSec float64
	PreviousFileSize        int64
	NewFileSize             int64
	SizeDeltaBytes          int64
	RemoteLastModifiedRaw   string
	RemoteLastModified      time.Time
	FreshnessDelta          time.Duration
	FreshnessKnown          bool
}

// Sync fetches the remote resource and writes it atomically to OutputPath if the
// content has changed since the last successful sync.
//
// ctx controls the request lifetime; cancellation aborts in-flight HTTP calls
// and any partial write, leaving the existing OutputPath intact.
//
// Every call starts with a HEAD request. After a successful download the
// Syncer remembers the ETag and Last-Modified validators, and later HEAD
// requests carry them as If-None-Match / If-Modified-Since. If the HEAD
// response is 304 Not Modified or its validators match the remembered ones,
// the sync ends after this single HEAD round-trip without any file I/O.
// Otherwise (changed resource, unknown validators, or HEAD not supported or
// failing) an unconditional GET downloads the body. The GET is never
// conditional, so a resource whose HEAD looks changed is always fetched
// completely; an identical download does not replace the local file.
//
// Validators are kept in memory only: after a restart the first sync always
// downloads (but does not replace an identical file).
//
// The HEAD request asks for the same content encoding (gzip) as the GET, so
// servers that give each encoding its own ETag report matching validators.
//
// Before any request, Sync runs CheckOutput: if the output file could not be
// written, it returns that *OutputAccessError without contacting the server.
//
// Returns nil on success (including when the resource is unchanged). Returns an
// error if the output check fails, the HTTP request fails, the server returns a non-2xx status for
// GET, or the atomic write fails. Use SyncWithReport to learn what happened.
func (s *Syncer) Sync(ctx context.Context) error {
	_, err := s.SyncWithReport(ctx)
	return err
}

// SyncWithReport performs one sync exactly like Sync and additionally
// returns a SyncReport describing the decisions taken.
//
// ctx controls the HTTP requests and the body transfer; cancelling it aborts
// the sync and removes the temporary file, leaving OutputPath untouched.
//
// The report explains why a download ran or was skipped (DownloadDecision,
// DownloadSkipReason), whether and why the local file was replaced
// (LocalReplacePerformed, LocalReplaceSkipReason), the protocol used,
// transfer metrics, and size and freshness deltas against the previous
// file. It is filled as far as the sync got, so it is meaningful for logging
// even when an error is returned (for example the bytes transferred before a
// download failed).
//
// Returns the report and nil on success, or the partial report and an error.
//
// The app package calls SyncWithReport for every trigger and logs the report
// via logSyncReport; Sync is the convenience form for callers that need no
// details.
func (s *Syncer) SyncWithReport(ctx context.Context) (SyncReport, error) {
	report := SyncReport{PreviousFileSize: -1, NewFileSize: -1}
	var previousModTime time.Time
	if st, statErr := os.Stat(s.OutputPath); statErr == nil {
		report.PreviousFileSize = st.Size()
		previousModTime = st.ModTime()
	}

	if s.Client == nil {
		return report, fmt.Errorf("http client is required")
	}
	// Make no request at all when the result could not be stored.
	if err := s.CheckOutput(); err != nil {
		return report, err
	}
	ctx = s.withProgressTrace(ctx)

	headResp, needGET, decision, err := s.head(ctx)
	if err == nil && headResp != nil {
		defer func() { _ = headResp.Body.Close() }()
		report.Protocol = responseProtocol(headResp)
		s.logf("sync HEAD response: status=%s protocol=%s decision=%q", headResp.Status, report.Protocol, decision)
	}
	report.DownloadDecision = decision
	if err != nil {
		report.DownloadDecision = fmt.Sprintf("HEAD failed (%v), falling back to GET", err)
		s.logf("sync HEAD failed: error=%v fallback=GET", err)
		needGET = true
	}
	if !needGET {
		report.DownloadPerformed = false
		report.DownloadSkipReason = decision
		if report.PreviousFileSize >= 0 {
			report.NewFileSize = report.PreviousFileSize
			report.SizeDeltaBytes = 0
		}
		s.logf("sync download skipped after HEAD: reason=%q protocol=%s", decision, report.Protocol)
		return report, nil
	}

	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Resource, nil)
	if err != nil {
		return report, err
	}
	getResp, err := s.Client.Do(getReq)
	if err != nil {
		return report, err
	}
	defer func() { _ = getResp.Body.Close() }()
	report.Protocol = responseProtocol(getResp)
	s.logf("sync GET response: status=%s protocol=%s", getResp.Status, report.Protocol)
	if getResp.StatusCode == http.StatusNotModified {
		report.DownloadPerformed = false
		report.DownloadSkipReason = "GET returned 304 Not Modified"
		if report.PreviousFileSize >= 0 {
			report.NewFileSize = report.PreviousFileSize
			report.SizeDeltaBytes = 0
		}
		s.logf("sync download skipped after GET: reason=%q protocol=%s", report.DownloadSkipReason, report.Protocol)
		return report, nil
	}
	if getResp.StatusCode < 200 || getResp.StatusCode >= 300 {
		err = &StatusError{
			Method:     http.MethodGet,
			URL:        redact.URL(s.Resource),
			StatusCode: getResp.StatusCode,
			Status:     getResp.Status,
			RetryAfter: httpclient.RetryAfter(getResp.Header.Get("Retry-After"), time.Now()),
		}
		s.logf("sync GET failed before body transfer: protocol=%s error=%v", report.Protocol, err)
		return report, err
	}

	writeResult, err := s.writeAtomically(getResp.Body)
	report.TransferBytes = writeResult.TransferredBytes
	report.TransferDuration = writeResult.TransferDuration
	if writeResult.TransferDuration > 0 {
		report.TransferRateBytesPerSec = float64(writeResult.TransferredBytes) / writeResult.TransferDuration.Seconds()
	}
	if err != nil {
		s.logf(
			"sync download failed: protocol=%s transferred=%s duration=%s avg_rate=%s error=%v",
			report.Protocol,
			format.Bytes(report.TransferBytes),
			report.TransferDuration.Truncate(time.Millisecond),
			format.Rate(report.TransferRateBytesPerSec),
			err,
		)
		return report, err
	}
	report.DownloadPerformed = true
	report.LocalReplacePerformed = writeResult.Replaced
	report.LocalReplaceSkipReason = writeResult.ReplaceSkipReason
	report.NewFileSize = writeResult.NewFileSize
	s.logf(
		"sync download completed: protocol=%s transferred=%s duration=%s avg_rate=%s",
		report.Protocol,
		format.Bytes(report.TransferBytes),
		report.TransferDuration.Truncate(time.Millisecond),
		format.Rate(report.TransferRateBytesPerSec),
	)
	if report.PreviousFileSize >= 0 {
		report.SizeDeltaBytes = writeResult.NewFileSize - report.PreviousFileSize
	} else {
		report.SizeDeltaBytes = writeResult.NewFileSize
	}
	s.etag = strings.TrimSpace(getResp.Header.Get("ETag"))
	s.lastModified = strings.TrimSpace(getResp.Header.Get("Last-Modified"))
	report.RemoteLastModifiedRaw = s.lastModified
	if report.RemoteLastModifiedRaw != "" {
		if parsed, parseErr := http.ParseTime(report.RemoteLastModifiedRaw); parseErr == nil {
			report.RemoteLastModified = parsed
			if !previousModTime.IsZero() {
				report.FreshnessKnown = true
				report.FreshnessDelta = parsed.Sub(previousModTime)
			}
		}
	}

	return report, nil
}

func (s *Syncer) head(ctx context.Context) (resp *http.Response, needGet bool, reason string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, s.Resource, nil)
	if err != nil {
		return nil, false, "failed to build HEAD request", err
	}
	// The transport asks for gzip on GET but not on HEAD. Servers such as
	// raw.githubusercontent.com give the gzip variant a different ETag, so
	// without this header the HEAD validators never match the remembered
	// GET validators and every sync downloads the full body again. HEAD has
	// no body, so the header costs nothing.
	req.Header.Set("Accept-Encoding", "gzip")
	if s.etag != "" {
		req.Header.Set("If-None-Match", s.etag)
	}
	if s.lastModified != "" {
		req.Header.Set("If-Modified-Since", s.lastModified)
	}

	resp, err = s.Client.Do(req)
	if err != nil {
		return nil, false, "HEAD request failed", err
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		return resp, true, "server does not support HEAD, using GET", nil
	}
	if resp.StatusCode == http.StatusNotModified {
		return resp, false, "HEAD returned 304 Not Modified", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp, true, fmt.Sprintf("HEAD returned %s, using GET", resp.Status), nil
	}

	headETag := strings.TrimSpace(resp.Header.Get("ETag"))
	headLM := strings.TrimSpace(resp.Header.Get("Last-Modified"))

	if s.etag != "" && headETag != "" && s.etag == headETag {
		return resp, false, "HEAD ETag matches previous sync", nil
	}
	if s.lastModified != "" && headLM != "" && s.lastModified == headLM {
		return resp, false, "HEAD Last-Modified matches previous sync", nil
	}

	return resp, true, "HEAD indicates possible resource change, downloading", nil
}

// progress reports progress to s.Progress, if set.
func (s *Syncer) progress() {
	if s.Progress != nil {
		s.Progress()
	}
}

// withProgressTrace attaches an httptrace hook that reports every protocol
// step (for every redirect hop) as progress.
func (s *Syncer) withProgressTrace(ctx context.Context) context.Context {
	if s.Progress == nil {
		return ctx
	}
	step := func() { s.progress() }
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSDone:              func(httptrace.DNSDoneInfo) { step() },
		ConnectDone:          func(string, string, error) { step() },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { step() },
		GotConn:              func(httptrace.GotConnInfo) { step() },
		WroteRequest:         func(httptrace.WroteRequestInfo) { step() },
		GotFirstResponseByte: step,
	})
}

func (s *Syncer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func responseProtocol(resp *http.Response) string {
	if resp == nil {
		return "unknown"
	}

	// Prefer numeric proto version when available (e.g. HTTP/2.0).
	var protoLabel string
	switch {
	case resp.ProtoMajor > 0 && resp.ProtoMajor == 3:
		protoLabel = "HTTP/3"
	case resp.ProtoMajor > 0:
		protoLabel = fmt.Sprintf("HTTP/%d.%d", resp.ProtoMajor, resp.ProtoMinor)
	case resp.Proto != "":
		protoLabel = resp.Proto
	default:
		protoLabel = "HTTP"
	}

	// If TLS was negotiated, append a human-friendly TLS version.
	if resp.TLS != nil {
		tlsLabel := "TLS"
		switch resp.TLS.Version {
		case tls.VersionTLS13:
			tlsLabel = "TLS 1.3"
		case tls.VersionTLS12:
			tlsLabel = "TLS 1.2"
		case tls.VersionTLS11:
			tlsLabel = "TLS 1.1"
		case tls.VersionTLS10:
			tlsLabel = "TLS 1.0"
		}
		if resp.ProtoMajor == 3 {
			return fmt.Sprintf("%s (QUIC) with %s", protoLabel, tlsLabel)
		}
		return fmt.Sprintf("%s with %s", protoLabel, tlsLabel)
	}

	return protoLabel
}
