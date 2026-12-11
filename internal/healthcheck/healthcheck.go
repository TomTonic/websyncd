// Package healthcheck implements "websyncd healthcheck", a client for the
// daemon's own probe endpoints. It lets container runtimes check the daemon
// without shipping curl or wget in the image.
package healthcheck

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// DefaultTimeout bounds a single health check request.
const DefaultTimeout = 5 * time.Second

// ProbeURL returns the URL of probe ("healthz" or "readyz") on the daemon
// listening at heartbeatAddr (the HEARTBEAT_ADDR value).
//
// Wildcard or empty hosts (":8081", "0.0.0.0:8081", "[::]:8081") are
// replaced by the matching loopback address, because the check runs on the
// same host or in the same container as the daemon. Specific hosts are kept.
//
// Returns an error for an unparsable address or an unknown probe name.
func ProbeURL(heartbeatAddr, probe string) (string, error) {
	if probe != "healthz" && probe != "readyz" {
		return "", fmt.Errorf("unknown probe %q: use healthz or readyz", probe)
	}
	host, port, err := net.SplitHostPort(heartbeatAddr)
	if err != nil {
		return "", fmt.Errorf("invalid HEARTBEAT_ADDR %q: %w", heartbeatAddr, err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/" + probe, nil
}

// Check queries the probe at url and returns nil if it answers 200 OK.
//
// ctx bounds the request; use DefaultTimeout for container health checks.
// client may be nil to use a plain http.Client. The probe's response body
// (key=value lines such as status and reason) is copied to out, so the
// container runtime shows why a check failed.
//
// Returns an error if the request fails or the status is not 200.
func Check(ctx context.Context, client *http.Client, url string, out io.Writer) error {
	if client == nil {
		client = &http.Client{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_, _ = io.WriteString(out, strings.TrimRight(string(body), "\n")+"\n")
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("probe %s returned %s", url, resp.Status)
	}
	return nil
}
