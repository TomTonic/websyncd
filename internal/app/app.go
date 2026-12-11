// Package app wires together the websyncd components and runs the daemon loop.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
	"github.com/TomTonic/websyncd/internal/diagnose"
	"github.com/TomTonic/websyncd/internal/format"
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
	debug := log.New(io.Discard, "", 0)
	if cfg.LogLevel == config.LogLevelDebug {
		debug = logger
	}
	logStartup(logger, cfg)

	doer, closeClient := httpclient.New(cfg.HTTPTimeout, cfg.EnableHTTP3)
	defer func() { _ = closeClient() }()

	for _, w := range cfg.Warnings {
		logger.Printf("Configuration warning: %s.", w)
	}

	l, err := lock.Acquire(cfg.ResourceURL, cfg.OutputPath)
	if err != nil {
		if errors.Is(err, lock.ErrLocked) {
			return fmt.Errorf("another instance is already syncing this resource")
		}
		return err
	}
	defer func() { _ = l.Release() }()
	debug.Printf("lock acquired")

	polls := &pollSchedule{}
	out := newSyncLog(logger, cfg.ResourceURL, cfg.OutputPath, polls)
	health := newHealthState(time.Now(), cfg.HTTPTimeout)
	s := newSyncer(cfg, doer, health, debug)
	// Refuse to start when synced content could not be stored, with a
	// diagnostic naming the running user and the fixes.
	if checkErr := s.CheckOutput(); checkErr != nil {
		out.fatal(checkErr)
		return checkErr
	}
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	triggers := make(chan string, 1)
	trigger := makeTriggerSender(triggers, debug)

	// Bind the optional HTTP endpoints before anything else runs, so a busy
	// port is a startup error instead of a silently missing endpoint.
	endpoints, err := bindEndpoints(cfg, trigger, health, debug)
	if err != nil {
		return err
	}
	for _, ep := range endpoints {
		go ep.serve(signalCtx, logger)
	}
	trigger("startup")

	heartbeatTicker := time.NewTicker(daemonHeartbeatInterval)
	defer heartbeatTicker.Stop()
	polls.set(time.Now().Add(effectivePollInterval(cfg.PollInterval)))
	go startHeartbeatAndPollTrigger(signalCtx, heartbeatTicker.C, health, cfg.PollInterval, trigger, polls)

	if cfg.ResourceEventURL != "" {
		go startSSE(signalCtx, doer, cfg.ResourceEventURL, trigger, logger)
	}

	retry := newRetryScheduler(cfg.PollInterval, trigger)
	defer retry.cancel()
	explained := explainingSyncer{s: s, c: diagnose.Context{ResourceURL: cfg.ResourceURL, InContainer: cfg.InContainer, HTTPTimeout: cfg.HTTPTimeout}}
	runSyncLoop(signalCtx, triggers, explained, health, retry, out, debug)
	return nil
}

// explainingSyncer replaces the errors of a sync with explained ones
// (diagnose.Explain), so the log and the probes' last_error say in plain
// words what went wrong.
type explainingSyncer struct {
	s reportSyncer
	c diagnose.Context
}

func (e explainingSyncer) SyncWithReport(ctx context.Context) (syncer.SyncReport, error) {
	report, err := e.s.SyncWithReport(ctx)
	return report, diagnose.Explain(err, e.c)
}

// newSyncer builds the Syncer for cfg; its step-by-step log goes to debug.
func newSyncer(cfg *config.Config, doer syncer.HTTPDoer, health *healthState, debug *log.Logger) *syncer.Syncer {
	return &syncer.Syncer{
		Client:                  doer,
		Resource:                cfg.ResourceURL,
		OutputPath:              cfg.OutputPath,
		Logf:                    debug.Printf,
		ProgressLogInterval:     cfg.DownloadProgressInterval,
		MaxDownloadBytes:        cfg.MaxDownloadBytes,
		OutputFileAttributesSet: cfg.OutputFileAttributesSet,
		OutputFileMode:          cfg.OutputFileMode,
		OutputFileUID:           cfg.OutputFileUID,
		OutputFileGID:           cfg.OutputFileGID,
		Progress:                func() { health.recordProgress(time.Now()) },
		InContainer:             cfg.InContainer,
	}
}

// logStartup logs the version and, in words, what the daemon will do.
func logStartup(logger *log.Logger, cfg *config.Config) {
	logger.Printf("%s", version.Get())
	logger.Printf("Syncing %s to %s, with a scheduled check every %s.",
		redact.URL(cfg.ResourceURL), cfg.OutputPath, format.Duration(effectivePollInterval(cfg.PollInterval)))
	onOff := func(v string) string {
		if v == "" {
			return "off"
		}
		return "on " + v
	}
	http3 := "allowed"
	if !cfg.EnableHTTP3 {
		http3 = "off"
	}
	logger.Printf("Options: webhook %s, event stream %s, health probes %s, HTTP/3 %s, log level %s.",
		onOff(cfg.WebhookAddr), onOff(redactOptionalURL(cfg.ResourceEventURL)), onOff(cfg.HeartbeatAddr), http3, logLevel(cfg))
}

func logLevel(cfg *config.Config) string {
	if cfg.LogLevel == "" {
		return config.LogLevelInfo
	}
	return cfg.LogLevel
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

// effectivePollInterval rounds pollInterval up to whole heartbeat ticks,
// which is how often polls really happen.
func effectivePollInterval(pollInterval time.Duration) time.Duration {
	ticks := pollInterval / daemonHeartbeatInterval
	if pollInterval%daemonHeartbeatInterval != 0 {
		ticks++
	}
	return max(ticks, 1) * daemonHeartbeatInterval
}

// startHeartbeatAndPollTrigger emits a fast heartbeat every daemonHeartbeatInterval
// and subsamples it to trigger poll at the configured poll interval. This decouples
// liveness monitoring (fast heartbeat) from polling frequency (possibly long interval).
// After each poll it records the time of the next one in polls.
func startHeartbeatAndPollTrigger(ctx context.Context, ticks <-chan time.Time, health *healthState, pollInterval time.Duration, trigger func(string), polls *pollSchedule) {
	interval := effectivePollInterval(pollInterval)
	pollEveryTicks := int64(interval / daemonHeartbeatInterval)
	ticksSincePoll := int64(0)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticks:
			health.recordLoopBeat(now)
			ticksSincePoll++
			if ticksSincePoll >= pollEveryTicks {
				ticksSincePoll = 0
				polls.set(now.Add(interval))
				trigger("poll")
			}
		}
	}
}
