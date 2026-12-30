// Package buildinfo reports the version and build metadata of the binary.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// These are overridden at link time by the Makefile, for example:
//
//	go build -ldflags "-X github.com/seyhachhorn-dev/rewind/internal/buildinfo.Version=v0.1.0"
//
// When they are not set, Get falls back to the VCS metadata that the Go
// toolchain embeds automatically (Go 1.18+).
var (
	Version = "v0.1.0-dev"
	Commit  = ""
	Date    = ""
)

// Info describes a specific build of rewind.
type Info struct {
	Version   string
	Commit    string
	Date      string
	Modified  bool // built from a working tree with uncommitted changes
	GoVersion string
	Platform  string
}

// Get returns the build metadata for the running binary.
func Get() Info {
	info := Info{
		Version:   Version,
		Commit:    Commit,
		Date:      Date,
		GoVersion: runtime.Version(),
		Platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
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
				info.Modified = s.Value == "true"
			}
		}
	}
	return info
}

// String renders the build metadata on a single line.
func (i Info) String() string {
	commit := i.Commit
	if commit == "" {
		commit = "unknown"
	} else if len(commit) > 12 {
		commit = commit[:12]
	}
	if i.Modified {
		commit += "-dirty"
	}
	date := i.Date
	if date == "" {
		date = "unknown"
	}
	return fmt.Sprintf("rewind %s (commit %s, built %s, %s, %s)", i.Version, commit, date, i.GoVersion, i.Platform)
}
