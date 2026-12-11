// Package format provides human-readable formatting helpers for byte counts,
// transfer rates and ages used in websyncd log output and probe responses.
package format

import (
	"fmt"
	"time"
)

// Bytes renders n as a human-readable size using binary (IEC) units.
//
// n is a byte count. Values below 1024 are printed as plain bytes ("512 B");
// larger values are scaled to KiB, MiB, GiB, ... with one decimal place
// ("1.5 MiB"). A negative n means "size not known" and yields "unknown".
//
// Use Bytes for every size that ends up in a log line so that all packages
// print sizes consistently. See BytesSigned for deltas and Rate for
// throughput values.
func Bytes(n int64) string {
	if n < 0 {
		return "unknown"
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// BytesSigned renders a size delta with an explicit sign prefix.
//
// n is a signed byte difference, for example new size minus previous size.
// The result is "+" or "-" followed by Bytes(|n|); zero is rendered as "+0 B".
//
// Use BytesSigned in log lines that compare two versions of a file.
func BytesSigned(n int64) string {
	if n < 0 {
		return "-" + Bytes(-n)
	}
	return "+" + Bytes(n)
}

// Rate renders a throughput value as a human-readable string such as
// "1.0 MiB/s".
//
// bytesPerSec is the transfer rate in bytes per second. Non-positive values
// (no data transferred or zero duration) yield "n/a".
//
// Use Rate for download and progress log lines.
func Rate(bytesPerSec float64) string {
	if bytesPerSec <= 0 {
		return "n/a"
	}
	return fmt.Sprintf("%s/s", Bytes(int64(bytesPerSec)))
}

// Age renders the time elapsed between at and now, truncated to seconds.
//
// at is the instant of the event; a zero at means "never happened" and yields
// "never". now is the reference time, usually time.Now(). A negative age
// (clock skew, at in the future) is clamped to "0s".
//
// Use Age for "x ago" values in probe responses and log lines.
func Age(at, now time.Time) string {
	if at.IsZero() {
		return "never"
	}
	age := now.Sub(at)
	if age < 0 {
		age = 0
	}
	return age.Truncate(time.Second).String()
}
