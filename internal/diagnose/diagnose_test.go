package diagnose

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/TomTonic/websyncd/internal/httpclient"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// netTimeout is a net.Error that reports a timeout, like a dial timeout.
type netTimeout struct{}

func (netTimeout) Error() string   { return "i/o timeout" }
func (netTimeout) Timeout() bool   { return true }
func (netTimeout) Temporary() bool { return true }

// get wraps err the way net/http reports a failed GET.
func get(err error) error {
	return &url.Error{Op: "Get", URL: "https://files.example.com/list.txt", Err: err}
}

func dialErr(err error) error {
	return get(&net.OpError{Op: "dial", Net: "tcp", Err: err})
}

// TestExplain verifies that each common reason for a failed sync is told to
// the operator in plain words with the technical detail and concrete
// advice, instead of a raw Go error.
//
// This test covers Explain in the diagnose package, which app applies to
// every failed sync before logging it.
//
// For each error class it builds the error as the standard library or
// websyncd produce it and checks the summary and the advice.
func TestExplain(t *testing.T) {
	c := Context{ //nolint:gosec // G101: fake credentials that must be redacted
		ResourceURL: "https://user:pw@files.example.com/list.txt?token=x",
		HTTPTimeout: 30 * time.Second,
		Now:         func() time.Time { return time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC) },
	}
	cases := []struct {
		name    string
		err     error
		inCtr   bool
		summary string
		advice  string
	}{
		{"unknown host", get(&net.DNSError{Name: "files.example.com", IsNotFound: true}), false,
			"cannot resolve host files.example.com: the name does not exist", "check the host name in RESOURCE_URL"},
		{"unknown host in a container", get(&net.DNSError{Name: "files.example.com", IsNotFound: true}), true,
			"the name does not exist", "dns: in compose"},
		{"DNS server not answering", get(&net.DNSError{Name: "files.example.com", IsTimeout: true}), false,
			"no answer from the DNS server", "/etc/resolv.conf"},
		{"DNS server not answering in a container", get(&net.DNSError{Name: "files.example.com", IsTimeout: true}), true,
			"no answer from the DNS server", "container network"},
		{"connection refused", dialErr(&os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}), false,
			"cannot connect to files.example.com:443: connection refused", "no server is listening there"},
		{"network unreachable", dialErr(&os.SyscallError{Syscall: "connect", Err: syscall.ENETUNREACH}), false,
			"the network or host is unreachable", "IPv6"},
		{"host unreachable", dialErr(&os.SyscallError{Syscall: "connect", Err: syscall.EHOSTUNREACH}), false,
			"the network or host is unreachable", "routing"},
		{"connect timeout", dialErr(netTimeout{}), false,
			"cannot connect to files.example.com:443: no answer", "HTTPS_PROXY"},
		{"unknown certificate authority", get(x509.UnknownAuthorityError{}), true,
			"is not trusted: it is signed by an unknown authority", "SSL_CERT_FILE (or SSL_CERT_DIR) to it (mount the file into the container)"},
		{"expired certificate", get(x509.CertificateInvalidError{Reason: x509.Expired}), false,
			"has expired or is not yet valid", "local time of this host: Fri, 11 Dec 2026 12:00:00 UTC"},
		{"wrong host name", get(x509.HostnameError{Host: "files.example.com", Certificate: &x509.Certificate{}}), false,
			"is issued for a different host name", "use the host name the certificate is issued for"},
		{"TLS on a plain port", get(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}), false,
			"files.example.com:443 does not speak TLS on this port", "use http://"},
		{"plain HTTP answer to HTTPS", get(errors.New("http: server gave HTTP response to HTTPS client")), false,
			"does not speak TLS on this port", "use http://"},
		{"TLS alert", get(tls.AlertError(70)), false,
			"the TLS handshake with files.example.com failed", "newer TLS version"},
		{"HTTP/3 failure", get(&quic.IdleTimeoutError{}), false,
			"the HTTP/3 (QUIC) connection to files.example.com failed", "ENABLE_HTTP3=false"},
		{"timeout", get(fmt.Errorf("%w: no response headers within 30s", httpclient.ErrTimeout)), false,
			"files.example.com did not respond in time (HTTP_TIMEOUT 30s)", "raise HTTP_TIMEOUT"},
		{"insecure redirect", get(fmt.Errorf("%w: https://a -> http://b", httpclient.ErrInsecureRedirect)), false,
			"redirects from https to unencrypted http", "final https address"},
		{"401", &syncer.StatusError{Method: "GET", URL: "u", StatusCode: 401, Status: "401 Unauthorized"}, false,
			"the server refused access to https://files.example.com/list.txt?token=REDACTED (401 Unauthorized)", "credentials"},
		{"404", &syncer.StatusError{Method: "GET", URL: "u", StatusCode: 404, Status: "404 Not Found"}, false,
			"the server has no resource at", "check the path in RESOURCE_URL"},
		{"429 with Retry-After", &syncer.StatusError{Method: "GET", URL: "u", StatusCode: 429, Status: "429 Too Many Requests", RetryAfter: time.Minute}, false,
			"the server limits the request rate (429 Too Many Requests)", "this time the server asked for 1m"},
		{"503", &syncer.StatusError{Method: "GET", URL: "u", StatusCode: 503, Status: "503 Service Unavailable"}, false,
			"the server reported an error (503 Service Unavailable)", "retries automatically"},
		{"other status", &syncer.StatusError{Method: "GET", URL: "u", StatusCode: 418, Status: "418 I'm a teapot"}, false,
			"the server answered 418 I'm a teapot for", "technical detail: GET u failed: 418 I'm a teapot"},
		{"too large", &syncer.TooLargeError{Limit: 1000}, false,
			"the download is larger than MAX_DOWNLOAD_BYTES (1000 B)", "raise MAX_DOWNLOAD_BYTES"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cc := c
			cc.InContainer = tc.inCtr
			err := Explain(tc.err, cc)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("Explain(%v) = %v, want *Error", tc.err, err)
			}
			if !strings.Contains(e.Summary, tc.summary) {
				t.Fatalf("summary %q lacks %q", e.Summary, tc.summary)
			}
			report := strings.Join(e.Report(), "\n")
			if !strings.Contains(report, tc.advice) || !strings.Contains(report, "  technical detail: ") {
				t.Fatalf("report lacks %q or the technical detail:\n%s", tc.advice, report)
			}
			if !errors.Is(err, tc.err) || e.Error() != e.Summary {
				t.Fatalf("explained error does not wrap the original or Error() != Summary")
			}
			if strings.Contains(report, "pw@") || strings.Contains(report, "token=x") {
				t.Fatalf("report leaks the URL secrets:\n%s", report)
			}
		})
	}
}

// TestExplainLeavesOtherErrorsAlone verifies that errors that explain
// themselves or are not recognized reach the log unchanged.
//
// This test covers the pass-through cases of Explain.
//
// It passes nil, an error with its own report and an unknown error.
func TestExplainLeavesOtherErrorsAlone(t *testing.T) {
	if Explain(nil, Context{}) != nil {
		t.Fatal("Explain(nil) != nil")
	}
	own := &syncer.OutputAccessError{Problem: "cannot create files in /data", Err: os.ErrPermission}
	if got := Explain(own, Context{}); got != error(own) {
		t.Fatalf("Explain(OutputAccessError) = %v, want it unchanged", got)
	}
	plain := errors.New("something else")
	if got := Explain(plain, Context{}); got != plain {
		t.Fatalf("Explain(unknown) = %v, want it unchanged", got)
	}
}

// TestContextNames verifies how the advice names the server when
// RESOURCE_URL has no explicit port or cannot be parsed.
//
// This test covers the host and hostPort helpers of Context.
//
// It checks default ports for http and https, an explicit port, and the
// fallback for an unusable URL.
func TestContextNames(t *testing.T) {
	cases := []struct{ url, host, hostPort string }{
		{"http://example.com/x", "example.com", "example.com:80"},
		{"https://example.com/x", "example.com", "example.com:443"},
		{"https://example.com:8443/x", "example.com", "example.com:8443"},
		{"https://[2001:db8::1]/x", "2001:db8::1", "[2001:db8::1]:443"},
		{"::bad", "the server", "the server"},
	}
	for _, tc := range cases {
		c := Context{ResourceURL: tc.url}
		if c.host() != tc.host || c.hostPort() != tc.hostPort {
			t.Errorf("%s: host %q hostPort %q, want %q %q", tc.url, c.host(), c.hostPort(), tc.host, tc.hostPort)
		}
	}
	if (&Context{}).now().IsZero() {
		t.Error("now() without Now is zero")
	}
}
