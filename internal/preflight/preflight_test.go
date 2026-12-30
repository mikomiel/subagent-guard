package preflight

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
)

func writeExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func baseConfig(t *testing.T) (config.Config, string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	hook := writeExecutable(t, root, "hook.sh")
	cfg := config.Config{
		MinAvailableMB: 64,
		StateDir:       filepath.Join(root, "state"),
		Sandbox: config.SandboxConfig{
			Enabled:             true,
			Fallback:            "fail",
			AllowedWorkdirRoots: []string{work},
		},
		Hooks: config.HooksConfig{PreStart: hook, TimeoutS: 30},
		Roles: map[string]config.RoleConfig{
			"echo": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "true"},
				MaxHeapMB: 64,
				TimeoutS:  30,
			},
		},
	}
	return cfg, work
}

func findCheck(report Report, name string) (Check, bool) {
	for _, c := range report.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return Check{}, false
}

func TestCheckValidConfig(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	report := Run(context.Background(), Options{
		Mode:   ModeCheck,
		Config: cfg,
		GOOS:   "linux",
		LookPath: func(name string) (string, error) {
			return "/usr/bin/" + name, nil
		},
		Stat: func(path string) (os.FileInfo, error) {
			if strings.HasPrefix(path, "/usr/bin/") || strings.HasPrefix(path, "/bin/") {
				return fakeFileInfo{name: filepath.Base(path), mode: 0o755}, nil
			}
			return os.Stat(path)
		},
	})
	if !report.OK {
		t.Fatalf("report not OK: %+v", report)
	}
	if report.Mode != ModeCheck || len(report.Roles) != 1 || report.Roles[0] != "echo" {
		t.Fatalf("unexpected report header: %+v", report)
	}
	for _, name := range []string{"config", "roles", "state_dir", "hooks.pre_start", "hooks.post_exit", "role.echo"} {
		c, ok := findCheck(report, name)
		if !ok || !c.OK || !c.Required {
			t.Fatalf("check %q = %+v, present=%v", name, c, ok)
		}
	}
	if _, ok := findCheck(report, "meminfo"); ok {
		t.Fatal("check mode must not include live meminfo check")
	}
}

func TestCheckConfigError(t *testing.T) {
	t.Parallel()
	report := Run(context.Background(), Options{
		Mode:      ModeCheck,
		ConfigErr: errors.New("decode config: unknown key"),
	})
	if report.OK {
		t.Fatal("report must not be OK on config error")
	}
	c, ok := findCheck(report, "config")
	if !ok || c.OK || !c.Required || !strings.Contains(c.Detail, "unknown key") {
		t.Fatalf("config check = %+v", c)
	}
}

func TestCheckFailsOnMissingHookAndBinary(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	cfg.Hooks.PreStart = filepath.Join(t.TempDir(), "missing-hook")
	cfg.Roles["missing"] = config.RoleConfig{Backend: "command", Command: []string{"/nonexistent/binary"}}
	report := Run(context.Background(), Options{Mode: ModeCheck, Config: cfg, GOOS: "linux"})
	if report.OK {
		t.Fatal("report must fail on missing hook and command binary")
	}
	hook, _ := findCheck(report, "hooks.pre_start")
	if hook.OK {
		t.Fatalf("missing hook check unexpectedly passed: %+v", hook)
	}
	role, _ := findCheck(report, "role.missing")
	if role.OK {
		t.Fatalf("missing binary check unexpectedly passed: %+v", role)
	}
}

func TestCheckScoutRequiresNetworkAndKey(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	falseVal := false
	cfg.Sandbox.Enabled = true
	cfg.Sandbox.AllowNetwork = false
	cfg.Roles["scout"] = config.RoleConfig{
		Backend:      "scout",
		APIFamily:    "openai",
		BaseURL:      "https://api.example.test/v1",
		Model:        "example-model",
		APIKeyEnv:    "EXAMPLE_API_KEY",
		Readonly:     true,
		AllowNetwork: &falseVal,
	}
	report := Run(context.Background(), Options{
		Mode:      ModeCheck,
		Config:    cfg,
		GOOS:      "linux",
		LookupEnv: func(string) (string, bool) { return "", false },
		LookPath:  func(string) (string, error) { return "", errors.New("not found") },
	})
	c, ok := findCheck(report, "role.scout")
	if !ok || c.OK {
		t.Fatalf("scout role check = %+v, present=%v", c, ok)
	}
	if !strings.Contains(c.Detail, "network") || !strings.Contains(c.Detail, "EXAMPLE_API_KEY") {
		t.Fatalf("scout detail missing expected problems: %q", c.Detail)
	}
}

func TestDoctorChecksHost(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	ran := []string{}
	report := Run(context.Background(), Options{
		Mode:   ModeDoctor,
		Config: cfg,
		GOOS:   "linux",
		GOARCH: "amd64",
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr/bin/bwrap" || strings.HasPrefix(path, "/usr/bin/") {
				return fakeFileInfo{name: filepath.Base(path), mode: 0o755}, nil
			}
			return os.Stat(path)
		},
		LookPath: func(name string) (string, error) {
			switch name {
			case "bwrap", "true":
				return "/usr/bin/" + name, nil
			default:
				return "", errors.New("not found")
			}
		},
		ReadMeminfo: func() ([]byte, error) {
			return []byte("MemAvailable:    8388608 kB\n"), nil
		},
		RunCommand: func(_ context.Context, name string, args ...string) ([]byte, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			if len(args) == 1 && args[0] == "--version" {
				return []byte("bubblewrap 0.12.0\n"), nil
			}
			return nil, nil
		},
	})
	if !report.OK {
		t.Fatalf("doctor report not OK: %+v", report)
	}
	for _, name := range []string{"platform", "meminfo", "bwrap", "bwrap.userns"} {
		c, ok := findCheck(report, name)
		if !ok || !c.OK || !c.Required {
			t.Fatalf("check %q = %+v, present=%v", name, c, ok)
		}
	}
	bwrap, _ := findCheck(report, "bwrap")
	if !strings.Contains(bwrap.Detail, "bubblewrap 0.12.0") {
		t.Fatalf("bwrap detail = %q", bwrap.Detail)
	}
	if len(ran) != 2 {
		t.Fatalf("expected version and namespace probe commands, got %v", ran)
	}
}

func TestDoctorReportsBwrapNamespaceFailureAndLowMemory(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	report := Run(context.Background(), Options{
		Mode:   ModeDoctor,
		Config: cfg,
		GOOS:   "linux",
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr/bin/bwrap" || strings.HasPrefix(path, "/usr/bin/") {
				return fakeFileInfo{name: filepath.Base(path), mode: 0o755}, nil
			}
			return os.Stat(path)
		},
		LookPath: func(name string) (string, error) {
			return "/usr/bin/" + name, nil
		},
		ReadMeminfo: func() ([]byte, error) {
			return []byte("MemAvailable:       1024 kB\n"), nil
		},
		RunCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if len(args) == 1 && args[0] == "--version" {
				return []byte("bubblewrap 0.12.0\n"), nil
			}
			return []byte("bwrap: setting up uid map: Permission denied\n"), errors.New("exit status 1")
		},
	})
	if report.OK {
		t.Fatal("doctor report must fail on low memory and namespace probe failure")
	}
	mem, _ := findCheck(report, "meminfo")
	if mem.OK || !strings.Contains(mem.Detail, "insufficient memory") {
		t.Fatalf("meminfo check = %+v", mem)
	}
	userns, _ := findCheck(report, "bwrap.userns")
	if userns.OK || !strings.Contains(userns.Detail, "Permission denied") {
		t.Fatalf("bwrap.userns check = %+v", userns)
	}
}

func TestDoctorSkipsBwrapForScoutOnlyConfig(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	cfg.Sandbox.Enabled = false
	cfg.Roles = map[string]config.RoleConfig{
		"scout": {
			Backend:   "scout",
			APIFamily: "openai",
			BaseURL:   "https://api.example.test/v1",
			Model:     "example-model",
			Readonly:  true,
		},
	}
	report := Run(context.Background(), Options{
		Mode:   ModeDoctor,
		Config: cfg,
		GOOS:   "linux",
		ReadMeminfo: func() ([]byte, error) {
			return []byte("MemAvailable:    8388608 kB\n"), nil
		},
		RunCommand: func(context.Context, string, ...string) ([]byte, error) {
			t.Fatal("scout-only doctor must not execute bwrap probes")
			return nil, nil
		},
	})
	if !report.OK {
		t.Fatalf("doctor report not OK: %+v", report)
	}
	for _, name := range []string{"bwrap", "bwrap.userns"} {
		c, ok := findCheck(report, name)
		if !ok || !c.OK || c.Required || c.Detail != "not required" {
			t.Fatalf("check %q = %+v", name, c)
		}
	}
}

func TestCheckStateDirPrivateValidation(t *testing.T) {
	t.Parallel()
	lookPath := func(name string) (string, error) { return "/usr/bin/" + name, nil }
	stat := func(path string) (os.FileInfo, error) {
		if strings.HasPrefix(path, "/usr/bin/") || strings.HasPrefix(path, "/bin/") {
			return fakeFileInfo{name: filepath.Base(path), mode: 0o755}, nil
		}
		return os.Stat(path)
	}
	runCheck := func(stateDir string) Check {
		t.Helper()
		cfg, _ := baseConfig(t)
		cfg.StateDir = stateDir
		report := Run(context.Background(), Options{
			Mode:     ModeCheck,
			Config:   cfg,
			GOOS:     "linux",
			LookPath: lookPath,
			Stat:     stat,
		})
		c, ok := findCheck(report, "state_dir")
		if !ok {
			t.Fatalf("state_dir check missing from %+v", report)
		}
		return c
	}

	root := t.TempDir()

	// Existing 0700 state_dir with 0700 runs/ and locks/ passes.
	privState := filepath.Join(root, "priv-state")
	for _, dir := range []string{privState, filepath.Join(privState, "runs"), filepath.Join(privState, "locks")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if c := runCheck(privState); !c.OK {
		t.Fatalf("private 0700 state_dir failed: %+v", c)
	}

	// Missing state_dir under a writable parent passes.
	if c := runCheck(filepath.Join(root, "missing-state")); !c.OK {
		t.Fatalf("missing state_dir under writable parent failed: %+v", c)
	}

	// Existing 0755 state_dir fails.
	openState := filepath.Join(root, "open-state")
	if err := os.Mkdir(openState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openState, 0o755); err != nil {
		t.Fatal(err)
	}
	if c := runCheck(openState); c.OK || !strings.Contains(c.Detail, "unsafe permissions") {
		t.Fatalf("0755 state_dir check = %+v, want failure with unsafe permissions", c)
	}

	// Symlinked state_dir (valid and dangling targets) fails.
	symState := filepath.Join(root, "sym-state")
	if err := os.Symlink(privState, symState); err != nil {
		t.Fatal(err)
	}
	if c := runCheck(symState); c.OK || !strings.Contains(c.Detail, "must not be a symlink") {
		t.Fatalf("symlink state_dir check = %+v, want failure with must not be a symlink", c)
	}
	danglingState := filepath.Join(root, "dangling-state")
	if err := os.Symlink(filepath.Join(root, "no-such-dir"), danglingState); err != nil {
		t.Fatal(err)
	}
	if c := runCheck(danglingState); c.OK || !strings.Contains(c.Detail, "must not be a symlink") {
		t.Fatalf("dangling symlink state_dir check = %+v, want failure with must not be a symlink", c)
	}

	// Existing 0700 state_dir with 0755 locks/ fails.
	openLocksState := filepath.Join(root, "open-locks-state")
	openLocks := filepath.Join(openLocksState, "locks")
	for _, dir := range []string{openLocksState, openLocks} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(openLocksState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openLocks, 0o755); err != nil {
		t.Fatal(err)
	}
	if c := runCheck(openLocksState); c.OK || !strings.Contains(c.Detail, "unsafe permissions") {
		t.Fatalf("0755 locks/ check = %+v, want failure with unsafe permissions", c)
	}

	// Existing 0700 state_dir with symlinked runs/ fails.
	symRunsState := filepath.Join(root, "sym-runs-state")
	if err := os.Mkdir(symRunsState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(symRunsState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(privState, "runs"), filepath.Join(symRunsState, "runs")); err != nil {
		t.Fatal(err)
	}
	if c := runCheck(symRunsState); c.OK || !strings.Contains(c.Detail, "must not be a symlink") {
		t.Fatalf("symlinked runs/ check = %+v, want failure with must not be a symlink", c)
	}

	// Relative and root state_dir fail.
	if c := runCheck("rel/state"); c.OK || !strings.Contains(c.Detail, "absolute path") {
		t.Fatalf("relative state_dir check = %+v, want absolute path failure", c)
	}
	if c := runCheck("/"); c.OK || !strings.Contains(c.Detail, `must not be "/"`) {
		t.Fatalf("root state_dir check = %+v, want root path failure", c)
	}
}

func TestPlatformRequiresLinuxForSandboxedNonScout(t *testing.T) {
	t.Parallel()
	cfg, _ := baseConfig(t)
	report := Run(context.Background(), Options{
		Mode:   ModeDoctor,
		Config: cfg,
		GOOS:   "darwin",
		ReadMeminfo: func() ([]byte, error) {
			return nil, meminfoUnavailable()
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	platform, ok := findCheck(report, "platform")
	if !ok || platform.OK || !strings.Contains(platform.Detail, "requires linux") {
		t.Fatalf("platform check = %+v", platform)
	}
}

func meminfoUnavailable() error {
	return errors.New("meminfo unavailable")
}

type fakeFileInfo struct {
	name string
	mode os.FileMode
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }
