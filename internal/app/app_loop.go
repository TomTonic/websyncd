package app

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/TomTonic/websyncd/internal/backoff"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// retryMinBackoff is the delay before the first retry of a failed sync; a
// variable only so that end-to-end tests can shorten it.
var retryMinBackoff = 5 * time.Second

// retryMaxBackoff caps the retry delay; it is further capped by
// POLL_INTERVAL, since a poll would retry at that point anyway.
const retryMaxBackoff = 5 * time.Minute

// syncOutcome tells the sync loop how a triggered sync ended.
type syncOutcome int

const (
	syncSucceeded syncOutcome = iota
	syncFailed
	syncShutdown
)

// runSyncLoop processes incoming triggers one at a time until shutdown,
// schedules retries after failed syncs and logs one line per sync to out.
func runSyncLoop(ctx context.Context, triggers <-chan string, s reportSyncer, health *healthState, retry *retryScheduler, out *syncLog, debug *log.Logger) {
	for {
		select {
		case <-ctx.Done():
			out.info.Print("Stopping: received a shutdown signal.")
			return
		case source := <-triggers:
			label := checkLabel(source, retry.backoff.Attempts())
			res := handleTrigger(ctx, s, health, debug, source)
			switch res.outcome {
			case syncShutdown:
				return
			case syncFailed:
				out.failed(label, res.err, retry.onFailure(retryAfter(res.err)))
			case syncSucceeded:
				retry.onSuccess()
				out.succeeded(label, res.elapsed, &res.report)
			}
		}
	}
}

// retryAfter returns the delay a server asked for with Retry-After in the
// response that made the sync fail, or 0.
func retryAfter(err error) time.Duration {
	var se *syncer.StatusError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// syncResult is what handleTrigger reports back to the sync loop.
type syncResult struct {
	outcome syncOutcome
	report  syncer.SyncReport
	err     error
	elapsed time.Duration
}

// handleTrigger runs one sync to completion for the trigger source (for
// example "startup", "poll", "webhook", "sse", "retry") and records the
// result in health. The step-by-step details go to debug; the sync loop
// logs the one-line summary.
//
// ctx is passed to SyncWithReport. The outcome is syncShutdown if ctx was
// cancelled (the daemon is stopping; the result is not recorded),
// syncFailed if the sync returned an error, and syncSucceeded otherwise.
func handleTrigger(ctx context.Context, s reportSyncer, health *healthState, debug *log.Logger, source string) syncResult {
	debug.Printf("sync starting: trigger_source=%s", source)
	started := time.Now()
	health.recordSyncStart(started)
	report, err := s.SyncWithReport(ctx)
	res := syncResult{report: report, err: err, elapsed: time.Since(started)}
	if err != nil {
		if ctx.Err() != nil {
			health.recordSyncAborted()
			res.outcome = syncShutdown
			return res
		}
		debug.Printf("sync failed after %s: %v", res.elapsed, err)
		health.recordSyncFailure(time.Now(), err)
		res.outcome = syncFailed
		return res
	}
	health.recordSyncSuccess(time.Now())
	logSyncReport(debug, source, res.elapsed, &report)
	res.outcome = syncSucceeded
	return res
}

// retryScheduler re-triggers a failed sync after a growing delay instead of
// waiting for the next poll, which by default is an hour away. Retries go
// through the normal trigger channel, so they coalesce with other triggers.
// Its methods are called only from the sync loop goroutine.
type retryScheduler struct {
	backoff backoff.Backoff
	trigger func(string)
	// maxWait caps a server-requested delay (Retry-After); a scheduled
	// poll would check again by then anyway.
	maxWait time.Duration
	// after starts a timer that calls f after d and returns its stop
	// function; injectable so tests need no real waiting.
	after   func(d time.Duration, f func()) (stop func() bool)
	pending func() bool
}

func newRetryScheduler(pollInterval time.Duration, trigger func(string)) *retryScheduler {
	return &retryScheduler{
		backoff: backoff.Backoff{Min: retryMinBackoff, Max: min(pollInterval, retryMaxBackoff)},
		trigger: trigger,
		maxWait: pollInterval,
		after: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
	}
}

// onFailure replaces any pending retry with one after the next backoff
// delay, but not before atLeast (a delay the server asked for, capped at
// the poll interval), and returns that delay.
func (r *retryScheduler) onFailure(atLeast time.Duration) time.Duration {
	r.cancel()
	d := max(r.backoff.Next(), min(atLeast, r.maxWait))
	r.pending = r.after(d, func() { r.trigger("retry") })
	return d
}

// onSuccess cancels a pending retry and restarts the backoff sequence.
func (r *retryScheduler) onSuccess() {
	r.cancel()
	r.backoff.Reset()
}

// cancel stops a pending retry timer, if any.
func (r *retryScheduler) cancel() {
	if r.pending != nil {
		r.pending()
		r.pending = nil
	}
}
