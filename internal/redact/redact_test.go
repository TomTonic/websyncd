package redact

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// TestURL verifies that credentials and access tokens in configured URLs
// never reach logs, while the URL stays recognizable for operators.
//
// This test covers the URL redaction helper of the redact package, used by
// the app, syncer, config and httpclient packages.
//
// It checks userinfo removal, query value replacement with kept parameter
// names, fragment removal, URLs without secrets, and malformed input.
func TestURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"userinfo and query values are removed", "https://user:pass@example.com/feed?token=abc&x=1", "https://example.com/feed?token=REDACTED&x=REDACTED"},
		{"repeated keys are listed once", "https://example.com/?a=1&a=2", "https://example.com/?a=REDACTED"},
		{"fragment is dropped", "https://example.com/p#secret", "https://example.com/p"},
		{"plain url is unchanged", "http://example.com:8080/data.json", "http://example.com:8080/data.json"},
		{"user without password is removed", "https://token@example.com/", "https://example.com/"},
		{"unparsable url is cut at query", "https://u:p@exa mple.com/%zz?token=abc", "https://exa mple.com/%zz"},
		{"unparsable url without scheme loses userinfo", "u:p@host/%zz", "host/%zz"},
		{"hostless url with credentials in path is stripped", "//:@//a:b@x/?t=1", "x/"},
		{"scheme-like text later in the string is not a scheme", "//0@/://", "/://"},
		{"invalid scheme is not kept", "1x://u:p@h/%zz", "h/%zz"},
		{"malformed query is replaced entirely", "https://example.com/?%zz", "https://example.com/?REDACTED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := URL(tc.in); got != tc.want {
				t.Fatalf("URL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestError verifies that HTTP client errors returned to the daemon do not
// leak secrets of the requested URL, while error inspection keeps working.
//
// This test covers the error redaction helper of the redact package.
//
// It redacts a direct *url.Error and one wrapped by fmt.Errorf and asserts
// that the secret is gone, the cause is still detectable with errors.Is,
// and that nil and unrelated errors pass through unchanged.
func TestError(t *testing.T) {
	const raw = "https://user:pass@example.com/feed?token=s3cr3t" //nolint:gosec // G101: fake credentials to test redaction
	base := &url.Error{Op: "Get", URL: raw, Err: context.DeadlineExceeded}

	cases := []struct {
		name string
		err  error
	}{
		{"direct url.Error", base},
		{"wrapped url.Error", fmt.Errorf("sync: %w", base)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Error(tc.err)
			msg := got.Error()
			if strings.Contains(msg, "s3cr3t") || strings.Contains(msg, "pass") {
				t.Fatalf("error leaks secrets: %s", msg)
			}
			if !strings.Contains(msg, "token=REDACTED") {
				t.Fatalf("error lost URL context: %s", msg)
			}
			if !errors.Is(got, context.DeadlineExceeded) {
				t.Fatalf("errors.Is lost the cause: %v", got)
			}
			var ue *url.Error
			if !errors.As(got, &ue) {
				t.Fatalf("errors.As lost *url.Error: %v", got)
			}
		})
	}
	if Error(nil) != nil {
		t.Fatal("Error(nil) must be nil")
	}
	plain := errors.New("plain")
	if Error(plain) != plain {
		t.Fatal("unrelated errors must pass through unchanged")
	}
}
