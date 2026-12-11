package httpclient

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
)

// TestAltAddrRewritesPortOnly verifies that websyncd connects to the UDP port
// an origin advertises for HTTP/3, while still talking to the same host.
//
// This test covers the dial-address rewrite used by the HTTP/3 transport of
// the httpclient package.
//
// It checks rewriting with an advertised port, IPv6 literals, and that
// addresses stay unchanged without an advertisement or when unparsable.
func TestAltAddrRewritesPortOnly(t *testing.T) {
	cases := []struct {
		name string
		port string
		addr string
		want string
	}{
		{"advertised port replaces origin port", "8443", "example.com:443", "example.com:8443"},
		{"ipv6 literal keeps brackets", "8443", "[::1]:443", "[::1]:8443"},
		{"no advertisement keeps address", "", "example.com:443", "example.com:443"},
		{"unparsable address is kept", "8443", "example.com", "example.com"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.port != "" {
				ctx = withAltPort(ctx, tc.port)
			}
			if got := altAddr(ctx, tc.addr); got != tc.want {
				t.Fatalf("altAddr(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

// TestAltSvcTransportPassesAdvertisedPort verifies that the advertised
// HTTP/3 port of an origin reaches the QUIC dialer.
//
// This test covers altSvcTransport.RoundTrip in the httpclient package.
//
// It caches an h3 advertisement on port 8443 for an origin served on 443 and
// asserts that the HTTP/3 request carries that port in its context.
func TestAltSvcTransportPassesAdvertisedPort(t *testing.T) {
	cache := newAltSvcCache()
	cache.store("https://example.com:443", "8443", time.Hour)
	var gotAddr string
	tr := &altSvcTransport{
		tcp: &stubTransport{fn: func(*http.Request) (*http.Response, error) {
			t.Fatal("TCP transport must not be used")
			return nil, nil
		}},
		h3: &stubTransport{fn: func(req *http.Request) (*http.Response, error) {
			gotAddr = altAddr(req.Context(), "example.com:443")
			return okResp("h3", nil), nil
		}},
		cache: cache,
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip error = %v", err)
	}
	_ = resp.Body.Close()
	if gotAddr != "example.com:8443" {
		t.Fatalf("dial address = %q, want example.com:8443", gotAddr)
	}
}

// TestHTTP3UpgradeToDifferentPort verifies end to end that a server which
// serves HTTP/1.1+TLS on one port and advertises HTTP/3 on another UDP port
// is actually reached over HTTP/3 after the first request.
//
// This test covers the Alt-Svc upgrade path of the httpclient package with
// a real QUIC server on the loopback interface.
//
// The first request must use TCP and learn the advertisement; the second
// request must arrive over HTTP/3 on the advertised port.
func TestHTTP3UpgradeToDifferentPort(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	tcpSrv := httptest.NewUnstartedServer(nil)
	tcpSrv.StartTLS()
	defer tcpSrv.Close()

	udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skipf("UDP not available: %v", err)
	}
	h3Srv := &http3.Server{
		Handler:   handler,
		TLSConfig: http3.ConfigureTLSConfig(&tls.Config{Certificates: tcpSrv.TLS.Certificates, MinVersion: tls.VersionTLS13}),
	}
	go func() { _ = h3Srv.Serve(udpConn) }()
	defer func() { _ = h3Srv.Close() }()

	udpPort := strconv.Itoa(udpConn.LocalAddr().(*net.UDPAddr).Port)
	tcpSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Alt-Svc", `h3=":`+udpPort+`"; ma=60`)
		handler(w, r)
	})

	rootCAs := tcpSrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	client, closeFn := newClient(5*time.Second, true, &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12})
	defer func() { _ = closeFn() }()

	for i, want := range []int{1, 3} {
		resp, err := client.Get(tcpSrv.URL)
		if err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != want {
			t.Fatalf("request %d used %s, want HTTP/%d", i+1, resp.Proto, want)
		}
	}
}
