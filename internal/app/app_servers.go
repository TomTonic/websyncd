package app

import (
	"context"
	"log"
	"time"

	"github.com/TomTonic/websyncd/internal/format"
	"github.com/TomTonic/websyncd/internal/syncer"
)

func logSyncReport(logger *log.Logger, trigger string, elapsed time.Duration, report *syncer.SyncReport) {
	if report.DownloadPerformed {
		logger.Printf(
			"sync download: trigger=%s decision=%q protocol=%s bytes=%s duration=%s rate=%s",
			trigger,
			report.DownloadDecision,
			report.Protocol,
			format.Bytes(report.TransferBytes),
			report.TransferDuration.Truncate(time.Millisecond),
			format.Rate(report.TransferRateBytesPerSec),
		)
	} else {
		skipReason := report.DownloadSkipReason
		if skipReason == "" {
			skipReason = report.DownloadDecision
		}
		logger.Printf(
			"sync download skipped: trigger=%s protocol=%s reason=%q",
			trigger,
			report.Protocol,
			skipReason,
		)
	}

	action := "replaced"
	reason := "new content differs from local file"
	if !report.LocalReplacePerformed {
		action = "skipped"
		if report.LocalReplaceSkipReason != "" {
			reason = report.LocalReplaceSkipReason
		} else if !report.DownloadPerformed {
			reason = "no new download was required"
		}
	}

	prevSize := "none"
	if report.PreviousFileSize >= 0 {
		prevSize = format.Bytes(report.PreviousFileSize)
	}

	freshness := "unknown"
	if report.FreshnessKnown {
		switch {
		case report.FreshnessDelta > 0:
			freshness = report.FreshnessDelta.Truncate(time.Second).String() + " newer"
		case report.FreshnessDelta < 0:
			freshness = (-report.FreshnessDelta).Truncate(time.Second).String() + " older"
		default:
			freshness = "same age"
		}
	}

	logger.Printf(
		"sync file result: action=%s reason=%q previous_size=%s new_size=%s size_delta=%+s freshness=%s total_elapsed=%s",
		action,
		reason,
		prevSize,
		format.Bytes(report.NewFileSize),
		format.BytesSigned(report.SizeDeltaBytes),
		freshness,
		elapsed.Truncate(time.Millisecond),
	)
}

func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
