package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestVersionFrom(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{
			name: "missing build info",
			ok:   false,
			want: "dev",
		},
		{
			name: "nil build info",
			info: nil,
			ok:   true,
			want: "dev",
		},
		{
			name: "empty version",
			info: &debug.BuildInfo{},
			ok:   true,
			want: "dev",
		},
		{
			name: "devel version",
			info: &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}},
			ok:   true,
			want: "dev",
		},
		{
			name: "bare v prefix",
			info: &debug.BuildInfo{Main: debug.Module{Version: "v"}},
			ok:   true,
			want: "dev",
		},
		{
			name: "tagged version strips v prefix",
			info: &debug.BuildInfo{Main: debug.Module{Version: "v0.1.0"}},
			ok:   true,
			want: "0.1.0",
		},
		{
			name: "version without prefix unchanged",
			info: &debug.BuildInfo{Main: debug.Module{Version: "1.2.3"}},
			ok:   true,
			want: "1.2.3",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := versionFrom(func() (*debug.BuildInfo, bool) {
				return tc.info, tc.ok
			})
			if got != tc.want {
				t.Fatalf("versionFrom() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestVersionReturnsNonEmpty(t *testing.T) {
	t.Parallel()
	if got := Version(); got == "" {
		t.Fatal("Version() returned empty string")
	}
}
