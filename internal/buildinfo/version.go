// Package buildinfo exposes module version metadata embedded by Go.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

const devVersion = "dev"

// versionOverride is set with -ldflags -X for builds without Git metadata,
// such as the container image. An empty value falls back to build info.
var versionOverride string

// Version returns the embedded module version without a leading "v", or "dev"
// when the binary has no release version metadata.
//
// Go 1.24+ (go 1.27.5 in go.mod) automatically stamps the checked-out Git tag
// (vX.Y.Z) into debug.BuildInfo.Main.Version on unmodified tagged builds, which
// covers both `go install ...@vX.Y.Z` and mikomiel/merge-guard/actions/release-go.
// Only untagged or dirty development builds report "(devel)" and map to "dev".
// Container builds set versionOverride with -ldflags because the build context
// has no Git metadata.
func Version() string {
	return versionFromWithOverride(debug.ReadBuildInfo, versionOverride)
}

func versionFromWithOverride(read func() (*debug.BuildInfo, bool), override string) string {
	if v := strings.TrimSpace(override); v != "" {
		if trimmed := strings.TrimPrefix(v, "v"); trimmed != "" {
			return trimmed
		}
	}
	return versionFrom(read)
}

func versionFrom(read func() (*debug.BuildInfo, bool)) string {
	info, ok := read()
	if !ok || info == nil {
		return devVersion
	}
	v := strings.TrimSpace(info.Main.Version)
	if v == "" || v == "(devel)" {
		return devVersion
	}
	trimmed := strings.TrimPrefix(v, "v")
	if trimmed == "" {
		return devVersion
	}
	return trimmed
}
