package app

import (
	"context"
	"log"
	"time"

	"github.com/TomTonic/websyncd/internal/backoff"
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

// runSyncLoop processes incoming triggers one at a time until shutdown and
// schedules retries after failed syncs.
func runSyncLoop(ctx context.Context, triggers <-chan string, s reportSyncer, health *healthState, retry *retryScheduler, logger *log.Logger) {
	for {
		select {
		case <-ctx.Done():
			logger.Printf("shutdown signal received")
			return
		case source := <-triggers:
			switch handleTrigger(ctx, s, health, logger, source) {
			case syncShutdown:
				return
			case syncFailed:
				retry.onFailure()
			case syncSucceeded:
				retry.onSuccess()
			}
		}
	}
}

// handleTrigger runs one sync to completion for the trigger source (for
// example "startup", "poll", "webhook", "sse", "retry"), records the result
// in health and logs it.
//
// ctx is passed to SyncWithReport. Returns syncShutdown if ctx was cancelled
// (the daemon is stopping; the result is not recorded), syncFailed if the
// sync returned an error, and syncSucceeded otherwise.
func handleTrigger(ctx context.Context, s reportSyncer, health *healthState, logger *log.Logger, source string) syncOutcome {
	logger.Printf("sync starting: trigger_source=%s", source)
	started := time.Now()
	health.recordSyncStart(started)
	report, err := s.SyncWithReport(ctx)
	if err != nil {
		if ctx.Err() != nil {
			health.recordSyncAborted()
			return syncShutdown
		}
		logger.Printf("sync failed after %s: %v", time.Since(started), err)
		health.recordSyncFailure(time.Now(), err)
		return syncFailed
	}
	health.recordSyncSuccess(time.Now())
	logSyncReport(logger, source, time.Since(started), &report)
	return syncSucceeded
}

// retryScheduler re-triggers a failed sync after a growing delay instead of
// waiting for the next poll, which by default is an hour away. Retries go
// through the normal trigger channel, so they coalesce with other triggers.
// Its methods are called only from the sync loop goroutine.
type retryScheduler struct {
	backoff backoff.Backoff
	trigger func(string)
	logger  *log.Logger
	// after starts a timer that calls f after d and returns its stop
	// function; injectable so tests need no real waiting.
	after   func(d time.Duration, f func()) (stop func() bool)
	pending func() bool
}

func newRetryScheduler(pollInterval time.Duration, trigger func(string), logger *log.Logger) *retryScheduler {
	return &retryScheduler{
		backoff: backoff.Backoff{Min: retryMinBackoff, Max: min(pollInterval, retryMaxBackoff)},
		trigger: trigger,
		logger:  logger,
		after: func(d time.Duration, f func()) func() bool {
			return time.AfterFunc(d, f).Stop
		},
	}
}

// onFailure replaces any pending retry with one after the next backoff delay.
func (r *retryScheduler) onFailure() {
	r.cancel()
	d := r.backoff.Next()
	r.logger.Printf("sync retry scheduled: attempt=%d delay=%s next_at=%s",
		r.backoff.Attempts(), d.Truncate(time.Millisecond), time.Now().Add(d).Format(time.RFC3339))
	r.pending = r.after(d, func() { r.trigger("retry") })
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
