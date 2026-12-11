package httpclient

import (
	"errors"
	"fmt"
	"net/http"
)

// maxRedirects matches the limit of Go's default redirect policy.
const maxRedirects = 10

// ErrInsecureRedirect is wrapped by the error returned when a redirect would
// move a request that has used https to plain http.
//
// websyncd refuses such downgrades because the operator chose TLS for the
// resource; following the redirect would silently drop integrity and
// confidentiality of the synced file.
var ErrInsecureRedirect = errors.New("refusing redirect from https to http")

// checkRedirect is the redirect policy of every websyncd client: it keeps
// Go's default limit of 10 redirects and rejects downgrades from https to
// http anywhere in the redirect chain. Only scheme and host are named in the
// error, so credentials and query parameters do not leak into logs.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Scheme == "https" {
		return nil
	}
	for _, prev := range via {
		if prev.URL.Scheme == "https" {
			return fmt.Errorf("%w: https://%s -> %s://%s", ErrInsecureRedirect, prev.URL.Host, req.URL.Scheme, req.URL.Host)
		}
	}
	return nil
}
