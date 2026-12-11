package httpclient

import (
	"strconv"
	"testing"
	"time"
)

// FuzzParseAltSvc verifies that arbitrary Alt-Svc headers from untrusted
// servers never crash websyncd and only yield usable HTTP/3 entries.
//
// This fuzz test covers parseAltSvc and splitDirectives in the httpclient
// package.
//
// For every input it asserts: no panic; if an entry is returned, its port is
// a number in 1..65535 and its max-age is positive and at most 7 days.
func FuzzParseAltSvc(f *testing.F) {
	for _, seed := range []string{
		`h3=":443"; ma=86400`, `h2=":443", h3=":8443"; ma=60`, `h3="alt.example:443"`,
		`h3=":0"`, `h3=":65536"`, `h3=":443"; ma=99999999999999999999`, `clear`,
		`h3=":443"; ma=-1, h3=":444"`, `"`, `h3="`, `,,,`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, header string) {
		port, maxAge, ok := parseAltSvc(header)
		if !ok {
			return
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			t.Fatalf("parseAltSvc(%q) returned invalid port %q", header, port)
		}
		if maxAge <= 0 || maxAge > time.Duration(altSvcMaxMaSecs)*time.Second {
			t.Fatalf("parseAltSvc(%q) returned max-age %s out of range", header, maxAge)
		}
	})
}
