package app

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// sseHarness runs an sseClient against a handler and records the reconnect
// delays instead of sleeping. It stops after maxConnects connection attempts.
type sseHarness struct {
	delays   []time.Duration
	triggers int
	logs     syncBuffer
}

func (h *sseHarness) run(t *testing.T, doer interface {
	Do(*http.Request) (*http.Response, error)
}, maxConnects int, now func() time.Time) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newSSEClient(doer, "http://example.test/events?token=secret", func(string) { h.triggers++ }, log.New(&h.logs, "", 0))
	c.backoff.Jitter = func(d time.Duration) time.Duration { return d }
	if now != nil {
		c.now = now
	}
	c.sleep = func(_ context.Context, d time.Duration) bool {
		h.delays = append(h.delays, d)
		return len(h.delays) < maxConnects
	}
	done := make(chan struct{})
	go func() { c.run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sse client did not stop")
	}
}

func respond(status int, contentType, body string) mockDoer {
	return mockDoer{do: func(*http.Request) (*http.Response, error) {
		h := http.Header{}
		if contentType != "" {
			h.Set("Content-Type", contentType)
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
}

// TestSSEIgnoresInvalidResponses verifies that a broken or misconfigured
// event endpoint (error pages, ordinary documents, connection failures)
// never triggers syncs and is retried less and less often.
//
// This test covers response validation and reconnect backoff of the SSE
// client in the app package.
//
// Each case serves an invalid response repeatedly and asserts no trigger
// and strictly growing reconnect delays starting at the minimum backoff.
func TestSSEIgnoresInvalidResponses(t *testing.T) {
	cases := []struct {
		name string
		doer mockDoer
	}{
		{"404 page with blank lines", respond(http.StatusNotFound, "text/html", "<html>\n\n\n</html>\n\n")},
		{"500 error", respond(http.StatusInternalServerError, "text/event-stream", "data: x\n\n")},
		{"200 with wrong content type", respond(http.StatusOK, "text/plain", "data: x\n\n")},
		{"200 without content type", respond(http.StatusOK, "", "data: x\n\n")},
		{"connection failure", mockDoer{do: func(*http.Request) (*http.Response, error) { return nil, errors.New("dial error") }}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var h sseHarness
			h.run(t, tc.doer, 4, nil)
			if h.triggers != 0 {
				t.Fatalf("triggers = %d, want 0", h.triggers)
			}
			want := []time.Duration{sseMinBackoff, 2 * sseMinBackoff, 4 * sseMinBackoff, 8 * sseMinBackoff}
			for i, d := range want {
				if h.delays[i] != d {
					t.Fatalf("delays = %v, want %v", h.delays, want)
				}
			}
			if strings.Contains(h.logs.String(), "secret") {
				t.Fatalf("log leaks the event URL token: %s", h.logs.String())
			}
		})
	}
}

// TestSSETriggersOnlyForRealEvents verifies that only actual events from the
// upstream start a sync, while keep-alive comments that many servers send
// every few seconds do not cause upstream requests.
//
// This test covers event parsing of the SSE client in the app package.
//
// Each case serves a stream body and asserts the number of triggers.
func TestSSETriggersOnlyForRealEvents(t *testing.T) {
	long := "data: " + strings.Repeat("x", 200*1024) + "\n\n"
	cases := []struct {
		name string
		body string
		want int
	}{
		{"keep-alive comments only", ": ping\n\n: ping\n\n\n\n", 0},
		{"one data event", "data: hello\n\n", 1},
		{"event field only", "event: update\n\n", 1},
		{"multi-line data is one event", "data: a\ndata: b\n\n", 1},
		{"comments between events", "data: 1\n\n: ping\n\ndata: 2\n\n", 2},
		{"crlf line endings", "data: 1\r\n\r\n", 1},
		{"id and retry alone are no event", "id: 7\nretry: 1000\n\n", 0},
		{"unterminated event is not dispatched", "data: partial", 0},
		{"line longer than 64 KiB", long, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var h sseHarness
			h.run(t, respond(http.StatusOK, "text/event-stream; charset=utf-8", tc.body), 1, nil)
			if h.triggers != tc.want {
				t.Fatalf("triggers = %d, want %d", h.triggers, tc.want)
			}
		})
	}
}

// TestSSEDropsOversizedLines verifies that a runaway event stream cannot
// exhaust memory with a single endless line.
//
// This test covers the line limit of the SSE parser in the app package.
//
// It feeds a line above sseMaxLineBytes and asserts a read error and no
// trigger.
func TestSSEDropsOversizedLines(t *testing.T) {
	triggers := 0
	_, err := readSSE(strings.NewReader("data: "+strings.Repeat("x", sseMaxLineBytes+1)+"\n\n"), func() { triggers++ })
	if err == nil || triggers != 0 {
		t.Fatalf("err = %v, triggers = %d; want error and no trigger", err, triggers)
	}
}

// TestSSEReconnectDelays verifies that the reconnect delay honors server
// hints and returns to the minimum after a connection that worked for a
// while.
//
// This test covers the reconnect policy of the SSE client in the app
// package.
//
// It checks the retry field, the Retry-After header on a 503, the cap of
// server hints, and the backoff reset after a stable connection.
func TestSSEReconnectDelays(t *testing.T) {
	t.Run("retry field raises the delay", func(t *testing.T) {
		var h sseHarness
		h.run(t, respond(http.StatusOK, "text/event-stream", "retry: 30000\n\n"), 1, nil)
		if h.delays[0] != 30*time.Second {
			t.Fatalf("delay = %s, want 30s", h.delays[0])
		}
	})
	t.Run("retry-after on 503 raises the delay", func(t *testing.T) {
		doer := mockDoer{do: func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"45"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}
		var h sseHarness
		h.run(t, doer, 1, nil)
		if h.delays[0] != 45*time.Second {
			t.Fatalf("delay = %s, want 45s", h.delays[0])
		}
	})
	t.Run("server hints are capped", func(t *testing.T) {
		var h sseHarness
		h.run(t, respond(http.StatusOK, "text/event-stream", "retry: 999999999\n\n"), 1, nil)
		if h.delays[0] != sseMaxBackoff {
			t.Fatalf("delay = %s, want %s", h.delays[0], sseMaxBackoff)
		}
	})
	t.Run("stable connection resets the backoff", func(t *testing.T) {
		clock := time.Unix(0, 0)
		calls := 0
		doer := mockDoer{do: func(*http.Request) (*http.Response, error) {
			calls++
			if calls <= 3 {
				return nil, errors.New("down")
			}
			// Fourth connection: valid stream that "lasts" two minutes.
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: &advanceOnEOF{r: strings.NewReader("data: x\n\n"), advance: func() { clock = clock.Add(2 * time.Minute) }}}, nil
		}}
		var h sseHarness
		h.run(t, doer, 4, func() time.Time { return clock })
		want := []time.Duration{sseMinBackoff, 2 * sseMinBackoff, 4 * sseMinBackoff, sseMinBackoff}
		for i, d := range want {
			if h.delays[i] != d {
				t.Fatalf("delays = %v, want %v", h.delays, want)
			}
		}
	})
}

// advanceOnEOF moves a fake clock forward when the stream ends, simulating
// a long-lived connection.
type advanceOnEOF struct {
	r       io.Reader
	advance func()
}

func (a *advanceOnEOF) Read(p []byte) (int, error) {
	n, err := a.r.Read(p)
	if errors.Is(err, io.EOF) {
		a.advance()
	}
	return n, err
}

func (a *advanceOnEOF) Close() error { return nil }

// TestSSEOverRealHTTP verifies the SSE client end to end against a real
// HTTP server: it connects, triggers once per event, ignores keep-alives
// and stops promptly on shutdown.
//
// This test covers startSSE with the standard HTTP client.
//
// The server sends a keep-alive and one event, then holds the stream open;
// the test cancels the context and asserts one trigger and a prompt return.
func TestSSEOverRealHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": ping\n\ndata: changed\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	triggered := make(chan struct{}, 4)
	done := make(chan struct{})
	go func() {
		startSSE(ctx, http.DefaultClient, srv.URL, func(string) { triggered <- struct{}{} }, log.New(io.Discard, "", 0))
		close(done)
	}()
	select {
	case <-triggered:
	case <-time.After(5 * time.Second):
		t.Fatal("no trigger for the event")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("startSSE did not stop after cancellation")
	}
	if len(triggered) != 0 {
		t.Fatalf("extra triggers: %d", len(triggered))
	}
}
