package config

import (
	"strings"
	"testing"
	"time"
)

// TestEnvParsers verifies that optional settings are either parsed exactly
// as written or rejected, so a typo in the container environment can never
// silently fall back to a default.
//
// This test covers the environment parsing helpers of the config package
// (durations, booleans, sizes, plain strings).
//
// Each case sets a value and asserts the parsed result, or an error that
// names the variable; unset and empty values must yield the default.
func TestEnvParsers(t *testing.T) {
	const name = testVar
	cases := []struct {
		name    string
		value   string
		parse   func() (any, error)
		want    any
		wantErr string
	}{
		{"duration parses", "90s", durationParser, 90 * time.Second, ""},
		{"duration empty uses default", "", durationParser, time.Minute, ""},
		{"duration blank uses default", "  ", durationParser, time.Minute, ""},
		{"duration without unit is rejected", "30", durationParser, nil, "invalid duration"},
		{"duration garbage is rejected", "abc", durationParser, nil, "invalid duration"},
		{"duration zero is rejected", "0s", durationParser, nil, "must be positive"},
		{"duration negative is rejected", "-5m", durationParser, nil, "must be positive"},
		{"bool true", "true", boolParser, true, ""},
		{"bool false", "0", boolParser, false, ""},
		{"bool empty uses default", "", boolParser, true, ""},
		{"bool typo is rejected", "flase", boolParser, nil, "invalid boolean"},
		{"size plain bytes", "1048576", sizeParser, int64(1048576), ""},
		{"size zero means no limit", "0", sizeParser, int64(0), ""},
		{"size binary unit", "10MiB", sizeParser, int64(10 << 20), ""},
		{"size decimal unit with space", "10 MB", sizeParser, int64(10_000_000), ""},
		{"size unit is case-insensitive", "2gib", sizeParser, int64(2 << 30), ""},
		{"size bytes unit", "512B", sizeParser, int64(512), ""},
		{"size empty uses default", "", sizeParser, int64(7), ""},
		{"size unknown unit is rejected", "10XB", sizeParser, nil, "unknown unit"},
		{"size negative is rejected", "-1", sizeParser, nil, "non-negative integer"},
		{"size fraction is rejected", "1.5GiB", sizeParser, nil, "unknown unit"},
		{"size overflow is rejected", "99999999999TiB", sizeParser, nil, "out of range"},
		{"size huge number is rejected", "99999999999999999999", sizeParser, nil, "out of range"},
		{"string value", "x", stringParser, "x", ""},
		{"string empty uses default", "", stringParser, "fallback", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(name, tc.value)
			got, err := tc.parse()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.HasPrefix(err.Error(), name+":") {
					t.Fatalf("err = %v, want %q prefixed with %s", err, tc.wantErr, name)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %v (%v), want %v", got, err, tc.want)
			}
		})
	}
}

// testVar is the scratch variable used by TestEnvParsers.
const testVar = "WEBSYNCD_TEST_VAR"

func durationParser() (any, error) { return envDuration(testVar, time.Minute) }

func boolParser() (any, error) { return envBool(testVar, true) }

func sizeParser() (any, error) { return envSize(testVar, 7) }

func stringParser() (any, error) { return envString(testVar, "fallback"), nil }

// TestLoadFromEnvRejectsInvalidOptionalValues verifies that the daemon
// refuses to start when any optional setting has an invalid value, and
// tells the operator which variable is wrong.
//
// This test covers LoadFromEnv in the config package end to end.
//
// For each optional typed variable it sets an invalid value next to valid
// required variables and asserts an error naming that variable. It also
// asserts that several mistakes are reported together.
func TestLoadFromEnvRejectsInvalidOptionalValues(t *testing.T) {
	cases := []struct{ name, value string }{
		{"POLL_INTERVAL", "30"},
		{"POLL_INTERVAL", "1s"},
		{"HTTP_TIMEOUT", "abc"},
		{"DOWNLOAD_PROGRESS_INTERVAL", "0"},
		{"ENABLE_HTTP3", "flase"},
		{"MAX_DOWNLOAD_BYTES", "10XB"},
		{"OUTPUT_FILE_ATTRIBUTES", "1000:1000"},
		{"WEBSYNCD_IN_CONTAINER", "yes please"},
		{"LOG_LEVEL", "verbose"},
	}
	for _, tc := range cases {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv("RESOURCE_URL", "https://example.invalid/data")
			t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
			t.Setenv(tc.name, tc.value)
			_, err := LoadFromEnv()
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("LoadFromEnv() error = %v, want error naming %s", err, tc.name)
			}
		})
	}

	t.Run("all mistakes are reported", func(t *testing.T) {
		t.Setenv("RESOURCE_URL", "")
		t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
		t.Setenv("HTTP_TIMEOUT", "abc")
		t.Setenv("MAX_DOWNLOAD_BYTES", "10XB")
		_, err := LoadFromEnv()
		for _, want := range []string{"RESOURCE_URL", "HTTP_TIMEOUT", "MAX_DOWNLOAD_BYTES"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v does not mention %s", err, want)
			}
		}
	})
}

// TestLoadFromEnvParsesSizeUnits verifies that operators can write download
// limits with units instead of raw byte counts.
//
// This test covers MAX_DOWNLOAD_BYTES handling in LoadFromEnv.
//
// It sets MAX_DOWNLOAD_BYTES=10MiB and asserts 10485760 bytes.
func TestLoadFromEnvParsesSizeUnits(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("MAX_DOWNLOAD_BYTES", "10MiB")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.MaxDownloadBytes != 10<<20 {
		t.Fatalf("MaxDownloadBytes = %d, want %d", cfg.MaxDownloadBytes, 10<<20)
	}
}

// TestLoadFromEnvWarnsAboutDeprecatedLockTTL verifies that existing setups
// that still set LOCK_TTL keep starting, but are told that the setting no
// longer has any effect.
//
// This test covers the handling of deprecated variables in LoadFromEnv.
//
// It sets LOCK_TTL (even to a value that would not parse) and asserts that
// loading succeeds with a warning naming LOCK_TTL, and that no warning is
// produced when the variable is unset.
func TestLoadFromEnvWarnsAboutDeprecatedLockTTL(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")

	t.Setenv("LOCK_TTL", "")
	cfg, err := LoadFromEnv()
	if err != nil || len(cfg.Warnings) != 0 {
		t.Fatalf("unset LOCK_TTL: err=%v warnings=%v, want none", err, cfg.Warnings)
	}

	t.Setenv("LOCK_TTL", "-5m")
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v, want success", err)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "LOCK_TTL") {
		t.Fatalf("warnings = %v, want one LOCK_TTL deprecation", cfg.Warnings)
	}
}
