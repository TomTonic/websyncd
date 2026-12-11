package config

import (
	"strings"
	"testing"
	"time"
)

// TestLoadFromEnvHeartbeatDefaults verifies that heartbeat monitoring is
// disabled by default so that users who have not opted in get no extra port
// bindings or log noise.
//
// This test covers the config package LoadFromEnv function.
//
// It clears all heartbeat-related environment variables and asserts that
// HeartbeatAddr is empty by default (no HTTP heartbeat endpoint started).
func TestLoadFromEnvHeartbeatDefaults(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("HEARTBEAT_ADDR", "")
	// HEARTBEAT_INTERVAL removed; no interval-based heartbeat logging anymore.

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.HeartbeatAddr != "" {
		t.Fatalf("HeartbeatAddr = %q, want empty", cfg.HeartbeatAddr)
	}
}

// TestLoadFromEnvHeartbeatOverrides verifies that users can fully configure the
// heartbeat endpoint address and interval through environment variables.
//
// This test covers the config package LoadFromEnv function.
//
// It sets HEARTBEAT_ADDR and asserts that the field is reflected correctly
// in the returned Config.
func TestLoadFromEnvHeartbeatOverrides(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("HEARTBEAT_ADDR", "127.0.0.1:9090")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.HeartbeatAddr != "127.0.0.1:9090" {
		t.Fatalf("HeartbeatAddr = %q, want %q", cfg.HeartbeatAddr, "127.0.0.1:9090")
	}
}

// TestEnvHelpers verifies env helper functions behave correctly for common inputs.
//
// This test covers the small helper functions used by LoadFromEnv: `envString`,
// `envDuration` and `envBool`. It asserts fallback behavior, correct parsing of
// durations (including invalid and negative values) and boolean parsing rules.
func TestEnvHelpers(t *testing.T) {
	t.Run("envString fallback", func(t *testing.T) {
		t.Setenv("FOO_BAR", "")
		if v := envString("FOO_BAR", "fallback"); v != "fallback" {
			t.Fatalf("envString returned %q, want %q", v, "fallback")
		}
		t.Setenv("FOO_BAR", "value")
		if v := envString("FOO_BAR", "fallback"); v != "value" {
			t.Fatalf("envString returned %q, want %q", v, "value")
		}
	})

	t.Run("envDuration parsing and fallback", func(t *testing.T) {
		t.Setenv("POLL_INTERVAL", "1h")
		if d := envDuration("POLL_INTERVAL", 30*time.Minute); d != time.Hour {
			t.Fatalf("envDuration returned %v, want %v", d, time.Hour)
		}
		t.Setenv("POLL_INTERVAL", "not-a-duration")
		if d := envDuration("POLL_INTERVAL", 30*time.Minute); d != 30*time.Minute {
			t.Fatalf("envDuration returned %v, want fallback %v", d, 30*time.Minute)
		}
		t.Setenv("POLL_INTERVAL", "-1s")
		if d := envDuration("POLL_INTERVAL", 30*time.Minute); d != 30*time.Minute {
			t.Fatalf("envDuration returned %v for negative value, want fallback %v", d, 30*time.Minute)
		}
	})

	t.Run("envBool parsing", func(t *testing.T) {
		t.Setenv("ENABLE_HTTP3", "true")
		if !envEnableHTTP3() {
			t.Fatalf("envBool returned false for true value")
		}
		t.Setenv("ENABLE_HTTP3", "false")
		if envEnableHTTP3() {
			t.Fatalf("envBool returned true for false value")
		}
		t.Setenv("ENABLE_HTTP3", "notbool")
		if !envEnableHTTP3() {
			t.Fatalf("envBool returned false for invalid value, want default true")
		}
		t.Setenv("ENABLE_HTTP3", "")
		if !envEnableHTTP3() {
			t.Fatalf("envBool returned false for empty value, want default true")
		}
	})

	t.Run("envInt64 parsing and fallback", func(t *testing.T) {
		t.Setenv("MAX_DOWNLOAD_BYTES", "1048576")
		if v := envInt64("MAX_DOWNLOAD_BYTES", 0); v != 1048576 {
			t.Fatalf("envInt64 returned %d, want 1048576", v)
		}
		t.Setenv("MAX_DOWNLOAD_BYTES", "0")
		if v := envInt64("MAX_DOWNLOAD_BYTES", 99); v != 0 {
			t.Fatalf("envInt64 returned %d, want 0", v)
		}
		t.Setenv("MAX_DOWNLOAD_BYTES", "-1")
		if v := envInt64("MAX_DOWNLOAD_BYTES", 42); v != 42 {
			t.Fatalf("envInt64 returned %d, want fallback 42 for negative value", v)
		}
		t.Setenv("MAX_DOWNLOAD_BYTES", "not-a-number")
		if v := envInt64("MAX_DOWNLOAD_BYTES", 42); v != 42 {
			t.Fatalf("envInt64 returned %d, want fallback 42 for non-numeric value", v)
		}
		t.Setenv("MAX_DOWNLOAD_BYTES", "")
		if v := envInt64("MAX_DOWNLOAD_BYTES", 42); v != 42 {
			t.Fatalf("envInt64 returned %d, want fallback 42 for empty value", v)
		}
	})
}

// TestValidateURLAndAddr exercises URL and address validation logic including
// expected failure modes that users may encounter when misconfiguring env
// variables.
func TestValidateURLAndAddr(t *testing.T) {
	// URL tests
	urlCases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"valid-http", "http://example.invalid/path", false},
		{"valid-https", "https://example.invalid/", false},
		{"missing-scheme", "//example.invalid", true},
		{"unsupported-scheme", "ftp://example.invalid/", true},
		{"missing-host", "http:///nohost", true},
		{"empty", "", true},
	}
	for _, tc := range urlCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateURL(tc.in, "TEST_URL")
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateURL(%q) error = %v, wantErr=%v", tc.in, err, tc.wantErr)
			}
		})
	}

	// Addr tests
	addrCases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty", "", false},
		{"port-only", ":8080", false},
		{"ip-port", "127.0.0.1:8000", false},
		{"hostname-port", "localhost:9000", false},
		{"fqdn-port", "sub.example.invalid:9000", false},
		{"missing-port", "127.0.0.1", true},
		{"bad-port-number", "host:99999", true},
		{"non-numeric-port", "host:abc", true},
		{"invalid-hostname", "bad_host$:8080", true},
	}
	for _, tc := range addrCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAddr(tc.in, "TEST_ADDR")
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateAddr(%q) error = %v, wantErr=%v", tc.in, err, tc.wantErr)
			}
		})
	}
}

// TestIsValidHostname verifies the syntactic hostname checker handles common
// valid and invalid hostnames, including FQDN trailing dots and length limits.
func TestIsValidHostname(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"localhost", true},
		{"example.com", true},
		{"sub.domain.example.", true},
		{"a", true},
		{"-startdash", false},
		{"enddash-", false},
		{"has$sign", false},
		{"", false},
		{strings.Repeat("a", 64) + ".com", false},
		{strings.Repeat("a", 256), false},
	}
	for _, tc := range cases {
		got := isValidHostname(tc.in)
		if got != tc.want {
			t.Fatalf("isValidHostname(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestLoadFromEnvErrors ensures LoadFromEnv returns helpful errors when
// required variables are missing or invalid.
func TestLoadFromEnvErrors(t *testing.T) {
	// Missing RESOURCE_URL
	t.Setenv("RESOURCE_URL", "")
	t.Setenv("OUTPUT_PATH", "/tmp/x")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatalf("LoadFromEnv() succeeded with missing RESOURCE_URL")
	}

	// Missing OUTPUT_PATH
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatalf("LoadFromEnv() succeeded with missing OUTPUT_PATH")
	}

	// Invalid RESOURCE_URL
	t.Setenv("RESOURCE_URL", "ftp://example.invalid/")
	t.Setenv("OUTPUT_PATH", "/tmp/x")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatalf("LoadFromEnv() succeeded with invalid RESOURCE_URL scheme")
	}

	// Invalid RESOURCE_EVENT_URL when set
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/x")
	t.Setenv("RESOURCE_EVENT_URL", "ftp://example.invalid/stream")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatalf("LoadFromEnv() succeeded with invalid RESOURCE_EVENT_URL")
	}
}

// TestLoadFromEnvSuccess covers valid environment configurations and ensures
// values are parsed and returned correctly (poll interval, enable http3).
func TestLoadFromEnvSuccess(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("POLL_INTERVAL", "45m")
	t.Setenv("ENABLE_HTTP3", "true")
	t.Setenv("WEBHOOK_ADDR", "localhost:8080")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.PollInterval != 45*time.Minute {
		t.Fatalf("PollInterval = %v, want %v", cfg.PollInterval, 45*time.Minute)
	}
	if !cfg.EnableHTTP3 {
		t.Fatalf("EnableHTTP3 = %v, want true", cfg.EnableHTTP3)
	}
	if cfg.WebhookAddr != "localhost:8080" {
		t.Fatalf("WebhookAddr = %q, want %q", cfg.WebhookAddr, "localhost:8080")
	}
}

// TestPollIntervalMinimum ensures POLL_INTERVAL is clamped to a sensible
// minimum (5s) to avoid accidental rapid polling due to misconfiguration.
func TestPollIntervalMinimum(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.invalid/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("POLL_INTERVAL", "1s")

	if _, err := LoadFromEnv(); err == nil {
		t.Fatalf("LoadFromEnv() succeeded with too-small POLL_INTERVAL, want error")
	}
}

// TestParseOutputFileAttributes verifies that OUTPUT_FILE_ATTRIBUTES parsing
// accepts valid uid:gid:mode values and rejects malformed input.
//
// This test covers the configuration boundary for file-attribute overrides.
//
// It checks valid parsing plus representative invalid formats and values.
func TestParseOutputFileAttributes(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		uid, gid, mode, err := parseOutputFileAttributes("1000:100:0640")
		if err != nil {
			t.Fatalf("parseOutputFileAttributes() error = %v", err)
		}
		if uid != 1000 || gid != 100 || mode != 0o640 {
			t.Fatalf("parsed values = (%d,%d,%#o), want (1000,100,0640)", uid, gid, mode)
		}
	})

	invalid := []string{
		"",
		"1000:100",
		"u:g:0644",
		"-1:100:0644",
		"1000:-1:0644",
		"1000:100:not-octal",
		"1000:100:177777",
	}
	for _, in := range invalid {
		t.Run("invalid_"+strings.ReplaceAll(in, ":", "_"), func(t *testing.T) {
			if _, _, _, err := parseOutputFileAttributes(in); err == nil {
				t.Fatalf("parseOutputFileAttributes(%q) succeeded, want error", in)
			}
		})
	}
}

// TestLoadFromEnvOutputFileAttributes verifies that OUTPUT_FILE_ATTRIBUTES is
// parsed into Config fields and invalid values fail fast.
//
// This test covers end-user configuration behavior in LoadFromEnv.
//
// It sets valid and invalid environment values and asserts expected outcomes.
func TestLoadFromEnvOutputFileAttributes(t *testing.T) {
	t.Run("valid attributes", func(t *testing.T) {
		t.Setenv("RESOURCE_URL", "https://example.invalid/data")
		t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
		t.Setenv("OUTPUT_FILE_ATTRIBUTES", "1000:100:0644")

		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() error = %v", err)
		}
		if !cfg.OutputFileAttributesSet {
			t.Fatalf("OutputFileAttributesSet = false, want true")
		}
		if cfg.OutputFileUID != 1000 || cfg.OutputFileGID != 100 || cfg.OutputFileMode != 0o644 {
			t.Fatalf("unexpected output attrs: uid=%d gid=%d mode=%#o", cfg.OutputFileUID, cfg.OutputFileGID, cfg.OutputFileMode)
		}
	})

	t.Run("invalid attributes", func(t *testing.T) {
		t.Setenv("RESOURCE_URL", "https://example.invalid/data")
		t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
		t.Setenv("OUTPUT_FILE_ATTRIBUTES", "broken")

		if _, err := LoadFromEnv(); err == nil {
			t.Fatalf("LoadFromEnv() succeeded with invalid OUTPUT_FILE_ATTRIBUTES")
		}
	})
}

// TestValidateURLRedactsSecretsInErrors verifies that a startup error about
// a malformed RESOURCE_URL does not print the credentials or tokens it
// contains into the container log.
//
// This test covers URL validation in the config package.
//
// It validates URLs that fail parsing and that lack a host, both carrying a
// password and a token, and asserts that the error names the variable but
// not the secrets.
func TestValidateURLRedactsSecretsInErrors(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"unparsable url", "https://user:hunter2@exa mple.com/?token=s3cr3t"},
		{"missing host", "https://user:hunter2@/?token=s3cr3t"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateURL(tc.in, "RESOURCE_URL")
			if err == nil {
				t.Fatalf("validateURL(%q) = nil, want error", tc.in)
			}
			msg := err.Error()
			if !strings.Contains(msg, "RESOURCE_URL") {
				t.Fatalf("error does not name the variable: %s", msg)
			}
			if strings.Contains(msg, "hunter2") || strings.Contains(msg, "s3cr3t") {
				t.Fatalf("error leaks secrets: %s", msg)
			}
		})
	}
}
