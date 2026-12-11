package httpclient

import "net/http"

// userAgentTransport sets websyncd's User-Agent on every request that does
// not carry one, instead of Go's default "Go-http-client/…", which some CDNs
// throttle and which does not tell upstream operators who is calling.
type userAgentTransport struct {
	next      http.RoundTripper
	userAgent string
}

// RoundTrip implements http.RoundTripper. The request is cloned before its
// headers are changed, as the RoundTripper contract requires.
func (t *userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") != "" {
		return t.next.RoundTrip(req)
	}
	r := req.Clone(req.Context())
	r.Header.Set("User-Agent", t.userAgent)
	return t.next.RoundTrip(r)
}
