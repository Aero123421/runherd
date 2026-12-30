// Package version knows which build this is.
package version

import "runtime/debug"

// Version is set by the release build.
var Version = "dev"

// UserAgent identifies Runherd to other services.
var UserAgent = "runherd/" + Version

// Commit returns the source revision this was built from, if known.
func Commit() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
}
