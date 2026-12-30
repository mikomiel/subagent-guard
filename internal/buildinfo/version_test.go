package buildinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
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

func TestVersionOverride(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		override string
		info     *debug.BuildInfo
		want     string
	}{
		{name: "override without prefix", override: "2.3.4", want: "2.3.4"},
		{name: "override with v prefix", override: "v2.3.4", want: "2.3.4"},
		{name: "blank override falls back", override: "  ", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, want: "1.2.3"},
		{name: "bare v override falls back", override: "v", info: &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, want: "1.2.3"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := versionFromWithOverride(func() (*debug.BuildInfo, bool) {
				return tc.info, tc.info != nil
			}, tc.override)
			if got != tc.want {
				t.Fatalf("versionFromWithOverride() = %q, want %q", got, tc.want)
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

func TestTaggedGitCheckoutStampsMainVersion(t *testing.T) {
	t.Parallel()

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found in PATH")
	}
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found in PATH")
	}

	repoDir := t.TempDir()
	homeDir := t.TempDir()
	outDir := t.TempDir()

	goMod := "module example.test/tagged\n\ngo 1.27.5\n"
	mainGo := `package main

import (
	"fmt"
	"os"
	"runtime/debug"
)

func main() {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		os.Exit(1)
	}
	fmt.Println(info.Main.Version)
}
`
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(mainGo), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	env := append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"HOME="+homeDir,
		"GOWORK=off",
		"GOTOOLCHAIN=local",
	)
	runCmd := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	runCmd(gitPath, "init")
	runCmd(gitPath, "add", "go.mod", "main.go")
	runCmd(gitPath, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
	runCmd(gitPath, "tag", "v0.0.1")

	binName := "tagged"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(outDir, binName)
	runCmd(goPath, "build", "-o", binPath, ".")

	gotMain := runCmd(binPath)
	if gotMain != "v0.0.1" {
		t.Fatalf("Main.Version = %q, want %q", gotMain, "v0.0.1")
	}
	gotRelease := versionFrom(func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Main: debug.Module{Version: gotMain}}, true
	})
	if gotRelease != "0.0.1" {
		t.Fatalf("versionFrom(%q) = %q, want %q", gotMain, gotRelease, "0.0.1")
	}
}
