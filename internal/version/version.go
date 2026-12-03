// Package version carries the build metadata injected at link time:
//
//	go build -ldflags "-X simpleagent/internal/version.Version=v1.2.3 ..."
//
// A plain "go build" keeps the defaults, so the flag always works.
package version

import "fmt"

// Build metadata. The release workflow overrides all three with -ldflags.
var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// String renders the metadata for the -version flag, e.g.
// "v1.2.3 (commit abc1234, built 2026-12-03T10:00:00Z)".
func String() string {
	if Version == "dev" {
		return fmt.Sprintf("dev (commit %s, built %s)", Commit, Date)
	}
	return fmt.Sprintf("%s (commit %s, built %s)", Version, Commit, Date)
}
