// Package diagnose turns low-level errors of a failed sync into messages an
// operator can act on: what went wrong in plain words, the technical
// detail, and what to check or change.
package diagnose

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/TomTonic/websyncd/internal/format"
	"github.com/TomTonic/websyncd/internal/httpclient"
	"github.com/TomTonic/websyncd/internal/redact"
	"github.com/TomTonic/websyncd/internal/syncer"
)

// Context carries the configuration that the advice refers to.
type Context struct {
	// ResourceURL is RESOURCE_URL; it is shown redacted.
	ResourceURL string
	// InContainer selects advice for a container (WEBSYNCD_IN_CONTAINER).
	InContainer bool
	// HTTPTimeout is HTTP_TIMEOUT, named in timeout advice.
	HTTPTimeout time.Duration
	// Now returns the local time, shown when a certificate looks expired;
	// nil means time.Now.
	Now func() time.Time
}

// Error is an explained error: Summary says in plain words what went wrong,
// Details hold the technical cause and the advice.
type Error struct {
	// Summary is a short sentence fragment such as "cannot resolve host
	// example.com: the name does not exist".
	Summary string
	// Details are the lines logged below the summary.
	Details []string
	// Err is the original error.
	Err error
}

// Error returns the summary.
func (e *Error) Error() string { return e.Summary }

// Unwrap returns the original error.
func (e *Error) Unwrap() error { return e.Err }

// Report returns the summary followed by the indented detail lines.
func (e *Error) Report() []string {
	lines := []string{e.Summary}
	for _, d := range e.Details {
		lines = append(lines, "  "+d)
	}
	return lines
}

// Explain returns an *Error that explains err, or err itself if it is nil,
// already explains itself (it has a Report method, like
// *syncer.OutputAccessError), or is not recognized.
//
// err is the error a sync returned. c names the configuration the advice
// refers to.
//
// Recognized are DNS failures, refused, unreachable and timed-out
// connections, untrusted, expired and mismatched TLS certificates, other
// TLS and QUIC failures, HTTP timeouts, refused https-to-http redirects,
// error statuses of the server (*syncer.StatusError) and downloads over
// MAX_DOWNLOAD_BYTES (*syncer.TooLargeError).
//
// app calls Explain for every failed sync before logging it, so the log
// shows the explanation once and the probes' last_error the summary.
func Explain(err error, c Context) error {
	if err == nil {
		return nil
	}
	var r interface{ Report() []string }
	if errors.As(err, &r) {
		return err
	}
	for _, explain := range explainers {
		if e := explain(err, &c); e != nil {
			e.Err = err
			e.Details = append([]string{"technical detail: " + err.Error()}, e.Details...)
			return e
		}
	}
	return err
}

// explainers are tried in order; the first that recognizes the error wins.
// Order matters where error types nest: a timeout wraps a net error, an
// HTTP/3 failure may wrap a TLS error.
var explainers = []func(error, *Context) *Error{
	explainStatus,
	explainTooLarge,
	explainRedirect,
	explainTimeout,
	explainDNS,
	explainConnect,
	explainCertificate,
	explainTLS,
	explainQUIC,
}

func explainStatus(err error, c *Context) *Error {
	var se *syncer.StatusError
	if !errors.As(err, &se) {
		return nil
	}
	code := se.StatusCode
	switch {
	case code == 401 || code == 403:
		return &Error{Summary: fmt.Sprintf("the server refused access to %s (%s)", c.url(), se.Status), Details: []string{
			"check the credentials or the access token in RESOURCE_URL, if the server needs one",
			"some servers also refuse automated clients or certain IP addresses",
		}}
	case code == 404 || code == 410:
		return &Error{Summary: fmt.Sprintf("the server has no resource at %s (%s)", c.url(), se.Status), Details: []string{
			"check the path in RESOURCE_URL; the resource may have moved or been removed",
		}}
	case code == 429:
		return &Error{Summary: fmt.Sprintf("the server limits the request rate (%s)", se.Status), Details: []string{
			"websyncd waits at least as long as the server asks in its Retry-After header" + retryAfterNote(se.RetryAfter),
			"if this happens regularly, increase POLL_INTERVAL",
		}}
	case code >= 500:
		return &Error{Summary: fmt.Sprintf("the server reported an error (%s)", se.Status), Details: []string{
			"this is a problem on the server; websyncd retries automatically" + retryAfterNote(se.RetryAfter),
		}}
	default:
		return &Error{Summary: fmt.Sprintf("the server answered %s for %s", se.Status, c.url())}
	}
}

func retryAfterNote(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return "; this time the server asked for " + format.Duration(d)
}

func explainTooLarge(err error, _ *Context) *Error {
	var tl *syncer.TooLargeError
	if !errors.As(err, &tl) {
		return nil
	}
	return &Error{Summary: fmt.Sprintf("the download is larger than MAX_DOWNLOAD_BYTES (%s); the local file was left unchanged", format.Bytes(tl.Limit)), Details: []string{
		"if the resource has legitimately grown, raise MAX_DOWNLOAD_BYTES",
	}}
}

func explainRedirect(err error, _ *Context) *Error {
	if !errors.Is(err, httpclient.ErrInsecureRedirect) {
		return nil
	}
	return &Error{Summary: "the server redirects from https to unencrypted http, which websyncd refuses", Details: []string{
		"set RESOURCE_URL to the final https address, or ask the server operator to keep the redirect on https",
	}}
}

func explainTimeout(err error, c *Context) *Error {
	if !errors.Is(err, httpclient.ErrTimeout) {
		return nil
	}
	return &Error{Summary: fmt.Sprintf("%s did not respond in time (HTTP_TIMEOUT %s)", c.host(), format.Duration(c.HTTPTimeout)), Details: []string{
		"the server or the network is slow or overloaded; websyncd retries automatically",
		"if the server is always this slow, raise HTTP_TIMEOUT",
	}}
}

func explainDNS(err error, c *Context) *Error {
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		return nil
	}
	if dnsErr.IsNotFound {
		e := &Error{Summary: fmt.Sprintf("cannot resolve host %s: the name does not exist", dnsErr.Name), Details: []string{
			"check the host name in RESOURCE_URL",
		}}
		if c.InContainer {
			e.Details = append(e.Details, "if the name exists only in your local network, the container must use a DNS server that knows it (dns: in compose)")
		}
		return e
	}
	e := &Error{Summary: fmt.Sprintf("cannot resolve host %s: no answer from the DNS server", dnsErr.Name), Details: []string{
		"the network or the DNS server is not reachable yet; this is common right after boot and is retried automatically",
	}}
	if c.InContainer {
		e.Details = append(e.Details, "if it persists, check the DNS configuration of the container network")
	} else {
		e.Details = append(e.Details, "if it persists, check the DNS configuration of this host (/etc/resolv.conf)")
	}
	return e
}

func explainConnect(err error, c *Context) *Error {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return &Error{Summary: fmt.Sprintf("cannot connect to %s: connection refused", c.hostPort()), Details: []string{
			"no server is listening there: check host and port in RESOURCE_URL and that the server is running",
			"a firewall that rejects the connection has the same effect",
		}}
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return &Error{Summary: fmt.Sprintf("cannot connect to %s: the network or host is unreachable", c.hostPort()), Details: []string{
			"check the network connection and routing of this host or container",
			"if the server has an IPv6 address but this network has no IPv6 route, the server may only work over IPv4",
		}}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" && opErr.Timeout() {
		return &Error{Summary: fmt.Sprintf("cannot connect to %s: no answer", c.hostPort()), Details: []string{
			"a firewall may drop the connection, or the server is down",
			"if this network requires a proxy, set HTTPS_PROXY (and HTTP_PROXY)",
		}}
	}
	return nil
}

func explainCertificate(err error, c *Context) *Error {
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return &Error{Summary: fmt.Sprintf("the TLS certificate of %s is not trusted: it is signed by an unknown authority", c.host()), Details: []string{
			"if the server uses a private or self-signed certificate authority, make its certificate available and set SSL_CERT_FILE (or SSL_CERT_DIR) to it" + c.mountNote(),
			"a proxy or firewall that intercepts TLS causes the same error",
		}}
	}
	var invalid x509.CertificateInvalidError
	if errors.As(err, &invalid) && invalid.Reason == x509.Expired {
		return &Error{Summary: fmt.Sprintf("the TLS certificate of %s has expired or is not yet valid", c.host()), Details: []string{
			"local time of this host: " + c.now().Format(time.RFC1123),
			"if that time is wrong, fix the clock of the host (NTP); otherwise the server operator must renew the certificate",
		}}
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return &Error{Summary: fmt.Sprintf("the TLS certificate of %s is issued for a different host name", c.host()), Details: []string{
			"use the host name the certificate is issued for in RESOURCE_URL",
		}}
	}
	return nil
}

func explainTLS(err error, c *Context) *Error {
	var rec tls.RecordHeaderError
	// net/http reports this case only as text, not as a typed error.
	if errors.As(err, &rec) || strings.Contains(err.Error(), "server gave HTTP response to HTTPS client") {
		return &Error{Summary: fmt.Sprintf("%s does not speak TLS on this port", c.hostPort()), Details: []string{
			"use http:// instead of https://, or the port of the server's TLS endpoint, in RESOURCE_URL",
		}}
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		return &Error{Summary: fmt.Sprintf("the TLS handshake with %s failed: the server sent %q", c.host(), alert.Error()), Details: []string{
			"the server may require a newer TLS version, a client certificate, or a different host name",
		}}
	}
	return nil
}

func explainQUIC(err error, c *Context) *Error {
	var idle *quic.IdleTimeoutError
	var handshake *quic.HandshakeTimeoutError
	var transport *quic.TransportError
	var app *quic.ApplicationError
	if !errors.As(err, &idle) && !errors.As(err, &handshake) && !errors.As(err, &transport) && !errors.As(err, &app) {
		return nil
	}
	return &Error{Summary: fmt.Sprintf("the HTTP/3 (QUIC) connection to %s failed", c.host()), Details: []string{
		"UDP traffic may be blocked or throttled on this network; set ENABLE_HTTP3=false to use only HTTP/1.1 and HTTP/2",
	}}
}

// url returns RESOURCE_URL with credentials and query values redacted.
func (c *Context) url() string { return redact.URL(c.ResourceURL) }

// host returns the host of RESOURCE_URL without the port.
func (c *Context) host() string {
	if u, err := url.Parse(c.ResourceURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "the server"
}

// hostPort returns host:port of RESOURCE_URL, with the default port of
// the scheme if none is given.
func (c *Context) hostPort() string {
	u, err := url.Parse(c.ResourceURL)
	if err != nil || u.Hostname() == "" {
		return "the server"
	}
	if u.Port() != "" {
		return u.Host
	}
	port := "443"
	if u.Scheme == "http" {
		port = "80"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// mountNote adds container advice to the CA certificate hint.
func (c *Context) mountNote() string {
	if c.InContainer {
		return " (mount the file into the container)"
	}
	return ""
}

func (c *Context) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}
