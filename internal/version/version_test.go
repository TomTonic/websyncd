package version

import (
	"runtime/debug"
	"strings"
	"testing"
)

func withBuildInfo(t *testing.T, bi *debug.BuildInfo, version, commit, date string) {
	t.Helper()
	oldRead, oldV, oldC, oldD := readBuildInfo, Version, Commit, Date
	t.Cleanup(func() { readBuildInfo, Version, Commit, Date = oldRead, oldV, oldC, oldD })
	readBuildInfo = func() (*debug.BuildInfo, bool) { return bi, bi != nil }
	Version, Commit, Date = version, commit, date
}

func vcsInfo(modVersion, rev, tm, modified string) *debug.BuildInfo {
	return &debug.BuildInfo{
		Main: debug.Module{Version: modVersion},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: rev},
			{Key: "vcs.time", Value: tm},
			{Key: "vcs.modified", Value: modified},
		},
	}
}

// TestGet verifies that operators can always tell which websyncd build is
// running, whether it came from a release pipeline, go install, or a local
// checkout.
//
// This test covers the version package, which feeds --version, the startup
// log line and the User-Agent header.
//
// It checks precedence of linker-injected values over build information,
// the module-version and VCS fallbacks, the dirty marker, and the "dev"
// default.
func TestGet(t *testing.T) {
	cases := []struct {
		name                string
		bi                  *debug.BuildInfo
		ldVersion, ldC, ldD string
		wantV, wantC, wantD string
	}{
		{"linker values win", vcsInfo("v0.9.0", "abc", "t1", "true"), "v1.0.0", "def", "t2", "v1.0.0", "def", "t2"},
		{"module version from go install", vcsInfo("v1.2.3", "", "", ""), "", "", "", "v1.2.3", "", ""},
		{"devel module version becomes dev", vcsInfo("(devel)", "abc", "t1", "false"), "", "", "", "dev", "abc", "t1"},
		{"modified checkout is marked dirty", vcsInfo("(devel)", "abc", "t1", "true"), "", "", "", "dev", "abc-dirty", "t1"},
		{"no build info is dev", nil, "", "", "", "dev", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withBuildInfo(t, tc.bi, tc.ldVersion, tc.ldC, tc.ldD)
			got := Get()
			if got.Version != tc.wantV || got.Commit != tc.wantC || got.Date != tc.wantD {
				t.Fatalf("Get() = %+v, want {%s %s %s}", got, tc.wantV, tc.wantC, tc.wantD)
			}
		})
	}
}

// TestInfoString verifies the human-readable version line printed by
// websyncd --version.
//
// This test covers Info.String in the version package.
//
// It checks the full form with shortened commit and the minimal form
// without commit and date.
func TestInfoString(t *testing.T) {
	cases := []struct {
		name string
		info Info
		want string
	}{
		{"full", Info{"v1.0.0", "0123456789abcdef", "2026-01-01T00:00:00Z"}, "websyncd v1.0.0 (commit 0123456789ab, built 2026-01-01T00:00:00Z)"},
		{"dirty commit keeps marker", Info{"dev", "0123456789abcdef-dirty", ""}, "websyncd dev (commit 0123456789ab-dirty)"},
		{"version only", Info{Version: "dev"}, "websyncd dev"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.String(); got != tc.want {
				t.Fatalf("String() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestUserAgent verifies that upstream servers can identify websyncd and
// reach the project from the User-Agent header.
//
// This test covers UserAgent in the version package.
//
// It asserts the "websyncd/<version> (+<project URL>)" format.
func TestUserAgent(t *testing.T) {
	withBuildInfo(t, nil, "v1.0.0", "", "")
	if got, want := UserAgent(), "websyncd/v1.0.0 (+"+ProjectURL+")"; got != want {
		t.Fatalf("UserAgent() = %q, want %q", got, want)
	}
	if !strings.HasPrefix(UserAgent(), "websyncd/") {
		t.Fatal("User-Agent must start with product token")
	}
}
