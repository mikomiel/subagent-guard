// Package buildinfo exposes module version metadata embedded by Go.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

const devVersion = "dev"

// Version returns the embedded module version without a leading "v", or "dev"
// when the binary has no release version metadata.
//
// Go 1.24+ (go 1.27.5 in go.mod) automatically stamps the checked-out Git tag
// (vX.Y.Z) into debug.BuildInfo.Main.Version on unmodified tagged builds, which
// covers both `go install ...@vX.Y.Z` and mikomiel/merge-guard/actions/release-go.
// Only untagged or dirty development builds report "(devel)" and map to "dev".
func Version() string {
	return versionFrom(debug.ReadBuildInfo)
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
