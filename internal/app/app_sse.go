package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TomTonic/websyncd/internal/backoff"
	"github.com/TomTonic/websyncd/internal/format"
	"github.com/TomTonic/websyncd/internal/httpclient"
	"github.com/TomTonic/websyncd/internal/redact"
)

const (
	// sseMinBackoff is the first reconnect delay after a failed or ended
	// connection.
	sseMinBackoff = 2 * time.Second
	// sseMaxBackoff caps the reconnect delay for a permanently failing
	// event endpoint.
	sseMaxBackoff = 5 * time.Minute
	// sseStableAfter is how long a connection must have lasted for the
	// backoff to start again at sseMinBackoff.
	sseStableAfter = time.Minute
	// sseMaxLineBytes bounds a single line of the stream; longer lines drop
	// the connection to protect memory.
	sseMaxLineBytes = 1 << 20
)

// sseClient subscribes to RESOURCE_EVENT_URL and turns events into sync
// triggers. It validates the response, ignores keep-alive comments and
// reconnects with exponential backoff.
type sseClient struct {
	doer    httpclient.Doer
	url     string
	trigger func(string)
	logger  *log.Logger
	backoff backoff.Backoff
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) bool
}

// startSSE runs the event subscription until ctx is cancelled.
func startSSE(ctx context.Context, doer httpclient.Doer, url string, trigger func(string), logger *log.Logger) {
	newSSEClient(doer, url, trigger, logger).run(ctx)
}

func newSSEClient(doer httpclient.Doer, url string, trigger func(string), logger *log.Logger) *sseClient {
	return &sseClient{
		doer:    doer,
		url:     url,
		trigger: trigger,
		logger:  logger,
		backoff: backoff.Backoff{Min: sseMinBackoff, Max: sseMaxBackoff},
		now:     time.Now,
		sleep:   sleepOrDone,
	}
}

// sseResult summarizes one connection attempt for the reconnect decision.
type sseResult struct {
	stable     bool          // connection was valid and lasted sseStableAfter
	retryAfter time.Duration // server-requested minimum delay, if any
}

func (c *sseClient) run(ctx context.Context) {
	for ctx.Err() == nil {
		res := c.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if res.stable {
			c.backoff.Reset()
		}
		delay := c.backoff.Next()
		if res.retryAfter > delay {
			delay = min(res.retryAfter, sseMaxBackoff)
		}
		c.logger.Printf("Event stream: reconnecting in %s.", format.Duration(delay))
		if !c.sleep(ctx, delay) {
			return
		}
	}
}

// connect performs one subscription and reads it until it ends.
func (c *sseClient) connect(ctx context.Context) sseResult {
	req, err := http.NewRequestWithContext(httpclient.WithStreaming(ctx), http.MethodGet, c.url, nil)
	if err != nil {
		c.logger.Printf("Event stream: cannot build the request for %s: %v.", redact.URL(c.url), err)
		return sseResult{}
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.doer.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Printf("Event stream: cannot connect to %s: %v.", redact.URL(c.url), err)
		}
		return sseResult{}
	}
	defer func() { _ = resp.Body.Close() }()

	if err = checkSSEResponse(resp); err != nil {
		c.logger.Printf("Event stream: %s refused the subscription: %v.", redact.URL(c.url), err)
		return sseResult{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), c.now())}
	}
	c.logger.Printf("Event stream: connected to %s; every event requests a check.", redact.URL(c.url))
	started := c.now()
	retry, err := readSSE(resp.Body, func() { c.trigger("sse") })
	if err != nil && ctx.Err() == nil {
		c.logger.Printf("Event stream: connection lost: %v.", err)
	} else if ctx.Err() == nil {
		c.logger.Printf("Event stream: the server closed the connection.")
	}
	return sseResult{stable: c.now().Sub(started) >= sseStableAfter, retryAfter: retry}
}

// checkSSEResponse accepts only 200 OK with Content-Type text/event-stream,
// so error pages or ordinary documents are never parsed as events.
func checkSSEResponse(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	ct := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || mediaType != "text/event-stream" {
		return fmt.Errorf("unexpected content type %q, want text/event-stream", ct)
	}
	return nil
}

// readSSE parses an event stream (WHATWG HTML "server-sent events") and
// calls onEvent for every dispatched event that carries a data or event
// field. Comment lines (": ping") and empty blocks, used as keep-alives, do
// not count. It returns the last reconnection time sent via a retry field,
// and the read error that ended the stream (nil at EOF).
func readSSE(r io.Reader, onEvent func()) (time.Duration, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), sseMaxLineBytes)
	var retry time.Duration
	hasPayload := false
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasPayload {
				onEvent()
			}
			hasPayload = false
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data", "event":
			hasPayload = true
		case "retry":
			if ms, err := strconv.ParseInt(value, 10, 64); err == nil && ms >= 0 {
				retry = time.Duration(min(ms, int64(sseMaxBackoff/time.Millisecond))) * time.Millisecond
			}
		}
	}
	err := scanner.Err()
	if errors.Is(err, bufio.ErrTooLong) {
		err = fmt.Errorf("line longer than %d bytes", sseMaxLineBytes)
	}
	return retry, err
}

// parseRetryAfter reads a Retry-After header (seconds or HTTP date).
func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil && secs > 0 {
		return time.Duration(min(secs, int64(sseMaxBackoff/time.Second))) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
