package app

import (
	"testing"
	"time"
)

// TestLoadConfigFromEnvSuccess verifies that LoadConfigFromEnv correctly
// delegates to config.LoadFromEnv and returns a valid configuration.
//
// This test covers the LoadConfigFromEnv wrapper function in the app package,
// ensuring it provides the correct entry point for main.
//
// It sets required environment variables and asserts a valid config is returned.
func TestLoadConfigFromEnvSuccess(t *testing.T) {
	t.Setenv("RESOURCE_URL", "https://example.com/data")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")
	t.Setenv("POLL_INTERVAL", "10m")

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadConfigFromEnv() error = %v, want nil", err)
	}
	if cfg.ResourceURL != "https://example.com/data" {
		t.Fatalf("ResourceURL = %q, want https://example.com/data", cfg.ResourceURL)
	}
	if cfg.OutputPath != "/tmp/data.txt" {
		t.Fatalf("OutputPath = %q, want /tmp/data.txt", cfg.OutputPath)
	}
	if cfg.PollInterval != 10*time.Minute {
		t.Fatalf("PollInterval = %v, want 10m", cfg.PollInterval)
	}
}

// TestLoadConfigFromEnvMissingRequired verifies that LoadConfigFromEnv
// returns an error when RESOURCE_URL is missing.
//
// This test covers error handling in the LoadConfigFromEnv wrapper.
//
// It clears RESOURCE_URL and asserts an error is returned.
func TestLoadConfigFromEnvMissingRequired(t *testing.T) {
	t.Setenv("RESOURCE_URL", "")
	t.Setenv("OUTPUT_PATH", "/tmp/data.txt")

	_, err := LoadConfigFromEnv()
	if err == nil {
		t.Fatalf("LoadConfigFromEnv() error = nil, want error for missing RESOURCE_URL")
	}
}
