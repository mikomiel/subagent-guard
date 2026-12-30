// Package preflight implements offline configuration checks and live host
// preflight diagnostics for the subagent-guard CLI.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/memguard"
	"github.com/mikomiel/subagent-guard/internal/sandbox"
)

const (
	// ModeCheck validates configuration and local paths without a worker launch.
	ModeCheck = "check"
	// ModeDoctor validates configuration plus live host prerequisites.
	ModeDoctor = "doctor"

	commandTimeout = 10 * time.Second
	maxDetailBytes = 400
)

// Check is one named preflight result.
type Check struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	OK       bool   `json:"ok"`
	Detail   string `json:"detail,omitempty"`
}

// Report is the deterministic JSON document written by check and doctor.
type Report struct {
	Mode       string   `json:"mode"`
	ConfigPath string   `json:"config_path,omitempty"`
	OK         bool     `json:"ok"`
	Roles      []string `json:"roles"`
	Checks     []Check  `json:"checks"`
}

// Options configures a preflight run. Zero values select host defaults.
type Options struct {
	Mode       string
	ConfigPath string
	Config     config.Config
	ConfigErr  error

	GOOS   string
	GOARCH string
	Env    []string

	LookPath        func(string) (string, error)
	Stat            func(string) (os.FileInfo, error)
	ReadMeminfo     func() ([]byte, error)
	RunCommand      func(ctx context.Context, name string, args ...string) ([]byte, error)
	CheckPrivateDir func(string) (bool, error)
	ProbeWritable   func(string) error
	LookupEnv       func(string) (string, bool)
}

type runner struct {
	ctx    context.Context
	opts   Options
	checks []Check
}

// Run evaluates all checks and returns a deterministic report.
func Run(ctx context.Context, opts Options) Report {
	if opts.Mode == "" {
		opts.Mode = ModeCheck
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.ReadMeminfo == nil {
		opts.ReadMeminfo = memguard.DefaultMeminfoReader
	}
	if opts.RunCommand == nil {
		opts.RunCommand = defaultRunCommand
	}
	if opts.CheckPrivateDir == nil {
		opts.CheckPrivateDir = sandbox.CheckExistingPrivateDir
	}
	if opts.ProbeWritable == nil {
		opts.ProbeWritable = defaultProbeWritable
	}
	if opts.LookupEnv == nil {
		opts.LookupEnv = os.LookupEnv
	}
	if opts.Env == nil {
		opts.Env = os.Environ()
	}

	r := &runner{ctx: ctx, opts: opts}
	report := Report{
		Mode:       opts.Mode,
		ConfigPath: opts.ConfigPath,
		Roles:      []string{},
	}

	if opts.ConfigErr != nil {
		r.add("config", true, false, opts.ConfigErr.Error())
		report.OK = false
		report.Checks = r.checks
		return report
	}
	r.add("config", true, true, "valid")

	roles := sortedRoleNames(opts.Config)
	report.Roles = roles
	r.add("roles", true, true, fmt.Sprintf("%d configured role(s): %s", len(roles), strings.Join(roles, ", ")))

	r.checkStateDir()
	r.checkHooks()
	r.checkSandboxPaths()
	r.checkRoles(roles)

	if opts.Mode == ModeDoctor {
		r.checkPlatform(roles)
		r.checkMeminfo()
		r.checkBwrap(roles)
	}

	report.Checks = r.checks
	report.OK = true
	for _, c := range report.Checks {
		if !c.OK {
			report.OK = false
			break
		}
	}
	return report
}

func (r *runner) add(name string, required, ok bool, detail string) {
	r.checks = append(r.checks, Check{
		Name:     name,
		Required: required,
		OK:       ok,
		Detail:   truncate(detail),
	})
}

func (r *runner) checkStateDir() {
	stateDir := r.opts.Config.EffectiveStateDir()
	exists, err := r.opts.CheckPrivateDir(stateDir)
	if err != nil {
		r.add("state_dir", true, false, fmt.Sprintf("%s: %v", stateDir, err))
		return
	}
	if exists {
		for _, sub := range []string{"runs", "locks"} {
			subDir := filepath.Join(stateDir, sub)
			if _, serr := r.opts.CheckPrivateDir(subDir); serr != nil {
				r.add("state_dir", true, false, fmt.Sprintf("%s: %v", subDir, serr))
				return
			}
		}
	}
	if err := r.opts.ProbeWritable(stateDir); err != nil {
		r.add("state_dir", true, false, fmt.Sprintf("%s: %v", stateDir, err))
		return
	}
	r.add("state_dir", true, true, fmt.Sprintf("%s is writable", stateDir))
}

func (r *runner) checkHooks() {
	r.checkHook("hooks.pre_start", r.opts.Config.Hooks.PreStart)
	r.checkHook("hooks.post_exit", r.opts.Config.Hooks.PostExit)
}

func (r *runner) checkHook(name, path string) {
	if path == "" {
		r.add(name, true, true, "not configured")
		return
	}
	resolved, err := r.requireExecutable(path)
	if err != nil {
		r.add(name, true, false, fmt.Sprintf("%s: %v", path, err))
		return
	}
	r.add(name, true, true, fmt.Sprintf("%s is executable", resolved))
}

func (r *runner) checkSandboxPaths() {
	if binds := r.opts.Config.Sandbox.ReadOnlyBinds; len(binds) > 0 {
		var missing []string
		for _, bind := range binds {
			if _, err := r.opts.Stat(bind); err != nil {
				missing = append(missing, fmt.Sprintf("%s: %v", bind, err))
			}
		}
		if len(missing) > 0 {
			r.add("sandbox.read_only_binds", true, false, strings.Join(missing, "; "))
		} else {
			r.add("sandbox.read_only_binds", true, true, fmt.Sprintf("%d path(s) present", len(binds)))
		}
	} else {
		r.add("sandbox.read_only_binds", true, true, "none configured")
	}

	if roots := r.opts.Config.Sandbox.AllowedWorkdirRoots; len(roots) > 0 {
		var bad []string
		for _, root := range roots {
			info, err := r.opts.Stat(root)
			if err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", root, err))
				continue
			}
			if !info.IsDir() {
				bad = append(bad, fmt.Sprintf("%s: not a directory", root))
			}
		}
		if len(bad) > 0 {
			r.add("sandbox.allowed_workdir_roots", true, false, strings.Join(bad, "; "))
		} else {
			r.add("sandbox.allowed_workdir_roots", true, true, fmt.Sprintf("%d root(s) present", len(roots)))
		}
	} else {
		r.add("sandbox.allowed_workdir_roots", true, true, "none configured")
	}
}

func (r *runner) checkRoles(roles []string) {
	for _, name := range roles {
		role := r.opts.Config.Roles[name]
		problems := []string{}
		details := []string{}

		switch role.Backend {
		case "pi":
			binary := role.Binary
			if binary == "" {
				binary = "pi"
			}
			resolved, err := r.requireExecutable(binary)
			if err != nil {
				problems = append(problems, fmt.Sprintf("pi binary: %v", err))
			} else {
				details = append(details, "pi binary "+resolved)
			}
		case "command":
			resolved, err := r.requireExecutable(role.Command[0])
			if err != nil {
				problems = append(problems, fmt.Sprintf("command executable: %v", err))
			} else {
				details = append(details, "command "+resolved)
			}
		case "scout":
			effectiveNet := r.opts.Config.Sandbox.AllowNetwork
			if role.AllowNetwork != nil {
				effectiveNet = *role.AllowNetwork
			}
			if (role.AllowNetwork != nil && !*role.AllowNetwork) || (r.opts.Config.Sandbox.Enabled && !effectiveNet) {
				problems = append(problems, "scout backend requires network access (allow_network=false)")
			}
			if role.APIKeyEnv != "" {
				if err := r.requireEnv(role.APIKeyEnv); err != nil {
					problems = append(problems, err.Error())
				} else {
					details = append(details, "api_key_env "+role.APIKeyEnv+" is set")
				}
			}
		default:
			problems = append(problems, fmt.Sprintf("unsupported backend %q", role.Backend))
		}

		if len(problems) > 0 {
			r.add("role."+name, true, false, strings.Join(problems, "; "))
			continue
		}
		detail := role.Backend
		if len(details) > 0 {
			detail += ": " + strings.Join(details, "; ")
		}
		r.add("role."+name, true, true, detail)
	}
}

func (r *runner) requireExecutable(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("empty executable path")
	}
	var path string
	if filepath.IsAbs(name) || strings.ContainsRune(name, os.PathSeparator) {
		path = name
	} else {
		found, err := r.opts.LookPath(name)
		if err != nil {
			return "", fmt.Errorf("%s not found in PATH", name)
		}
		path = found
	}
	info, err := r.opts.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", path)
	}
	return path, nil
}

func (r *runner) requireEnv(name string) error {
	for _, entry := range r.opts.Env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && key == name {
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("api_key_env %s is empty", name)
			}
			return nil
		}
	}
	value, ok := r.opts.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return fmt.Errorf("api_key_env %s is not set", name)
	}
	return nil
}

func (r *runner) checkPlatform(roles []string) {
	needsLinux := false
	if r.opts.Config.Sandbox.Enabled {
		for _, name := range roles {
			if r.opts.Config.Roles[name].Backend != "scout" {
				needsLinux = true
				break
			}
		}
	}
	detail := r.opts.GOOS + "/" + r.opts.GOARCH
	if needsLinux && r.opts.GOOS != "linux" {
		r.add("platform", true, false, detail+": bubblewrap confinement requires linux")
		return
	}
	r.add("platform", true, true, detail)
}

func (r *runner) checkMeminfo() {
	requiredMB := r.opts.Config.MinAvailableMB
	if requiredMB <= 0 {
		requiredMB = config.DefaultMinAvailableMB
	}
	raw, err := r.opts.ReadMeminfo()
	if err != nil {
		r.add("meminfo", true, false, err.Error())
		return
	}
	availableMB, err := memguard.ParseMemAvailableMB(raw)
	if err != nil {
		r.add("meminfo", true, false, err.Error())
		return
	}
	detail := fmt.Sprintf("available %d MiB, min_available_mb %d", availableMB, requiredMB)
	if availableMB < requiredMB {
		r.add("meminfo", true, false, fmt.Sprintf("insufficient memory: %s", detail))
		return
	}
	r.add("meminfo", true, true, detail)
}

func (r *runner) checkBwrap(roles []string) {
	needed := false
	if r.opts.Config.Sandbox.Enabled {
		for _, name := range roles {
			if r.opts.Config.Roles[name].Backend != "scout" {
				needed = true
				break
			}
		}
	}
	if !needed {
		r.add("bwrap", false, true, "not required")
		r.add("bwrap.userns", false, true, "not required")
		return
	}

	bwrapPath := r.opts.Config.Sandbox.BwrapPath
	if bwrapPath == "" {
		found, err := r.opts.LookPath("bwrap")
		if err != nil {
			r.add("bwrap", true, false, "bwrap not found in PATH")
			r.add("bwrap.userns", true, false, "bwrap unavailable")
			return
		}
		bwrapPath = found
	}
	info, err := r.opts.Stat(bwrapPath)
	if err != nil {
		r.add("bwrap", true, false, fmt.Sprintf("%s: %v", bwrapPath, err))
		r.add("bwrap.userns", true, false, "bwrap unavailable")
		return
	}
	if info.IsDir() || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		r.add("bwrap", true, false, fmt.Sprintf("%s is not an executable regular file", bwrapPath))
		r.add("bwrap.userns", true, false, "bwrap unavailable")
		return
	}

	ctx, cancel := context.WithTimeout(r.ctx, commandTimeout)
	defer cancel()
	versionOut, err := r.opts.RunCommand(ctx, bwrapPath, "--version")
	if err != nil {
		r.add("bwrap", true, false, fmt.Sprintf("bwrap --version failed: %v", err))
		r.add("bwrap.userns", true, false, "bwrap unavailable")
		return
	}
	version := firstLine(versionOut)
	if version == "" {
		version = "unknown version"
	}
	r.add("bwrap", true, true, fmt.Sprintf("%s (%s)", bwrapPath, version))

	truePath, err := r.opts.LookPath("true")
	if err != nil {
		r.add("bwrap.userns", true, false, "true executable not found in PATH")
		return
	}
	probeOut, err := r.opts.RunCommand(ctx, bwrapPath,
		"--die-with-parent", "--unshare-all", "--cap-drop", "ALL",
		"--ro-bind", "/", "/", "--", truePath,
	)
	if err != nil {
		detail := strings.TrimSpace(string(probeOut))
		if detail != "" {
			r.add("bwrap.userns", true, false, fmt.Sprintf("namespace probe failed: %v: %s", err, detail))
		} else {
			r.add("bwrap.userns", true, false, fmt.Sprintf("namespace probe failed: %v", err))
		}
		return
	}
	r.add("bwrap.userns", true, true, "unprivileged namespace probe succeeded")
}

func defaultRunCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	if len(out) > maxDetailBytes {
		out = out[:maxDetailBytes]
	}
	return out, err
}

func defaultProbeWritable(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("path is empty")
	}
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err == nil {
		if !info.IsDir() {
			return errors.New("path exists and is not a directory")
		}
		return probeDir(clean)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(clean)
	for {
		info, perr := os.Stat(parent)
		if perr == nil {
			if !info.IsDir() {
				return fmt.Errorf("parent %s is not a directory", parent)
			}
			return probeDir(parent)
		}
		if !errors.Is(perr, os.ErrNotExist) {
			return perr
		}
		next := filepath.Dir(parent)
		if next == parent {
			return fmt.Errorf("no existing parent directory for %s", clean)
		}
		parent = next
	}
}

func probeDir(dir string) error {
	probe, err := os.MkdirTemp(dir, ".subagent-guard-preflight-*")
	if err != nil {
		return err
	}
	if err := os.Remove(probe); err != nil {
		return fmt.Errorf("remove probe directory: %w", err)
	}
	return nil
}

func sortedRoleNames(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.Roles))
	for name := range cfg.Roles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func firstLine(data []byte) string {
	text := strings.TrimSpace(string(data))
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(line)
}

func truncate(s string) string {
	if len(s) <= maxDetailBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxDetailBytes], "") + "..."
}
