package httpclient

import (
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func redirectTo(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}
}

func okHandler(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

// tlsTestClient returns a websyncd client that trusts the given TLS test
// server's certificate.
func tlsTestClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	roots := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	client, closeFn := newClient(5*time.Second, false, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
	t.Cleanup(func() { _ = closeFn() })
	return client
}

// TestRedirectPolicy verifies that a resource configured with https is never
// silently downloaded over plain http because of a redirect, while ordinary
// redirects keep working.
//
// This test covers the redirect policy of the httpclient package, which is
// used for the resource download and the event stream.
//
// It runs real http and https test servers and checks downgrade refusal
// (directly and later in the chain), upgrade and same-scheme redirects, and
// the redirect limit.
func TestRedirectPolicy(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(okHandler))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(okHandler))
	defer secure.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/to-http", redirectTo(plain.URL+"/?token=secret"))
	mux.HandleFunc("/to-https", redirectTo(secure.URL))
	mux.HandleFunc("/self", redirectTo("/ok"))
	mux.HandleFunc("/ok", okHandler)
	mux.HandleFunc("/loop", redirectTo("/loop"))
	secureRedir := httptest.NewTLSServer(mux)
	defer secureRedir.Close()
	plainRedir := httptest.NewServer(mux)
	defer plainRedir.Close()
	// http -> https -> http: the downgrade happens on the second hop.
	plainChain := httptest.NewServer(redirectTo(secureRedir.URL + "/to-http"))
	defer plainChain.Close()

	client := tlsTestClient(t, secureRedir)
	// All httptest TLS servers share one test certificate.
	cases := []struct {
		name    string
		url     string
		wantErr error
		errText string
	}{
		{"https to http is refused", secureRedir.URL + "/to-http", ErrInsecureRedirect, ""},
		{"downgrade later in the chain is refused", plainChain.URL, ErrInsecureRedirect, ""},
		{"http to https is followed", plainRedir.URL + "/to-https", nil, ""},
		{"https to https is followed", secureRedir.URL + "/self", nil, ""},
		{"http to http is followed", plainRedir.URL + "/self", nil, ""},
		{"redirect loop stops after limit", secureRedir.URL + "/loop", nil, "stopped after 10 redirects"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.Get(tc.url)
			if resp != nil {
				_ = resp.Body.Close()
			}
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.errText != "":
				if err == nil || !strings.Contains(err.Error(), tc.errText) {
					t.Fatalf("err = %v, want %q", err, tc.errText)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
