// Package httpclient provides an HTTP client factory with optional HTTP/3
// support via Alt-Svc-based auto-upgrade.
package httpclient

import (
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/TomTonic/websyncd/internal/redact"
	"github.com/TomTonic/websyncd/internal/version"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

const (
	// quicHandshakeTimeout caps the QUIC handshake; quic-go's default is 5s.
	quicHandshakeTimeout = 5 * time.Second
	// quicMaxIdleTimeout closes a QUIC connection after this long without
	// any packet from the peer; keep-alives prevent this on healthy links.
	quicMaxIdleTimeout = 60 * time.Second
	// quicKeepAlivePeriod keeps idle QUIC connections (event streams) open.
	quicKeepAlivePeriod = 15 * time.Second
)

// Doer is the minimal HTTP client interface required by websyncd.
// Any *http.Client satisfies this interface. Accepting Doer instead of a
// concrete type allows tests to inject fake transports without a live network.
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// CloseFunc releases resources held by the HTTP client returned by New.
// Callers must invoke CloseFunc (typically via defer) when the client is no
// longer needed. When HTTP/3 is disabled the returned CloseFunc is a no-op.
type CloseFunc func() error

// New constructs an HTTP client suitable for the given configuration.
//
// timeout is HTTP_TIMEOUT. It is not a cap on the total request duration:
// it bounds connection setup (TCP dial, TLS and QUIC handshakes), the wait
// for the response headers, and, for the response body, the time without
// any incoming data (stall timeout). A download or event stream that keeps
// receiving data may therefore run much longer than timeout. Requests whose
// context was marked with WithStreaming have no body stall timeout at all.
// A timeout produces an error wrapping ErrTimeout. A non-positive timeout
// disables these limits.
//
// Every request carries the User-Agent "websyncd/<version> (+<project URL>)"
// unless the caller sets one.
//
// Redirects are followed up to 10 hops, but never from https to http: such
// a downgrade fails with an error wrapping ErrInsecureRedirect.
//
// enableHTTP3, when true (the default), wraps the TCP transport with an
// Alt-Svc-aware RoundTripper: the first request to an origin uses TCP; if the
// response carries an Alt-Svc header advertising h3 the origin is promoted to
// HTTP/3 for subsequent requests. A per-origin cooldown prevents repeated
// QUIC attempts when UDP is blocked.
//
// Errors returned by the Doer have credentials and query values of the
// request URL redacted (see redact.Error), so they can be logged safely.
//
// Returns a Doer for making requests and a
// CloseFunc that must be called on shutdown to release transport resources.
// The CloseFunc is safe to call multiple times.
//
// Typical usage:
//
//	client, closeClient := httpclient.New(cfg.HTTPTimeout, cfg.EnableHTTP3)
//	defer closeClient()
func New(timeout time.Duration, enableHTTP3 bool) (Doer, CloseFunc) {
	c, closeFn := newClient(timeout, enableHTTP3, nil)
	return &redactingClient{c}, closeFn
}

// redactingClient redacts URLs in the errors of the wrapped client, because
// net/http embeds the full request URL, including query tokens, in them.
type redactingClient struct {
	*http.Client
}

// Do sends req like http.Client.Do and redacts the URL in a returned error.
func (c *redactingClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.Client.Do(req)
	return resp, redact.Error(err)
}

// newClient builds the client for New; tlsConfig (nil for system roots)
// exists so tests can trust the certificates of local test servers.
func newClient(timeout time.Duration, enableHTTP3 bool, tlsConfig *tls.Config) (*http.Client, CloseFunc) {
	tcp := newTCPTransport(timeout)
	if tlsConfig != nil {
		tcp.TLSClientConfig = tlsConfig.Clone()
	}
	var transport http.RoundTripper = tcp
	closeFn := func() error { return nil }

	if enableHTTP3 {
		h3Transport := &http3.Transport{QUICConfig: newQUICConfig(timeout), TLSClientConfig: tlsConfig, Dial: dialH3}
		transport = &altSvcTransport{
			tcp:   transport,
			h3:    h3Transport,
			cache: newAltSvcCache(),
		}
		closeFn = h3Transport.Close
	}

	client := &http.Client{
		Transport: &userAgentTransport{
			next:      &timeoutTransport{next: transport, timeout: timeout},
			userAgent: version.UserAgent(),
		},
		CheckRedirect: checkRedirect,
	}
	return client, closeFn
}

// newTCPTransport clones the default transport (proxy support, HTTP/2,
// connection pooling) and bounds connection setup and the header phase by
// timeout.
func newTCPTransport(timeout time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // DefaultTransport is always *http.Transport
	if timeout > 0 {
		dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
		t.DialContext = dialer.DialContext
		t.TLSHandshakeTimeout = timeout
		t.ResponseHeaderTimeout = timeout
	}
	return t
}

// newQUICConfig bounds the QUIC handshake so that a blocked UDP path fails
// early enough to leave time for the TCP fallback within the same header
// budget, and keeps idle connections (event streams) alive with keep-alives.
func newQUICConfig(timeout time.Duration) *quic.Config {
	handshake := quicHandshakeTimeout
	if timeout > 0 && timeout/2 < handshake {
		handshake = timeout / 2
	}
	return &quic.Config{
		HandshakeIdleTimeout: handshake,
		MaxIdleTimeout:       quicMaxIdleTimeout,
		KeepAlivePeriod:      quicKeepAlivePeriod,
	}
}
