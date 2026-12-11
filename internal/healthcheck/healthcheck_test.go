package healthcheck

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestProbeURL verifies that the container health check finds the daemon's
// probe endpoint from the same HEARTBEAT_ADDR the daemon listens on.
//
// This test covers address translation in the healthcheck package.
//
// It checks wildcard hosts (mapped to loopback), specific hosts, IPv6, both
// probe names and invalid input.
func TestProbeURL(t *testing.T) {
	cases := []struct {
		name, addr, probe, want, wantErr string
	}{
		{"port only maps to loopback", ":8081", "healthz", "http://127.0.0.1:8081/healthz", ""},
		{"ipv4 wildcard maps to loopback", "0.0.0.0:8081", "readyz", "http://127.0.0.1:8081/readyz", ""},
		{"ipv6 wildcard maps to loopback", "[::]:8081", "healthz", "http://[::1]:8081/healthz", ""},
		{"specific host is kept", "probe.local:9000", "healthz", "http://probe.local:9000/healthz", ""},
		{"missing port is an error", "localhost", "healthz", "", "invalid HEARTBEAT_ADDR"},
		{"unknown probe is an error", ":8081", "status", "", "unknown probe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProbeURL(tc.addr, tc.probe)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ProbeURL = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// TestCheck verifies that the health check passes only for a healthy probe
// and shows the probe's explanation in its output.
//
// This test covers Check in the healthcheck package against a local server.
//
// It asserts success for 200, failure for 500 with the reason printed, and
// failure when nothing listens.
func TestCheck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, "status=ok\nprobe=liveness\n")
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "status=error\nreason=sync_stalled\n")
	}))
	defer srv.Close()

	var out bytes.Buffer
	if err := Check(context.Background(), nil, srv.URL+"/healthz", &out); err != nil {
		t.Fatalf("healthy probe: %v", err)
	}
	if !strings.Contains(out.String(), "status=ok") {
		t.Fatalf("output = %q", out.String())
	}

	out.Reset()
	if err := Check(context.Background(), srv.Client(), srv.URL+"/readyz", &out); err == nil {
		t.Fatal("unhealthy probe passed")
	}
	if !strings.Contains(out.String(), "reason=sync_stalled") {
		t.Fatalf("output does not explain the failure: %q", out.String())
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	url := closed.URL
	closed.Close()
	if err := Check(context.Background(), nil, url+"/healthz", io.Discard); err == nil {
		t.Fatal("check passed without a server")
	}
	if err := Check(context.Background(), nil, "http://bad host/", io.Discard); err == nil {
		t.Fatal("check passed with an invalid URL")
	}
}
