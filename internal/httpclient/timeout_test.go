package httpclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testTimeout = 200 * time.Millisecond

// trickleHandler sends n chunks with the given gap between them, so the body
// keeps flowing although the whole transfer takes n*gap.
func trickleHandler(n int, gap time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		for i := 0; i < n; i++ {
			_, _ = io.WriteString(w, "chunk\n")
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(gap):
			}
		}
	}
}

// stallHandler sends one chunk and then goes silent until the client leaves.
func stallHandler(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, "first\n")
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func get(ctx context.Context, t *testing.T, client Doer, url string) (string, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// TestTimeoutAllowsLongFlowingDownloads verifies that a large or slow
// download is not aborted merely because it takes longer than HTTP_TIMEOUT,
// as long as data keeps arriving.
//
// This test covers the timeout policy of the httpclient package over a real
// TCP connection.
//
// It downloads a body that trickles in over roughly three times the timeout
// and asserts that the complete body is received without error.
func TestTimeoutAllowsLongFlowingDownloads(t *testing.T) {
	srv := httptest.NewServer(trickleHandler(12, testTimeout/4))
	defer srv.Close()
	client, closeFn := New(testTimeout, false)
	defer func() { _ = closeFn() }()

	body, err := get(context.Background(), t, client, srv.URL)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if got := strings.Count(body, "chunk"); got != 12 {
		t.Fatalf("received %d chunks, want 12", got)
	}
}

// TestTimeoutAbortsStalledBody verifies that a download whose server stops
// sending data is aborted after HTTP_TIMEOUT instead of hanging forever.
//
// This test covers the body stall timeout of the httpclient package.
//
// It asserts that the read fails with an error wrapping ErrTimeout and that
// the error is not reported as context.Canceled, which the daemon would
// interpret as a shutdown.
func TestTimeoutAbortsStalledBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(stallHandler))
	defer srv.Close()
	client, closeFn := New(testTimeout, false)
	defer func() { _ = closeFn() }()

	started := time.Now()
	_, err := get(context.Background(), t, client, srv.URL)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("timeout must not look like a cancellation: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*testTimeout {
		t.Fatalf("stall detected after %s, want about %s", elapsed, testTimeout)
	}
}

// TestTimeoutAbortsSlowResponseHeaders verifies that an upstream that
// accepts the connection but never answers does not block a sync forever.
//
// This test covers the header-phase limit of the httpclient package.
//
// It asserts that the request fails with an error wrapping ErrTimeout.
func TestTimeoutAbortsSlowResponseHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	client, closeFn := New(testTimeout, false)
	defer func() { _ = closeFn() }()

	_, err := get(context.Background(), t, client, srv.URL)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
}

// TestTimeoutKeepsEventStreamsOpen verifies that a Server-Sent Events
// connection is not reset every HTTP_TIMEOUT, so no events are lost between
// reconnects.
//
// This test covers the WithStreaming opt-out of the httpclient package.
//
// It reads a stream that stays silent for longer than the timeout before
// sending its next event and asserts that both events arrive on the same
// connection.
func TestTimeoutKeepsEventStreamsOpen(t *testing.T) {
	srv := httptest.NewServer(trickleHandler(2, 3*testTimeout))
	defer srv.Close()
	client, closeFn := New(testTimeout, false)
	defer func() { _ = closeFn() }()

	body, err := get(WithStreaming(context.Background()), t, client, srv.URL)
	if err != nil {
		t.Fatalf("stream read failed: %v", err)
	}
	if got := strings.Count(body, "chunk"); got != 2 {
		t.Fatalf("received %d events, want 2", got)
	}
}

// TestTimeoutPreservesCallerCancellation verifies that shutting down the
// daemon during a download is still reported as a cancellation and not as an
// upstream timeout.
//
// This test covers the interaction between the caller's context and the
// timeout policy of the httpclient package.
//
// It cancels the request context mid-body and asserts that the error wraps
// context.Canceled and not ErrTimeout.
func TestTimeoutPreservesCallerCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(stallHandler))
	defer srv.Close()
	client, closeFn := New(10*time.Second, false)
	defer func() { _ = closeFn() }()

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(testTimeout/2, cancel)
	_, err := get(ctx, t, client, srv.URL)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want context.Canceled without ErrTimeout", err)
	}
}

// pipeH3 is a fake HTTP/3 transport whose response body is fed by the test.
type pipeH3 struct {
	feed func(w *io.PipeWriter)
}

func (p *pipeH3) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	go func() {
		<-req.Context().Done()
		_ = pw.CloseWithError(req.Context().Err())
	}()
	go p.feed(pw)
	return &http.Response{StatusCode: http.StatusOK, ProtoMajor: 3, Body: pr, Header: http.Header{}}, nil
}

func (p *pipeH3) Close() error { return nil }

func newH3TestClient(feed func(w *io.PipeWriter)) Doer {
	cache := newAltSvcCache()
	cache.store("https://example.test:443", "443", time.Hour)
	return &http.Client{Transport: &timeoutTransport{
		next:    &altSvcTransport{tcp: &stubTransport{fn: func(*http.Request) (*http.Response, error) { return nil, errors.New("tcp not expected") }}, h3: &pipeH3{feed: feed}, cache: cache},
		timeout: testTimeout,
	}}
}

// TestTimeoutAppliesToHTTP3 verifies that the download timeout policy is the
// same whether websyncd talks HTTP/3 or TCP to the upstream.
//
// This test covers the timeout wrapper around the Alt-Svc HTTP/3 transport.
//
// It asserts that a flowing HTTP/3 body longer than the timeout succeeds and
// that a stalled HTTP/3 body fails with ErrTimeout.
func TestTimeoutAppliesToHTTP3(t *testing.T) {
	t.Run("flowing body longer than timeout succeeds", func(t *testing.T) {
		client := newH3TestClient(func(w *io.PipeWriter) {
			for i := 0; i < 8; i++ {
				_, _ = io.WriteString(w, "chunk\n")
				time.Sleep(testTimeout / 4)
			}
			_ = w.Close()
		})
		body, err := get(context.Background(), t, client, "https://example.test/")
		if err != nil || strings.Count(body, "chunk") != 8 {
			t.Fatalf("body=%q err=%v, want 8 chunks", body, err)
		}
	})
	t.Run("stalled body fails with ErrTimeout", func(t *testing.T) {
		client := newH3TestClient(func(w *io.PipeWriter) { _, _ = io.WriteString(w, "first\n") })
		_, err := get(context.Background(), t, client, "https://example.test/")
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("err = %v, want ErrTimeout", err)
		}
	})
}

// TestNewQUICConfigBoundsHandshake verifies that a network that silently
// drops UDP does not consume the whole HTTP_TIMEOUT before websyncd falls
// back to TCP.
//
// This test covers the QUIC settings chosen by the httpclient package.
//
// It asserts that the handshake timeout is at most half of HTTP_TIMEOUT
// (capped at 5s) and that keep-alives are enabled for idle streams.
func TestNewQUICConfigBoundsHandshake(t *testing.T) {
	cases := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{"short timeout halves", 4 * time.Second, 2 * time.Second},
		{"long timeout is capped", time.Minute, quicHandshakeTimeout},
		{"disabled timeout uses cap", 0, quicHandshakeTimeout},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newQUICConfig(tc.timeout)
			if cfg.HandshakeIdleTimeout != tc.want {
				t.Fatalf("HandshakeIdleTimeout = %s, want %s", cfg.HandshakeIdleTimeout, tc.want)
			}
			if cfg.KeepAlivePeriod <= 0 || cfg.KeepAlivePeriod >= cfg.MaxIdleTimeout {
				t.Fatalf("keep-alive %s must be positive and below idle timeout %s", cfg.KeepAlivePeriod, cfg.MaxIdleTimeout)
			}
		})
	}
}

// TestTimeoutDisabledPassesThrough verifies that HTTP_TIMEOUT values of zero
// do not install any timer, keeping requests unbounded.
//
// This test covers the zero-timeout branch of the httpclient timeout policy.
//
// It sends a request through a timeoutTransport with timeout 0 and asserts
// that the underlying response is returned unchanged.
func TestTimeoutDisabledPassesThrough(t *testing.T) {
	want := okResp("ok", nil)
	defer func() { _ = want.Body.Close() }()
	tr := &timeoutTransport{next: &stubTransport{fn: func(*http.Request) (*http.Response, error) { return want, nil }}}
	req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	got, err := tr.RoundTrip(req)
	if got != nil {
		defer func() { _ = got.Body.Close() }()
	}
	if err != nil || got != want {
		t.Fatalf("RoundTrip = %v, %v; want original response", got, err)
	}
}

// TestTimeoutErrorWording verifies that a timeout message tells the reader
// which wait ran out, without the meaningless "context canceled" that the
// internal abort produces, while a transport's own timeout cause is kept.
//
// This test covers timeoutError in the httpclient package.
//
// It builds the error for a watchdog abort and for a dial timeout and
// checks message, ErrTimeout wrapping and the absence of context.Canceled.
func TestTimeoutErrorWording(t *testing.T) {
	err := timeoutError("no response headers within", 2*time.Second, context.Canceled)
	if err.Error() != "http timeout: no response headers within 2s" || !errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) {
		t.Fatalf("watchdog abort: %v", err)
	}
	dial := errors.New("dial tcp 10.0.0.1:443: i/o timeout")
	err = timeoutError("no response headers within", 2*time.Second, dial)
	if err.Error() != "http timeout: no response headers within 2s: dial tcp 10.0.0.1:443: i/o timeout" || !errors.Is(err, dial) {
		t.Fatalf("transport timeout: %v", err)
	}
}
