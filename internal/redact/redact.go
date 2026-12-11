// Package redact removes secrets from URLs before they are written to logs,
// probe responses or error messages.
//
// Resources synced by websyncd are often protected by credentials embedded
// in the URL (https://user:pass@host/…) or by access tokens in the query
// string (?token=…). Go's net/http only masks the password of url.Error
// values; it leaves query parameters intact and does nothing for URLs that
// websyncd logs itself.
package redact

import (
	"errors"
	"net/url"
	"sort"
	"strings"
)

// Placeholder replaces every redacted query value.
const Placeholder = "REDACTED"

// URL returns raw with credentials and query values removed.
//
// raw is an absolute or relative URL as configured by the operator. The
// userinfo part (user:password@) is dropped, every query value is replaced
// by Placeholder while the parameter names are kept for diagnosis, and the
// fragment is dropped. Scheme, host, port and path are kept.
//
// If raw cannot be parsed or has no host, a best-effort string with
// everything from the first '?' or '#' and anything up to the last '@'
// removed is returned, so even malformed input does not leak secrets.
//
// Use URL for every log line and error message that contains a configured
// URL; use Error for errors returned by an HTTP client.
//
// Example:
//
//	redact.URL("https://u:p@example.com/feed?token=abc&x=1")
//	// "https://example.com/feed?token=REDACTED&x=REDACTED"
func URL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		// Opaque URLs ("user:pass@host" parsed as scheme "user") and URLs
		// without host (where a path such as "//user:pw@x" could turn into
		// userinfo when printed and parsed again) are treated like
		// unparsable ones. Configured URLs always have a host.
		return redactUnparsable(raw)
	}
	u.User = nil
	u.Fragment = ""
	u.RawFragment = ""
	if u.RawQuery != "" {
		u.RawQuery = redactQuery(u.RawQuery)
	}
	return u.String()
}

// redactQuery keeps parameter names (sorted, for stable output) and replaces
// their values.
func redactQuery(rawQuery string) string {
	values, err := url.ParseQuery(rawQuery)
	if err != nil && len(values) == 0 {
		return Placeholder
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, url.QueryEscape(k)+"="+Placeholder)
	}
	return strings.Join(parts, "&")
}

func redactUnparsable(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	prefix := ""
	if i := strings.Index(raw, "://"); i > 0 && isScheme(raw[:i]) {
		prefix, raw = raw[:i+3], raw[i+3:]
	}
	if at := strings.LastIndex(raw, "@"); at >= 0 {
		raw = raw[at+1:]
	}
	return prefix + raw
}

// isScheme reports whether s is a URL scheme per RFC 3986: a letter
// followed by letters, digits, '+', '-' or '.'.
func isScheme(s string) bool {
	for i, c := range s {
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return s != ""
}

// Error returns err with the URL of every *url.Error in its chain redacted
// via URL.
//
// err is typically returned by http.Client.Do, whose message has the form
// `Get "https://host/path?token=…": <cause>`. The returned error keeps the
// chain intact (errors.Is and errors.As still see the original causes and
// *url.Error), only the URL fields are rewritten. A nil err yields nil.
//
// Use Error at the boundary where HTTP client errors leave the httpclient
// package, so callers never have to think about redaction.
func Error(err error) error {
	var ue *url.Error
	if err == nil || !errors.As(err, &ue) {
		return err
	}
	if ue == err {
		return &url.Error{Op: ue.Op, URL: URL(ue.URL), Err: Error(ue.Err)}
	}
	// The url.Error is wrapped by other errors, which cannot be rebuilt
	// generically: rewrite the message and keep the original chain.
	return &redactedError{msg: strings.ReplaceAll(err.Error(), ue.URL, URL(ue.URL)), err: err}
}

// redactedError carries a redacted message but unwraps to the original
// error, so errors.Is/As keep working.
type redactedError struct {
	msg string
	err error
}

// Error returns the redacted message.
func (e *redactedError) Error() string { return e.msg }

// Unwrap returns the original error for errors.Is and errors.As.
func (e *redactedError) Unwrap() error { return e.err }
