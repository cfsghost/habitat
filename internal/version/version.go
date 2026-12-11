// Package version holds build and protocol version information.
package version

// Version and Commit are set at build time with -ldflags.
var (
	Version = "dev"
	Commit  = "unknown"
)

// APIVersion is the version of the HTTP API between the CLI and habitatd.
const APIVersion = 1
