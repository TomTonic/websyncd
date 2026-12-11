package syncer

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type stubDoer struct {
	fn func(*http.Request) (*http.Response, error)
}

func (s *stubDoer) Do(req *http.Request) (*http.Response, error) {
	resp, err := s.fn(req)
	if resp != nil && resp.Request == nil {
		resp.Request = req
	}
	return resp, err
}

func makeResp(code int, headers map[string]string, body string) *http.Response {
	r := &http.Response{
		StatusCode: code,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(body)),
		Status:     http.StatusText(code),
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// TestSync_ClientRequired verifies Sync returns an error when no HTTP client is configured.
//
// This test covers the Sync precondition that requires a non-nil HTTP client.
// It constructs a Syncer with a nil Client and asserts Sync returns an error.
func TestSync_ClientRequired(t *testing.T) {
	s := &Syncer{Client: nil, Resource: "https://example.invalid/res", OutputPath: filepath.Join(t.TempDir(), "out")}
	if err := s.Sync(context.Background()); err == nil {
		t.Fatalf("Sync() succeeded without client, want error")
	}
}

// TestHeadBehaviors exercises head response handling across common server responses.
//
// This test covers the head() decision logic for 405/304/2xx/4xx responses and cache validator matching.
// It asserts that the returned needGET boolean matches the expected behavior for each case.
func TestHeadBehaviors(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		hdrs     map[string]string
		setETag  string
		setLM    string
		wantNeed bool
	}{
		{"methodNotAllowed", http.StatusMethodNotAllowed, nil, "", "", true},
		{"notModified", http.StatusNotModified, nil, "", "", false},
		{"badStatus", http.StatusBadRequest, nil, "", "", true},
		{"etagMatch", http.StatusOK, map[string]string{"ETag": "a1"}, "a1", "", false},
		{"lastModifiedMatch", http.StatusOK, map[string]string{"Last-Modified": "tm"}, "", "tm", false},
		{"noMatch", http.StatusOK, map[string]string{"ETag": "x", "Last-Modified": "y"}, "a", "b", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Syncer{
				Client: &stubDoer{fn: func(_ *http.Request) (*http.Response, error) {
					return makeResp(tc.code, tc.hdrs, ""), nil
				}},
				Resource: filepath.Join(t.TempDir(), "unused"),
			}
			s.etag = tc.setETag
			s.lastModified = tc.setLM
			resp, need, _, err := s.head(context.Background())
			if err != nil {
				t.Fatalf("head() error = %v", err)
			}
			if resp != nil {
				_ = resp.Body.Close()
			}
			if need != tc.wantNeed {
				t.Fatalf("head() need = %v, want %v (resp=%v)", need, tc.wantNeed, resp)
			}
		})
	}

	t.Run("do error", func(t *testing.T) {
		s := &Syncer{Client: &stubDoer{fn: func(_ *http.Request) (*http.Response, error) {
			return nil, errors.New("network")
		}}, Resource: "https://x"}
		resp, _, _, err := s.head(context.Background())
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("head() succeeded when Do returned error")
		}
	})
}

// TestSyncFlows groups subtests covering Sync behavior for NotModified, successful GET, and GET failure.
//
// This test covers end-to-end Sync flows including how head errors are handled, successful body writes,
// and proper error propagation on non-2xx GET responses.
func TestSyncFlows(t *testing.T) {
	t.Run("GET NotModified", func(t *testing.T) {
		tmp := t.TempDir()
		out := filepath.Join(tmp, "out.txt")
		client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodHead {
				return nil, errors.New("head fail")
			}
			if req.Method == http.MethodGet {
				return makeResp(http.StatusNotModified, nil, ""), nil
			}
			return nil, errors.New("unexpected")
		}}
		s := &Syncer{Client: client, Resource: "https://example.invalid/res", OutputPath: out}
		if err := s.Sync(context.Background()); err != nil {
			t.Fatalf("Sync() error = %v", err)
		}
		if _, err := os.Stat(out); err == nil {
			t.Fatalf("file was created unexpectedly")
		} else if !os.IsNotExist(err) {
			t.Fatalf("unexpected stat error: %v", err)
		}
	})

	t.Run("GET Success writes file and updates validators", func(t *testing.T) {
		tmp := t.TempDir()
		out := filepath.Join(tmp, "out.txt")
		client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodHead {
				return makeResp(http.StatusMethodNotAllowed, nil, ""), nil
			}
			if req.Method == http.MethodGet {
				return makeResp(http.StatusOK, map[string]string{"ETag": "v1", "Last-Modified": "lm"}, "bodycontent"), nil
			}
			return nil, errors.New("unexpected")
		}}
		s := &Syncer{Client: client, Resource: "https://example.invalid/res", OutputPath: out}
		if err := s.Sync(context.Background()); err != nil {
			t.Fatalf("Sync() error = %v", err)
		}
		b, err := os.ReadFile(out) //nolint:gosec // G304: test reads from t.TempDir()-controlled path
		if err != nil {
			t.Fatalf("ReadFile() error = %v", err)
		}
		if string(b) != "bodycontent" {
			t.Fatalf("file content = %q, want %q", string(b), "bodycontent")
		}
		if s.etag != "v1" {
			t.Fatalf("etag = %q, want %q", s.etag, "v1")
		}
		if s.lastModified != "lm" {
			t.Fatalf("lastModified = %q, want %q", s.lastModified, "lm")
		}
	})

	t.Run("GET Failure returns error", func(t *testing.T) {
		tmp := t.TempDir()
		out := filepath.Join(tmp, "out.txt")
		client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodHead {
				return makeResp(http.StatusMethodNotAllowed, nil, ""), nil
			}
			if req.Method == http.MethodGet {
				return makeResp(http.StatusInternalServerError, nil, ""), nil
			}
			return nil, errors.New("unexpected")
		}}
		s := &Syncer{Client: client, Resource: "https://example.invalid/res", OutputPath: out}
		if err := s.Sync(context.Background()); err == nil {
			t.Fatalf("Sync() succeeded unexpectedly on GET 500")
		}
	})
}

// TestSyncWithReportSkipsLocalReplaceForIdenticalContent verifies that a
// restarted daemon does not replace the local file when downloaded bytes are
// identical to the existing output.
//
// This test covers SyncWithReport's local file comparison path in the syncer
// package.
//
// It pre-creates a local file, forces a GET, returns identical content, and
// asserts that local replacement is skipped with an explanatory reason.
func TestSyncWithReportSkipsLocalReplaceForIdenticalContent(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	if err := os.WriteFile(out, []byte("same-content"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			return makeResp(http.StatusMethodNotAllowed, nil, ""), nil
		}
		if req.Method == http.MethodGet {
			return makeResp(http.StatusOK, map[string]string{"Last-Modified": "Wed, 21 Oct 2015 07:28:00 GMT"}, "same-content"), nil
		}
		return nil, errors.New("unexpected")
	}}

	s := &Syncer{Client: client, Resource: "https://example.invalid/resource", OutputPath: out}
	report, err := s.SyncWithReport(context.Background())
	if err != nil {
		t.Fatalf("SyncWithReport() error = %v", err)
	}
	if !report.DownloadPerformed {
		t.Fatalf("DownloadPerformed = false, want true")
	}
	if report.LocalReplacePerformed {
		t.Fatalf("LocalReplacePerformed = true, want false")
	}
	if report.LocalReplaceSkipReason == "" {
		t.Fatalf("LocalReplaceSkipReason is empty")
	}
}

// TestSyncWithReportIncludesProtocolAndRate verifies SyncWithReport exposes
// protocol and transfer metrics for operational logging.
//
// This test covers protocol labeling and throughput calculation in SyncWithReport.
//
// It performs a successful HEAD+GET flow and asserts protocol, byte count,
// duration and computed rate fields are present.
func TestSyncWithReportIncludesProtocolAndRate(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")

	client := &stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			resp := makeResp(http.StatusMethodNotAllowed, nil, "")
			resp.ProtoMajor = 2
			resp.ProtoMinor = 0
			return resp, nil
		}
		if req.Method == http.MethodGet {
			resp := makeResp(http.StatusOK, map[string]string{"Last-Modified": "Wed, 21 Oct 2015 07:28:00 GMT"}, strings.Repeat("a", 4096))
			resp.ProtoMajor = 2
			resp.ProtoMinor = 0
			return resp, nil
		}
		return nil, errors.New("unexpected")
	}}

	s := &Syncer{Client: client, Resource: "https://example.invalid/resource", OutputPath: out}
	report, err := s.SyncWithReport(context.Background())
	if err != nil {
		t.Fatalf("SyncWithReport() error = %v", err)
	}
	if report.Protocol == "" || !strings.Contains(report.Protocol, "HTTP/") {
		t.Fatalf("Protocol = %q, want HTTP protocol label", report.Protocol)
	}
	if report.TransferBytes <= 0 {
		t.Fatalf("TransferBytes = %d, want > 0", report.TransferBytes)
	}
	if report.TransferDuration <= 0 {
		t.Fatalf("TransferDuration = %s, want > 0", report.TransferDuration)
	}
	if report.TransferRateBytesPerSec <= 0 {
		t.Fatalf("TransferRateBytesPerSec = %f, want > 0", report.TransferRateBytesPerSec)
	}
}

type response struct {
	resp *http.Response
	err  error
}

type fakeClient struct {
	mu       sync.Mutex
	calls    []string
	queue    []response
	headers  []http.Header
	contexts []context.Context
}

func (f *fakeClient) Do(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req.Method)
	f.headers = append(f.headers, req.Header.Clone())
	f.contexts = append(f.contexts, req.Context())
	if len(f.queue) == 0 {
		return nil, errors.New("unexpected request")
	}
	item := f.queue[0]
	f.queue = f.queue[1:]
	return item.resp, item.err
}

// TestSyncSkipsGetWhenHeadReturns304 verifies that an unchanged remote resource
// does not trigger a re-download, avoiding unnecessary bandwidth and file I/O.
//
// This test covers the Sync method in the syncer package.
//
// It queues a single HEAD 304 response and asserts that Sync returns nil after
// only one request, with no GET issued.
func TestSyncSkipsGetWhenHeadReturns304(t *testing.T) {
	// User perspective: no remote change should avoid re-downloading content.
	// System perspective: HEAD 304 means local file is already current.
	// Code perspective: Sync must stop after HEAD and never call GET.
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	fc := &fakeClient{
		queue: []response{{
			resp: &http.Response{
				StatusCode: http.StatusNotModified,
				Body:       io.NopCloser(strings.NewReader("")),
				Header:     make(http.Header),
			},
		}},
	}

	s := &Syncer{Client: fc, Resource: "https://example.invalid/resource", OutputPath: out}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if len(fc.calls) != 1 || fc.calls[0] != http.MethodHead {
		t.Fatalf("expected only HEAD request, got %v", fc.calls)
	}
}

// TestSyncDownloadsWhenHeadChanged verifies that a changed remote resource is
// fetched and written to disk so users always have the latest content.
//
// This test covers the Sync method in the syncer package.
//
// It queues a HEAD 200 (new ETag) followed by GET 200 with body "new-data" and
// asserts that both requests are made and the file contains the expected bytes.
func TestSyncDownloadsWhenHeadChanged(t *testing.T) {
	// User perspective: changed remote content should be downloaded.
	// System perspective: HEAD indicates change, then GET fetches bytes.
	// Code perspective: Sync should issue HEAD then GET and persist body atomically.
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")
	head := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{"v2"}}, Body: io.NopCloser(strings.NewReader(""))}
	get := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{"v2"}}, Body: io.NopCloser(strings.NewReader("new-data"))}
	fc := &fakeClient{queue: []response{{resp: head}, {resp: get}}}

	s := &Syncer{Client: fc, Resource: "https://example.invalid/resource", OutputPath: out}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if got, want := strings.Join(fc.calls, ","), "HEAD,GET"; got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	content, err := os.ReadFile(out) //nolint:gosec // G304: test uses a temp-dir path from t.TempDir
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(content) != "new-data" {
		t.Fatalf("content = %q, want %q", string(content), "new-data")
	}
}

// TestHeadUsesConditionalHeaders verifies that repeated syncs send HTTP cache
// validators so that an unchanged resource requires only one round-trip.
//
// This test covers the conditional-request logic in the Sync method of the
// syncer package.
//
// It performs two syncs: the first fetches real content, the second sends
// If-None-Match and If-Modified-Since headers taken from the first response,
// and asserts those headers are present on the second HEAD request.
func TestHeadUsesConditionalHeaders(t *testing.T) {
	// User perspective: repeat sync should use cache validators.
	// System perspective: previous ETag/Last-Modified become HEAD conditionals.
	// Code perspective: If-None-Match and If-Modified-Since headers must be set.
	dir := t.TempDir()
	out := filepath.Join(dir, "state.txt")

	firstHead := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{"v1"}, "Last-Modified": []string{"Wed, 21 Oct 2015 07:28:00 GMT"}}, Body: io.NopCloser(strings.NewReader(""))}
	firstGet := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": []string{"v1"}, "Last-Modified": []string{"Wed, 21 Oct 2015 07:28:00 GMT"}}, Body: io.NopCloser(strings.NewReader("abc"))}
	secondHead := &http.Response{StatusCode: http.StatusNotModified, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
	fc := &fakeClient{queue: []response{{resp: firstHead}, {resp: firstGet}, {resp: secondHead}}}

	s := &Syncer{Client: fc, Resource: "https://example.invalid/resource", OutputPath: out}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("first Sync() error = %v", err)
	}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("second Sync() error = %v", err)
	}

	if got := fc.headers[2].Get("If-None-Match"); got != "v1" {
		t.Fatalf("If-None-Match = %q, want %q", got, "v1")
	}
	if got := fc.headers[2].Get("If-Modified-Since"); got != "Wed, 21 Oct 2015 07:28:00 GMT" {
		t.Fatalf("If-Modified-Since = %q", got)
	}
}

// TestSyncReportsProgress verifies that a running sync keeps signalling
// progress through all phases, so the daemon's liveness probe can tell a
// slow but working sync from a hung one.
//
// This test covers the Progress hook of the syncer package with a real HTTP
// server (connection, request, response and body phases).
//
// It downloads a body in several chunks and asserts that Progress was called
// for the protocol steps and for the body.
func TestSyncReportsProgress(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			return
		}
		for i := 0; i < 4; i++ {
			_, _ = io.WriteString(w, strings.Repeat("x", 40*1024))
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()

	calls := 0
	s := &Syncer{
		Client:     srv.Client(),
		Resource:   srv.URL,
		OutputPath: filepath.Join(t.TempDir(), "out"),
		Progress:   func() { calls++ },
	}
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	// HEAD and GET each: connect/conn/write/first byte; plus body reads and
	// the final file steps.
	if calls < 10 {
		t.Fatalf("Progress called %d times, want at least 10", calls)
	}
}

// TestSyncSkipsDownloadWhenServerVariesETagByEncoding verifies that an
// unchanged resource is not downloaded again on every poll when the server
// gives compressed and uncompressed responses different ETags, as
// raw.githubusercontent.com does.
//
// This test covers the HEAD request of the syncer package with a real HTTP
// client, whose transport asks for gzip on GET but not on HEAD.
//
// The server returns ETag W/"gz" when the request accepts gzip and "plain"
// otherwise, and answers 304 when If-None-Match matches. The test syncs
// twice and asserts that the second sync ends after the HEAD with 304.
func TestSyncSkipsDownloadWhenServerVariesETagByEncoding(t *testing.T) {
	var gets int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag := `"plain"`
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			etag = `W/"gz"`
		}
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.Method == http.MethodGet {
			gets++
			_, _ = io.WriteString(w, "content")
		}
	}))
	defer srv.Close()

	s := &Syncer{Client: srv.Client(), Resource: srv.URL, OutputPath: filepath.Join(t.TempDir(), "out.txt")}
	if _, err := s.SyncWithReport(t.Context()); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	report, err := s.SyncWithReport(t.Context())
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}
	if gets != 1 || report.DownloadPerformed || report.DownloadSkipReason != "HEAD returned 304 Not Modified" {
		t.Fatalf("second sync: gets = %d, report = %+v; want a single GET and a HEAD 304", gets, report)
	}
}

// TestSyncReportsTypedErrors verifies that a failed download tells the
// caller why in a form it can act on: the HTTP status with the delay a
// server asked for, or that the response exceeded the size limit.
//
// This test covers StatusError and TooLargeError of the syncer package.
//
// It syncs against a server answering 429 with Retry-After and one sending
// a body over MAX_DOWNLOAD_BYTES, and checks the returned error types.
func TestSyncReportsTypedErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/busy" {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	}))
	defer srv.Close()

	s := &Syncer{Client: srv.Client(), Resource: srv.URL + "/busy?token=secret", OutputPath: filepath.Join(t.TempDir(), "a.txt")}
	_, err := s.SyncWithReport(t.Context())
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != 429 || se.RetryAfter != 45*time.Second || strings.Contains(se.Error(), "secret") {
		t.Fatalf("error = %#v, want a redacted StatusError 429 with RetryAfter 45s", err)
	}

	s = &Syncer{Client: srv.Client(), Resource: srv.URL + "/big", OutputPath: filepath.Join(t.TempDir(), "b.txt"), MaxDownloadBytes: 10}
	_, err = s.SyncWithReport(t.Context())
	var tl *TooLargeError
	if !errors.As(err, &tl) || tl.Limit != 10 || err.Error() != "response body exceeds maximum download size 10 B" {
		t.Fatalf("error = %v, want TooLargeError with limit 10", err)
	}
}
