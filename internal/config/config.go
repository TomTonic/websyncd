// Package config loads and validates websyncd runtime configuration from
// environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	urlpkg "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/TomTonic/websyncd/internal/redact"
)

// minPollInterval is the smallest accepted POLL_INTERVAL; polling is driven
// by the daemon's 5s heartbeat tick.
const minPollInterval = 5 * time.Second

// Config holds the runtime configuration for websyncd, populated from environment
// variables via LoadFromEnv. All fields are read-only after construction; do not
// mutate a Config that has been passed to app.Run.
//
// Each field corresponds to the environment variable named in its comment;
// the README documents semantics and defaults.
type Config struct {
	ResourceURL              string        // RESOURCE_URL
	OutputPath               string        // OUTPUT_PATH
	PollInterval             time.Duration // POLL_INTERVAL
	HTTPTimeout              time.Duration // HTTP_TIMEOUT
	WebhookAddr              string        // WEBHOOK_ADDR; empty disables the webhook
	ResourceEventURL         string        // RESOURCE_EVENT_URL; empty disables SSE
	EnableHTTP3              bool          // ENABLE_HTTP3
	HeartbeatAddr            string        // HEARTBEAT_ADDR; empty disables the probes
	DownloadProgressInterval time.Duration // DOWNLOAD_PROGRESS_INTERVAL
	MaxDownloadBytes         int64         // MAX_DOWNLOAD_BYTES; 0 means no limit
	OutputFileAttributesSet  bool          // OUTPUT_FILE_ATTRIBUTES was set
	OutputFileMode           os.FileMode   // mode from OUTPUT_FILE_ATTRIBUTES, default 0644
	OutputFileUID            int           // uid from OUTPUT_FILE_ATTRIBUTES
	OutputFileGID            int           // gid from OUTPUT_FILE_ATTRIBUTES
	InContainer              bool          // WEBSYNCD_IN_CONTAINER; set by the container image
	LogLevel                 string        // LOG_LEVEL: LogLevelInfo (default) or LogLevelDebug
	// Warnings lists non-fatal configuration problems, such as deprecated
	// variables, that the daemon should log at startup.
	Warnings []string
}

// Log levels accepted in LOG_LEVEL.
const (
	// LogLevelInfo logs one line per sync and state changes (default).
	LogLevelInfo = "info"
	// LogLevelDebug additionally logs every step of each sync.
	LogLevelDebug = "debug"
)

// LoadFromEnv constructs a Config by reading well-known environment variables.
//
// Required variables: RESOURCE_URL and OUTPUT_PATH. Optional variables and
// their defaults are documented in the project README. An optional variable
// that is unset or empty uses its default; a variable that is set to a value
// that does not parse (for example POLL_INTERVAL=30 without unit,
// MAX_DOWNLOAD_BYTES=10XB or ENABLE_HTTP3=flase) is an error, so a typo can
// never silently change behavior or disable a safety limit.
//
// HTTP/3 Auto-Upgrade is enabled by default; set ENABLE_HTTP3=false to opt out
// (useful if QUIC is blocked on the network or causes compatibility issues).
//
// Returns a fully populated Config on success. On failure it returns an
// error that lists every missing or invalid variable, one per line, each
// message starting with the variable name.
//
// Typical call site is app.LoadConfigFromEnv, which delegates here and is the
// recommended entry point from main.
func LoadFromEnv() (Config, error) {
	cfg := Config{
		ResourceURL:      os.Getenv("RESOURCE_URL"),
		OutputPath:       os.Getenv("OUTPUT_PATH"),
		WebhookAddr:      envString("WEBHOOK_ADDR", ""),
		ResourceEventURL: envString("RESOURCE_EVENT_URL", ""),
		HeartbeatAddr:    envString("HEARTBEAT_ADDR", ""),
		OutputFileMode:   0o644,
	}
	errs := loadRequired(&cfg)
	errs = append(errs, loadOptional(&cfg)...)
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// loadRequired validates the required variables and the optional URLs and
// listen addresses that were already read as strings.
func loadRequired(cfg *Config) []error {
	var errs []error
	if cfg.ResourceURL == "" {
		errs = append(errs, fmt.Errorf("RESOURCE_URL is required"))
	} else if err := validateURL(cfg.ResourceURL, "RESOURCE_URL"); err != nil {
		errs = append(errs, err)
	}
	if cfg.OutputPath == "" {
		errs = append(errs, fmt.Errorf("OUTPUT_PATH is required"))
	}
	if cfg.ResourceEventURL != "" {
		if err := validateURL(cfg.ResourceEventURL, "RESOURCE_EVENT_URL"); err != nil {
			errs = append(errs, err)
		}
	}
	if err := validateAddr(cfg.WebhookAddr, "WEBHOOK_ADDR"); err != nil {
		errs = append(errs, err)
	}
	if err := validateAddr(cfg.HeartbeatAddr, "HEARTBEAT_ADDR"); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// loadOptional parses the typed optional variables; each invalid value adds
// one error.
func loadOptional(cfg *Config) []error {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	var err error
	cfg.PollInterval, err = envDuration("POLL_INTERVAL", time.Hour)
	add(err)
	if err == nil && cfg.PollInterval < minPollInterval {
		add(fmt.Errorf("POLL_INTERVAL: value %s is too small; minimum is %s", cfg.PollInterval, minPollInterval))
	}
	cfg.HTTPTimeout, err = envDuration("HTTP_TIMEOUT", 30*time.Second)
	add(err)
	if os.Getenv("LOCK_TTL") != "" {
		cfg.Warnings = append(cfg.Warnings, "LOCK_TTL is deprecated and ignored: the instance lock is released by the operating system as soon as the holding process exits")
	}
	cfg.DownloadProgressInterval, err = envDuration("DOWNLOAD_PROGRESS_INTERVAL", 5*time.Second)
	add(err)
	cfg.EnableHTTP3, err = envBool("ENABLE_HTTP3", true)
	add(err)
	cfg.MaxDownloadBytes, err = envSize("MAX_DOWNLOAD_BYTES", 0)
	add(err)
	cfg.InContainer, err = envBool("WEBSYNCD_IN_CONTAINER", false)
	add(err)
	cfg.LogLevel, err = envChoice("LOG_LEVEL", LogLevelInfo, LogLevelInfo, LogLevelDebug)
	add(err)

	if attrsRaw := strings.TrimSpace(os.Getenv("OUTPUT_FILE_ATTRIBUTES")); attrsRaw != "" {
		uid, gid, mode, parseErr := parseOutputFileAttributes(attrsRaw)
		add(parseErr)
		if parseErr == nil {
			cfg.OutputFileAttributesSet = true
			cfg.OutputFileUID = uid
			cfg.OutputFileGID = gid
			cfg.OutputFileMode = mode
		}
	}
	return errs
}

// parseOutputFileAttributes parses OUTPUT_FILE_ATTRIBUTES in the format
// "uid:gid:mode", where mode is an octal permission value like 0644.
func parseOutputFileAttributes(v string) (uid int, gid int, mode os.FileMode, err error) {
	parts := strings.Split(v, ":")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("OUTPUT_FILE_ATTRIBUTES must be in format uid:gid:mode")
	}

	uid, err = strconv.Atoi(parts[0])
	if err != nil || uid < 0 {
		return 0, 0, 0, fmt.Errorf("OUTPUT_FILE_ATTRIBUTES: invalid uid %q", parts[0])
	}

	gid, err = strconv.Atoi(parts[1])
	if err != nil || gid < 0 {
		return 0, 0, 0, fmt.Errorf("OUTPUT_FILE_ATTRIBUTES: invalid gid %q", parts[1])
	}

	parsedMode, err := strconv.ParseUint(parts[2], 8, 32)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("OUTPUT_FILE_ATTRIBUTES: invalid mode %q", parts[2])
	}
	if parsedMode > 0o7777 {
		return 0, 0, 0, fmt.Errorf("OUTPUT_FILE_ATTRIBUTES: mode %q out of range", parts[2])
	}

	return uid, gid, os.FileMode(parsedMode), nil
}

// validateURL ensures the provided string is an absolute HTTP(S) URL with a host.
func validateURL(s, name string) error {
	if s == "" {
		return fmt.Errorf("%s is required", name)
	}
	u, err := urlpkg.ParseRequestURI(s)
	if err != nil {
		// The url.Error of the parser repeats the raw URL; report only its
		// cause next to the redacted URL.
		var ue *urlpkg.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s: invalid URL %q: %w", name, redact.URL(s), err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s: unsupported URL scheme %q", name, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%s: missing host in URL %q", name, redact.URL(s))
	}
	return nil
}

// validateAddr ensures the provided address is either empty or in host:port
// format where host is empty or an IP address and port is a valid numeric port.
func validateAddr(s, name string) error {
	if s == "" {
		return nil
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("%s: invalid address %q: %w", name, s, err)
	}
	if port == "" {
		return fmt.Errorf("%s: missing port in address %q", name, s)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return fmt.Errorf("%s: invalid port in address %q", name, s)
	}
	if host != "" {
		// Accept IP addresses or hostnames (e.g. localhost, my-host.example).
		if ip := net.ParseIP(host); ip != nil {
			return nil
		}
		if !isValidHostname(host) {
			return fmt.Errorf("%s: invalid host in address %q", name, host)
		}
	}
	return nil
}

// isValidHostname performs a conservative syntactic check for DNS hostnames.
// It accepts labels of 1-63 chars, total length <=255, letters, digits and hyphen
// and disallows labels starting/ending with a hyphen. A trailing dot is allowed.
func isValidHostname(h string) bool {
	if h == "" {
		return false
	}
	// Allow and strip a trailing dot (FQDN)
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 255 {
		return false
	}
	parts := strings.Split(h, ".")
	for _, label := range parts {
		if label == "" || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range label {
			if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' {
				continue
			}
			return false
		}
	}
	return true
}
