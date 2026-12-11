// Package version reports which websyncd build is running.
//
// Release builds inject the values with the linker, for example:
//
//	go build -ldflags "-X github.com/TomTonic/websyncd/internal/version.Version=v1.0.0 \
//	  -X github.com/TomTonic/websyncd/internal/version.Commit=$(git rev-parse HEAD) \
//	  -X github.com/TomTonic/websyncd/internal/version.Date=2026-01-01T00:00:00Z" ./cmd/websyncd
//
// Values not injected are taken from the Go build information (module
// version for "go install …@vX", VCS revision and time for builds from a git
// checkout).
package version

import (
	"runtime/debug"
	"strings"
)

// ProjectURL identifies the project in the User-Agent header.
const ProjectURL = "https://github.com/TomTonic/websyncd"

// Linker-injected build metadata; empty when not set via -ldflags -X.
var (
	// Version is the release version, e.g. "v1.0.0".
	Version = ""
	// Commit is the full VCS revision the binary was built from.
	Commit = ""
	// Date is the build or commit time in RFC 3339 format.
	Date = ""
)

// readBuildInfo is replaceable in tests.
var readBuildInfo = debug.ReadBuildInfo

// Info describes the running build.
type Info struct {
	// Version is the release version, or "dev" for untagged builds.
	Version string
	// Commit is the VCS revision, possibly suffixed with "-dirty"; empty if unknown.
	Commit string
	// Date is the build or commit time; empty if unknown.
	Date string
}

// Get returns the version information of the running binary.
//
// Linker-injected values (see the package documentation) take precedence;
// missing values are filled from runtime/debug.ReadBuildInfo. Version falls
// back to "dev" when nothing is known.
//
// Use Get for the startup log line and --version; use UserAgent for HTTP
// requests.
func Get() Info {
	info := Info{Version: Version, Commit: Commit, Date: Date}
	if bi, ok := readBuildInfo(); ok {
		if info.Version == "" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
			info.Version = bi.Main.Version
		}
		var modified bool
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if info.Commit == "" {
					info.Commit = s.Value
				}
			case "vcs.time":
				if info.Date == "" {
					info.Date = s.Value
				}
			case "vcs.modified":
				modified = s.Value == "true"
			}
		}
		if modified && Commit == "" && info.Commit != "" {
			info.Commit += "-dirty"
		}
	}
	if info.Version == "" {
		info.Version = "dev"
	}
	return info
}

// String renders the information for humans, e.g.
// "websyncd v1.0.0 (commit 1a2b3c4d5e6f, built 2026-01-01T00:00:00Z)".
//
// Unknown parts are omitted. It is the output of websyncd --version.
func (i Info) String() string {
	var b strings.Builder
	b.WriteString("websyncd ")
	b.WriteString(i.Version)
	var details []string
	if i.Commit != "" {
		details = append(details, "commit "+shortCommit(i.Commit))
	}
	if i.Date != "" {
		details = append(details, "built "+i.Date)
	}
	if len(details) > 0 {
		b.WriteString(" (" + strings.Join(details, ", ") + ")")
	}
	return b.String()
}

// UserAgent returns the User-Agent header value websyncd sends on every
// request, e.g. "websyncd/v1.0.0 (+https://github.com/TomTonic/websyncd)".
//
// A descriptive User-Agent lets upstream operators identify the client and
// avoids CDN rules that throttle Go's default "Go-http-client/…" agent.
func UserAgent() string {
	return "websyncd/" + Get().Version + " (+" + ProjectURL + ")"
}

func shortCommit(c string) string {
	const n = 12
	base, dirty := strings.CutSuffix(c, "-dirty")
	if len(base) > n {
		base = base[:n]
	}
	if dirty {
		base += "-dirty"
	}
	return base
}
