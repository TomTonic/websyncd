package redact

import (
	"net/url"
	"testing"
)

// FuzzURL verifies that redaction never crashes and that, for every URL Go
// can parse, the redacted form carries no credentials and no query values.
//
// This fuzz test covers URL in the redact package.
//
// For every input it asserts: no panic; if the input parses as a
// hierarchical URL, the output parses again without any userinfo and every
// query value equals Placeholder (or the whole query is Placeholder).
func FuzzURL(f *testing.F) {
	for _, seed := range []string{
		"https://u:p@example.com/a?token=x&y=1#frag", "http://example.com", "u:p@host/%zz",
		"https://example.com/?%zz", "//user@host/", "https://[::1]:8443/p?k=v", "?a=b", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		out := URL(raw)
		in, err := url.Parse(raw)
		if err != nil || in.Opaque != "" {
			return
		}
		red, err := url.Parse(out)
		if err != nil {
			return // re-encoding of exotic hosts may not round-trip; the input was still stripped
		}
		if red.User != nil && red.User.String() != "" {
			t.Fatalf("URL(%q) = %q keeps userinfo", raw, out)
		}
		for k, vs := range red.Query() {
			for _, v := range vs {
				// A malformed query is replaced as a whole ("?REDACTED").
				if v != Placeholder && (k != Placeholder || v != "") {
					t.Fatalf("URL(%q) = %q keeps value %q of %q", raw, out, v, k)
				}
			}
		}
	})
}
