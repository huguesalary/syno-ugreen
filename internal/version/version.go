// Package version reports which build of the tools is running.
package version

import "runtime/debug"

// Version is set at build time by the release build:
//
//	go build -ldflags "-X syno-ugreen/internal/version.Version=v1.2.3" ...
var Version = ""

// String returns Version when set; otherwise the git commit the binary was
// built from (with "-dirty" for uncommitted changes), or "dev".
func String() string {
	if Version != "" {
		return Version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	var rev string
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev-" + rev
}
