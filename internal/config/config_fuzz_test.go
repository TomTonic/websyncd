package config

import (
	"fmt"
	"net"
	"strconv"
	"testing"
)

// FuzzParseOutputFileAttributes verifies that any OUTPUT_FILE_ATTRIBUTES
// value is either rejected or yields valid owner, group and mode.
//
// This fuzz test covers parseOutputFileAttributes in the config package.
//
// For every input it asserts: no panic; on success uid and gid are not
// negative, the mode fits into 0o7777, and formatting the result and parsing
// it again gives the same values.
func FuzzParseOutputFileAttributes(f *testing.F) {
	for _, seed := range []string{"1000:1000:0644", "0:0:7777", "1:2:10000", "-1:0:644", "a:b:c", "1:2", "1:2:3:4", "", "::", "99999999999999999999:0:0"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		uid, gid, mode, err := parseOutputFileAttributes(v)
		if err != nil {
			return
		}
		if uid < 0 || gid < 0 || mode > 0o7777 {
			t.Fatalf("parseOutputFileAttributes(%q) = %d, %d, %#o", v, uid, gid, mode)
		}
		uid2, gid2, mode2, err := parseOutputFileAttributes(fmt.Sprintf("%d:%d:%o", uid, gid, mode))
		if err != nil || uid2 != uid || gid2 != gid || mode2 != mode {
			t.Fatalf("round trip of %q failed: %d:%d:%o, %v", v, uid2, gid2, mode2, err)
		}
	})
}

// FuzzValidateAddr verifies that any WEBHOOK_ADDR or HEARTBEAT_ADDR value
// that passes validation can actually be split into host and a valid port.
//
// This fuzz test covers validateAddr and isValidHostname in the config
// package.
//
// For every input it asserts: no panic; an accepted non-empty address splits
// with net.SplitHostPort into a port in 1..65535.
func FuzzValidateAddr(f *testing.F) {
	for _, seed := range []string{":8080", "127.0.0.1:80", "[::1]:9000", "localhost:1", "a-b.example.:65535", "host:0", "host", "bad_host:1", "-a:1", ":", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, addr string) {
		if validateAddr(addr, "ADDR") != nil || addr == "" {
			return
		}
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			t.Fatalf("validateAddr accepted %q but SplitHostPort fails: %v", addr, err)
		}
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			t.Fatalf("validateAddr accepted %q with port %q", addr, port)
		}
	})
}

// FuzzParseSize verifies that any MAX_DOWNLOAD_BYTES value is either
// rejected or yields a non-negative byte count without overflow.
//
// This fuzz test covers parseSize in the config package.
//
// For every input it asserts: no panic and no negative result.
func FuzzParseSize(f *testing.F) {
	for _, seed := range []string{"0", "10MiB", "10 MB", "8TiB", "9223372036854775807", "9223372036854775807KiB", "-1", "1.5GB", "kb", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		n, err := parseSize(v)
		if err == nil && n < 0 {
			t.Fatalf("parseSize(%q) = %d", v, n)
		}
	})
}
