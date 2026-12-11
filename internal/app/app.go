// Package app wires together the websyncd components and runs the daemon loop.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
	"github.com/TomTonic/websyncd/internal/httpclient"
	"github.com/TomTonic/websyncd/internal/lock"
	"github.com/TomTonic/websyncd/internal/redact"
	"github.com/TomTonic/websyncd/internal/syncer"
	"github.com/TomTonic/websyncd/internal/version"
)

const (
	daemonHeartbeatInterval = 5 * time.Second
)

type reportSyncer interface {
	SyncWithReport(ctx context.Context) (syncer.SyncReport, error)
}

// LoadConfigFromEnv reads the runtime configuration from environment variables.
//
// It is a thin wrapper around config.LoadFromEnv provided so that cmd/websyncd
// only needs to import the app package.
//
// Returns a populated config.Config, or an error if any required variable is
// absent or invalid.
func LoadConfigFromEnv() (config.Config, error) {
	return config.LoadFromEnv()
}

// Run starts the websyncd daemon and blocks until ctx is cancelled or a shutdown
// signal (SIGINT, SIGTERM) is received.
//
// cfg is a pointer to a fully validated Config, typically obtained from
// LoadConfigFromEnv. logger receives all diagnostic output; pass nil to use
// log.Default().
//
// Run acquires an exclusive lock for the given resource/output combination and
// returns an error immediately if another instance already holds it. Once
// running, it polls cfg.ResourceURL on cfg.PollInterval and optionally accepts
// additional sync triggers via an HTTP webhook or Server-Sent Events stream.
//
// Returns nil on clean shutdown. Returns an error if the lock cannot be
// acquired or if a fatal initialisation step fails, in particular if
// WEBHOOK_ADDR or HEARTBEAT_ADDR is set and cannot be bound (for example
// because the port is in use).
func Run(ctx context.Context, cfg *config.Config, logger *log.Logger) error {
	if logger == nil {
		logger = log.Default()
	}
	logger.Printf("%s", version.Get())
	logger.Printf(
		"starting websyncd: resource=%s output=%s poll_interval=%s webhook_addr=%q resource_event_url=%q heartbeat_addr=%q http3=%t",
		redact.URL(cfg.ResourceURL), cfg.OutputPath, cfg.PollInterval, cfg.WebhookAddr, redactOptionalURL(cfg.ResourceEventURL), cfg.HeartbeatAddr, cfg.EnableHTTP3,
	)

	doer, closeClient := httpclient.New(cfg.HTTPTimeout, cfg.EnableHTTP3)
	defer func() { _ = closeClient() }()

	for _, w := range cfg.Warnings {
		logger.Printf("configuration warning: %s", w)
	}

	l, err := lock.Acquire(cfg.ResourceURL, cfg.OutputPath)
	if err != nil {
		if errors.Is(err, lock.ErrLocked) {
			return fmt.Errorf("another instance is already syncing this resource")
		}
		return err
	}
	defer func() { _ = l.Release() }()
	logger.Printf("lock acquired")

	health := newHealthState(time.Now(), cfg.HTTPTimeout)
	s := &syncer.Syncer{
		Client:                  doer,
		Resource:                cfg.ResourceURL,
		OutputPath:              cfg.OutputPath,
		Logf:                    logger.Printf,
		ProgressLogInterval:     cfg.DownloadProgressInterval,
		MaxDownloadBytes:        cfg.MaxDownloadBytes,
		OutputFileAttributesSet: cfg.OutputFileAttributesSet,
		OutputFileMode:          cfg.OutputFileMode,
		OutputFileUID:           cfg.OutputFileUID,
		OutputFileGID:           cfg.OutputFileGID,
		Progress:                func() { health.recordProgress(time.Now()) },
		InContainer:             cfg.InContainer,
	}
	// Refuse to start when synced content could not be stored; the check
	// logs a diagnostic with the running user and the fixes.
	if checkErr := s.CheckOutput(); checkErr != nil {
		return checkErr
	}
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	triggers := make(chan string, 1)
	trigger := makeTriggerSender(triggers, logger)

	// Bind the optional HTTP endpoints before anything else runs, so a busy
	// port is a startup error instead of a silently missing endpoint.
	endpoints, err := bindEndpoints(cfg, trigger, health, logger)
	if err != nil {
		return err
	}
	for _, ep := range endpoints {
		go ep.serve(signalCtx, logger)
	}
	trigger("startup")

	heartbeatTicker := time.NewTicker(daemonHeartbeatInterval)
	defer heartbeatTicker.Stop()
	go startHeartbeatAndPollTrigger(signalCtx, heartbeatTicker.C, health, cfg.PollInterval, trigger, logger)

	if cfg.ResourceEventURL != "" {
		go startSSE(signalCtx, doer, cfg.ResourceEventURL, trigger, logger)
	}

	retry := newRetryScheduler(cfg.PollInterval, trigger, logger)
	defer retry.cancel()
	runSyncLoop(signalCtx, triggers, s, health, retry, logger)
	return nil
}

// redactOptionalURL redacts a URL but keeps an unset (empty) value empty.
func redactOptionalURL(raw string) string {
	if raw == "" {
		return ""
	}
	return redact.URL(raw)
}

// makeTriggerSender builds a coalescing trigger sender for sync events.
func makeTriggerSender(triggers chan<- string, logger *log.Logger) func(string) {
	return func(source string) {
		select {
		case triggers <- source:
			logger.Printf("trigger queued: source=%s", source)
		default:
			logger.Printf("trigger coalesced: source=%s reason=another trigger already pending", source)
		}
	}
}

// startHeartbeatAndPollTrigger emits a fast heartbeat every daemonHeartbeatInterval
// and subsamples it to trigger poll at the configured poll interval. This decouples
// liveness monitoring (fast heartbeat) from polling frequency (possibly long interval).
func startHeartbeatAndPollTrigger(ctx context.Context, ticks <-chan time.Time, health *healthState, pollInterval time.Duration, trigger func(string), _ *log.Logger) {
	ticksSincePoll := int64(0)
	pollEveryTicks := pollInterval / daemonHeartbeatInterval
	if pollInterval%daemonHeartbeatInterval != 0 {
		pollEveryTicks++
	}
	if pollEveryTicks < 1 {
		pollEveryTicks = 1
	}

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			health.recordLoopBeat(now)
			ticksSincePoll++
			if ticksSincePoll >= int64(pollEveryTicks) {
				ticksSincePoll = 0
				trigger("poll")
			}
		}
	}
}
