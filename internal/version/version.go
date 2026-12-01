// Package version holds build metadata injected with -ldflags at build time:
//
//	-X github.com/xyz0kRATOS/nex/internal/version.Version=v0.1.0
//	-X github.com/xyz0kRATOS/nex/internal/version.Commit=abc1234
//	-X github.com/xyz0kRATOS/nex/internal/version.Date=2026-12-01T00:00:00Z
package version

import (
	"fmt"
	"runtime"
)

var (
	// Version is the semantic version, or "dev" for local builds.
	Version = "dev"
	// Commit is the short git commit hash.
	Commit = "unknown"
	// Date is the build time in RFC 3339.
	Date = "unknown"
)

// Info is the JSON shape served on /version.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Date      string `json:"date"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

// Get returns the current build info.
func Get() Info {
	return Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
}

// String renders a one-line description for "<binary> version".
func (i Info) String() string {
	return fmt.Sprintf("%s (commit %s, built %s, %s, %s)", i.Version, i.Commit, i.Date, i.GoVersion, i.Platform)
}
