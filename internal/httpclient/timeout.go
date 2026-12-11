package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// ErrTimeout is wrapped by every error that the client returns because a
// request exceeded its HTTP_TIMEOUT budget: either the response headers did
// not arrive in time, or the response body made no progress for that long.
//
// Callers can test for it with errors.Is. It deliberately does not wrap
// context.Canceled or context.DeadlineExceeded, so a timeout is never mistaken
// for a shutdown of the caller's context.
var ErrTimeout = errors.New("http timeout")

// streamingKey marks a request context as a long-lived stream.
type streamingKey struct{}

// WithStreaming returns a copy of ctx that marks requests made with it as
// long-lived streams, such as a Server-Sent Events subscription.
//
// ctx is the parent context; cancelling it still ends the stream.
//
// For a streaming request the client limits only the time until the response
// headers arrive. The body may stay idle for any length of time, because
// event streams legitimately go quiet between events. Dead connections are
// still detected by TCP keep-alives and QUIC keep-alives/idle timeouts.
//
// Use it for RESOURCE_EVENT_URL; regular downloads must not use it so that a
// stalled transfer is aborted.
func WithStreaming(ctx context.Context) context.Context {
	return context.WithValue(ctx, streamingKey{}, true)
}

func isStreaming(ctx context.Context) bool {
	v, _ := ctx.Value(streamingKey{}).(bool)
	return v
}

// timeoutTransport enforces HTTP_TIMEOUT as a header timeout plus a body
// inactivity (stall) timeout, instead of http.Client.Timeout, which would cap
// the total duration including the whole body and cut long downloads and
// event streams. It wraps the protocol transports, so it applies equally to
// TCP and HTTP/3.
type timeoutTransport struct {
	next    http.RoundTripper
	timeout time.Duration
}

// RoundTrip implements http.RoundTripper.
//
// The response headers must arrive within t.timeout. Afterwards every Read on
// the body that returns data restarts the timer; if no data arrives for
// t.timeout the request is aborted and reads fail with an error wrapping
// ErrTimeout. Requests whose context was marked with WithStreaming have no
// body timer.
func (t *timeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.timeout <= 0 {
		return t.next.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(req.Context())
	wd := newWatchdog(t.timeout, cancel)

	resp, err := t.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		wd.stop()
		cancel()
		if wd.expired() || isNetTimeout(err) {
			return nil, timeoutError("no response headers within", t.timeout, err)
		}
		return nil, err
	}

	if isStreaming(req.Context()) {
		wd.stop()
	} else {
		wd.reset()
	}
	resp.Body = &guardedBody{rc: resp.Body, wd: wd, cancel: cancel, timeout: t.timeout}
	return resp, nil
}

// isNetTimeout reports whether err is a timeout of the underlying transport
// (dial, TLS handshake or ResponseHeaderTimeout), which may fire just before
// the watchdog for the same budget.
func isNetTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// timeoutError builds the ErrTimeout error for a phase such as "no response
// headers within". When our own watchdog aborted the request, the cause is
// just "context canceled", which says nothing to a reader and is left out;
// a timeout of the transport itself (for example "dial tcp ...: i/o
// timeout") is kept as the cause.
func timeoutError(phase string, timeout time.Duration, cause error) error {
	if errors.Is(cause, context.Canceled) {
		return fmt.Errorf("%w: %s %s", ErrTimeout, phase, timeout)
	}
	return fmt.Errorf("%w: %s %s: %w", ErrTimeout, phase, timeout, cause)
}

// guardedBody restarts the watchdog on every successful read and translates
// a watchdog abort into an ErrTimeout error.
type guardedBody struct {
	rc      io.ReadCloser
	wd      *watchdog
	cancel  context.CancelFunc
	timeout time.Duration
	once    sync.Once
}

// Read reads from the body, restarting the stall timer on data.
func (b *guardedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.wd.reset()
	}
	if err != nil && !errors.Is(err, io.EOF) && b.wd.expired() {
		return n, timeoutError("response body stalled for", b.timeout, err)
	}
	return n, err
}

// Close stops the timer, releases the request context and closes the body.
func (b *guardedBody) Close() error {
	b.once.Do(func() {
		b.wd.stop()
		b.cancel()
	})
	return b.rc.Close()
}

// watchdog calls fire once if it is not reset within its interval.
type watchdog struct {
	interval time.Duration
	timer    *time.Timer
	fired    atomic.Bool
	stopped  atomic.Bool
}

func newWatchdog(interval time.Duration, fire func()) *watchdog {
	w := &watchdog{interval: interval}
	w.timer = time.AfterFunc(interval, func() {
		w.fired.Store(true)
		fire()
	})
	return w
}

// reset restarts the interval unless the watchdog already fired or was
// stopped (streams stop it once the headers arrived).
func (w *watchdog) reset() {
	if !w.fired.Load() && !w.stopped.Load() {
		w.timer.Reset(w.interval)
	}
}

func (w *watchdog) stop() {
	w.stopped.Store(true)
	w.timer.Stop()
}

func (w *watchdog) expired() bool { return w.fired.Load() }
