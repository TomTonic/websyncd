// Package backoff computes capped exponential retry delays with jitter.
//
// websyncd uses it to space out reconnects of the event stream and retries
// of failed syncs, so a broken upstream is not hammered at a fixed rate and
// many instances do not retry in lock-step.
package backoff

import (
	"math/rand/v2"
	"time"
)

// Backoff produces growing delays: Min, 2×Min, 4×Min, … capped at Max, each
// randomized to between half and all of its nominal value ("equal jitter").
// The zero value is not usable; set Min and Max. Not safe for concurrent use.
type Backoff struct {
	// Min is the nominal delay before the first retry; must be > 0.
	Min time.Duration
	// Max caps the nominal delay; values below Min are raised to Min.
	Max time.Duration
	// Jitter maps a nominal delay to the actual delay. Nil means equal
	// jitter in [d/2, d]; tests set it to the identity for determinism.
	Jitter func(d time.Duration) time.Duration

	attempt int
}

// Next returns the delay before the next retry and advances the sequence.
//
// The nominal delay doubles with every call until it reaches Max. Use Reset
// after a success so that the next failure starts again at Min.
func (b *Backoff) Next() time.Duration {
	d := b.Nominal()
	if b.attempt < 62 {
		b.attempt++
	}
	if b.Jitter != nil {
		return b.Jitter(d)
	}
	return equalJitter(d)
}

// Nominal returns the delay the next call to Next is based on, before
// jitter, without advancing the sequence. Useful for log messages.
func (b *Backoff) Nominal() time.Duration {
	maxD := b.Max
	if maxD < b.Min {
		maxD = b.Min
	}
	d := b.Min
	for i := 0; i < b.attempt && d < maxD; i++ {
		d *= 2
	}
	if d > maxD || d <= 0 {
		d = maxD
	}
	return d
}

// Reset restarts the sequence at Min; call it after a success.
func (b *Backoff) Reset() { b.attempt = 0 }

// Attempts reports how many delays were handed out since the last Reset.
func (b *Backoff) Attempts() int { return b.attempt }

func equalJitter(d time.Duration) time.Duration {
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + rand.N(d-half+1) //nolint:gosec // G404: jitter needs no cryptographic randomness
}
