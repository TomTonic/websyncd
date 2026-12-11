package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// envString returns the value of name, or fallback when it is unset or empty.
func envString(name, fallback string) string {
	v := os.Getenv(name)
	if v == "" {
		return fallback
	}
	return v
}

// envDuration parses name as a positive Go duration ("30s", "5m", "1h").
// Unset or empty (after trimming) yields fallback; anything else that does
// not parse, or is zero or negative, is an error naming the variable.
func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q: use a Go duration with unit such as 30s, 5m or 1h", name, v)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: duration %q must be positive", name, v)
	}
	return d, nil
}

// envBool parses name with strconv.ParseBool (true/false, 1/0, t/f, …).
// Unset or empty yields fallback; other values are an error.
func envBool(name string, fallback bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: invalid boolean %q: use true or false", name, v)
	}
	return b, nil
}

// envChoice reads name as one of choices, case-insensitively, and returns
// the matching choice. Unset or empty yields fallback.
func envChoice(name, fallback string, choices ...string) (string, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback, nil
	}
	for _, c := range choices {
		if strings.EqualFold(v, c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("%s: invalid value %q: use %s", name, v, strings.Join(choices, " or "))
}

// envSize parses name with parseSize. Unset or empty yields fallback.
func envSize(name string, fallback int64) (int64, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return fallback, nil
	}
	n, err := parseSize(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return n, nil
}

// sizeUnits maps lower-case unit suffixes to their multipliers: decimal
// (KB = 1000) and binary (KiB = 1024) units, both case-insensitive.
var sizeUnits = map[string]int64{
	"": 1, "b": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
}

// parseSize parses a non-negative byte count with an optional unit, for
// example "1048576", "10MiB", "10 MB" or "2gib". Fractions are not
// supported. Errors describe the accepted format.
func parseSize(s string) (int64, error) {
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, fmt.Errorf("invalid size %q: use a non-negative integer with optional unit B, KB, MB, GB, TB, KiB, MiB, GiB or TiB", s)
	}
	n, err := strconv.ParseInt(s[:digits], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: number out of range", s)
	}
	unit := strings.ToLower(strings.TrimSpace(s[digits:]))
	mult, ok := sizeUnits[unit]
	if !ok {
		return 0, fmt.Errorf("invalid size %q: unknown unit %q; use B, KB, MB, GB, TB, KiB, MiB, GiB or TiB", s, s[digits:])
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid size %q: value out of range", s)
	}
	return n * mult, nil
}
