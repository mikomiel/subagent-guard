// Package sandbox provides fail-closed Bubblewrap confinement planning,
// ephemeral role staging, and single-writer workspace exclusion locks.
package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/memguard"
)

const (
	ContainerHome        = "/run/subagent/home"
	ContainerAgentDir    = ContainerHome + "/.pi/agent"
	ContainerRunDir      = "/run/subagent/run"
	ContainerSessionPath = ContainerRunDir + "/session.jsonl"
)

var (
	// ErrSandboxUnavailable indicates Bubblewrap confinement cannot be provided on this host.
	ErrSandboxUnavailable = errors.New("sandbox unavailable")
	// ErrInvalidGitPointer indicates a linked-worktree .git or commondir pointer is invalid.
	ErrInvalidGitPointer = errors.New("invalid git pointer")
	// ErrInvalidWorkdir indicates the workspace path violates sandbox safety rules.
	ErrInvalidWorkdir = errors.New("invalid sandbox workdir")

	fixedEnvKeys = map[string]bool{
		"PATH":                true,
		"HOME":                true,
		"TMPDIR":              true,
		"PI_CODING_AGENT_DIR": true,
		"NODE_OPTIONS":        true,
	}

	standardRootEntries = []string{"/bin", "/sbin", "/lib", "/lib64"}
	optionalROBinds     = []string{"/usr/local", "/etc/ssl", "/etc/ca-certificates", "/etc/pki"}
	networkROBinds      = []string{"/etc/resolv.conf", "/etc/hosts"}
)

// Planner builds fail-closed Bubblewrap command plans using injectable probes.
type Planner struct {
	TargetOS     string
	LookPath     func(string) (string, error)
	Lstat        func(string) (os.FileInfo, error)
	Stat         func(string) (os.FileInfo, error)
	Readlink     func(string) (string, error)
	EvalSymlinks func(string) (string, error)
	ReadFile     func(string, int64) ([]byte, error)
}

// PlanRequest specifies one confined worker launch to plan.
type PlanRequest struct {
	Sandbox    config.SandboxConfig
	Role       config.RoleConfig
	Workdir    string
	StateDir   string
	RunDir     string
	StageDir   string
	ChildDir   string
	WorkerArgv []string
	HostEnv    []string
}

// Plan holds the computed Bubblewrap command line and resolved metadata.
type Plan struct {
	Argv         []string
	Workdir      string
	AllowNetwork bool
	Readonly     bool
	BwrapPath    string
	GitPaths     GitPaths
}

func (p *Planner) targetOS() string {
	if p != nil && p.TargetOS != "" {
		return p.TargetOS
	}
	return runtime.GOOS
}

func (p *Planner) lookPath(file string) (string, error) {
	if p != nil && p.LookPath != nil {
		return p.LookPath(file)
	}
	return exec.LookPath(file)
}

func (p *Planner) lstat(path string) (os.FileInfo, error) {
	if p != nil && p.Lstat != nil {
		return p.Lstat(path)
	}
	return os.Lstat(path)
}

func (p *Planner) stat(path string) (os.FileInfo, error) {
	if p != nil && p.Stat != nil {
		return p.Stat(path)
	}
	return os.Stat(path)
}

func (p *Planner) readlink(path string) (string, error) {
	if p != nil && p.Readlink != nil {
		return p.Readlink(path)
	}
	return os.Readlink(path)
}

func (p *Planner) evalSymlinks(path string) (string, error) {
	if p != nil && p.EvalSymlinks != nil {
		return p.EvalSymlinks(path)
	}
	return filepath.EvalSymlinks(path)
}

func (p *Planner) readBounded(path string, limit int64) ([]byte, error) {
	if p != nil && p.ReadFile != nil {
		return p.ReadFile(path, limit)
	}
	return readFileBoundedDefault(path, limit)
}

// Plan validates prerequisites and returns a fail-closed Bubblewrap argv.
func (p *Planner) Plan(req PlanRequest) (Plan, error) {
	if p.targetOS() != "linux" {
		return Plan{}, fmt.Errorf("%w: bubblewrap confinement requires linux (got %s)", ErrSandboxUnavailable, p.targetOS())
	}
	if req.Sandbox.Fallback != "" && req.Sandbox.Fallback != "fail" {
		return Plan{}, fmt.Errorf("%w: unsupported fallback mode %q", ErrSandboxUnavailable, req.Sandbox.Fallback)
	}
	if len(req.WorkerArgv) == 0 || strings.TrimSpace(req.WorkerArgv[0]) == "" {
		return Plan{}, errors.New("worker argv is empty")
	}
	if strings.TrimSpace(req.StageDir) == "" || strings.TrimSpace(req.ChildDir) == "" {
		return Plan{}, errors.New("stage and child directories are required")
	}

	bwrapBin, err := p.resolveBwrap(req.Sandbox.BwrapPath)
	if err != nil {
		return Plan{}, err
	}

	canonWork, err := p.resolveWorkdir(req.Workdir)
	if err != nil {
		return Plan{}, err
	}
	canonState, err := p.canonicalizeMaybeMissing(req.StateDir)
	if err != nil {
		return Plan{}, fmt.Errorf("%w: state dir: %v", ErrInvalidWorkdir, err)
	}
	if !req.Role.Readonly {
		if canonWork == "/" {
			return Plan{}, fmt.Errorf("%w: writable workdir must not be \"/\"", ErrInvalidWorkdir)
		}
		if canonState != "" && pathsOverlap(canonWork, canonState) {
			return Plan{}, fmt.Errorf("%w: writable workdir %q overlaps state dir %q", ErrInvalidWorkdir, canonWork, canonState)
		}
	}

	gitPaths, err := resolveGitPaths(canonWork, p)
	if err != nil {
		return Plan{}, err
	}

	allowNet := req.Sandbox.AllowNetwork
	if req.Role.AllowNetwork != nil {
		allowNet = *req.Role.AllowNetwork
	}

	argv := []string{bwrapBin, "--die-with-parent", "--new-session", "--unshare-all"}
	if allowNet {
		argv = append(argv, "--share-net")
	}
	argv = append(argv, "--cap-drop", "ALL", "--clearenv")

	argv = appendEnvAllowlist(argv, req.HostEnv, req.Sandbox.EnvAllowlist, req.Role.EnvAllowlist, req.Role.MaxHeapMB)

	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")

	usrInfo, err := p.stat("/usr")
	if err != nil || !usrInfo.IsDir() {
		return Plan{}, fmt.Errorf("%w: mandatory /usr directory is unavailable", ErrSandboxUnavailable)
	}
	argv = append(argv, "--ro-bind", "/usr", "/usr")

	for _, entry := range standardRootEntries {
		info, lerr := p.lstat(entry)
		if lerr != nil {
			if errors.Is(lerr, os.ErrNotExist) {
				continue
			}
			return Plan{}, fmt.Errorf("%w: lstat %s: %v", ErrSandboxUnavailable, entry, lerr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, rerr := p.readlink(entry)
			if rerr != nil {
				return Plan{}, fmt.Errorf("%w: readlink %s: %v", ErrSandboxUnavailable, entry, rerr)
			}
			if !isRelativeUsrTarget(target) {
				return Plan{}, fmt.Errorf("%w: unexpected symlink %s -> %q", ErrSandboxUnavailable, entry, target)
			}
			argv = append(argv, "--symlink", target, entry)
			continue
		}
		if info.IsDir() {
			argv = append(argv, "--ro-bind", entry, entry)
			continue
		}
		return Plan{}, fmt.Errorf("%w: %s is neither a symlink nor a directory", ErrSandboxUnavailable, entry)
	}

	for _, entry := range optionalROBinds {
		if _, serr := p.stat(entry); serr == nil {
			argv = append(argv, "--ro-bind", entry, entry)
		}
	}
	if allowNet {
		for _, entry := range networkROBinds {
			if _, serr := p.stat(entry); serr == nil {
				argv = append(argv, "--ro-bind", entry, entry)
			}
		}
	}

	seenExtra := make(map[string]struct{}, len(req.Sandbox.ReadOnlyBinds))
	for _, bind := range req.Sandbox.ReadOnlyBinds {
		if !filepath.IsAbs(bind) {
			return Plan{}, fmt.Errorf("%w: read_only_bind %q must be absolute", ErrInvalidWorkdir, bind)
		}
		if _, serr := p.stat(bind); serr != nil {
			return Plan{}, fmt.Errorf("%w: read_only_bind %q: %v", ErrSandboxUnavailable, bind, serr)
		}
		resolved, eerr := p.evalSymlinks(bind)
		if eerr != nil {
			return Plan{}, fmt.Errorf("%w: resolve read_only_bind %q: %v", ErrSandboxUnavailable, bind, eerr)
		}
		resolved = filepath.Clean(resolved)
		if resolved == "/" || (canonState != "" && pathsOverlap(resolved, canonState)) {
			return Plan{}, fmt.Errorf("%w: read_only_bind %q is unsafe", ErrInvalidWorkdir, resolved)
		}
		if _, dup := seenExtra[resolved]; dup {
			continue
		}
		seenExtra[resolved] = struct{}{}
		argv = append(argv, "--ro-bind", resolved, resolved)
	}

	argv = append(
		argv,
		"--ro-bind", filepath.Clean(req.StageDir), ContainerAgentDir,
		"--bind", filepath.Clean(req.ChildDir), ContainerRunDir,
	)

	if req.Role.Readonly {
		argv = append(argv, "--ro-bind", canonWork, canonWork)
	} else {
		argv = append(argv, "--bind", canonWork, canonWork)
		if gitPaths.DotGitPath != "" {
			argv = append(argv, "--ro-bind", gitPaths.DotGitPath, gitPaths.DotGitPath)
		}
	}
	for _, gp := range gitPaths.ExternalROPaths(canonWork) {
		argv = append(argv, "--ro-bind", gp, gp)
	}

	innerArgv := slices.Clone(req.WorkerArgv)
	if req.Role.Backend == "pi" {
		rewritePiSession(innerArgv, ContainerSessionPath)
	}
	argv = append(argv, "--chdir", canonWork, "--")
	argv = append(argv, innerArgv...)

	return Plan{
		Argv:         argv,
		Workdir:      canonWork,
		AllowNetwork: allowNet,
		Readonly:     req.Role.Readonly,
		BwrapPath:    bwrapBin,
		GitPaths:     gitPaths,
	}, nil
}

func (p *Planner) resolveBwrap(configured string) (string, error) {
	if configured != "" {
		info, err := p.stat(configured)
		if err != nil {
			return "", fmt.Errorf("%w: configured bwrap_path %q: %v", ErrSandboxUnavailable, configured, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("%w: configured bwrap_path %q is a directory", ErrSandboxUnavailable, configured)
		}
		return filepath.Clean(configured), nil
	}
	found, err := p.lookPath("bwrap")
	if err != nil {
		return "", fmt.Errorf("%w: bwrap not found: %v", ErrSandboxUnavailable, err)
	}
	return found, nil
}

func (p *Planner) resolveWorkdir(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("%w: workdir is required", ErrInvalidWorkdir)
	}
	info, err := p.stat(dir)
	if err != nil {
		return "", fmt.Errorf("%w: stat %q: %v", ErrInvalidWorkdir, dir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrInvalidWorkdir, dir)
	}
	resolved, err := p.evalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("%w: eval symlinks %q: %v", ErrInvalidWorkdir, dir, err)
	}
	return filepath.Clean(resolved), nil
}

func (p *Planner) canonicalizeMaybeMissing(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved, err := p.evalSymlinks(abs)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return filepath.Clean(abs), nil
	}
	return "", err
}

func appendEnvAllowlist(argv, hostEnv, sandboxAllow, roleAllow []string, maxHeapMB int) []string {
	envMap := make(map[string]string, len(hostEnv))
	for _, entry := range hostEnv {
		k, v, ok := strings.Cut(entry, "=")
		if ok && k != "" {
			envMap[k] = v
		}
	}

	pathVal := envMap["PATH"]
	if pathVal == "" {
		pathVal = "/usr/local/bin:/usr/bin:/bin"
	}
	nodeEnv := memguard.ApplyNodeOptions(nil, maxHeapMB)
	nodeVal := ""
	for _, entry := range nodeEnv {
		if val, ok := strings.CutPrefix(entry, "NODE_OPTIONS="); ok {
			nodeVal = val
		}
	}

	argv = append(
		argv,
		"--setenv", "PATH", pathVal,
		"--setenv", "HOME", ContainerHome,
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "PI_CODING_AGENT_DIR", ContainerAgentDir,
	)
	if nodeVal != "" {
		argv = append(argv, "--setenv", "NODE_OPTIONS", nodeVal)
	}

	seen := make(map[string]struct{}, len(sandboxAllow)+len(roleAllow))
	allowed := make([]string, 0, len(sandboxAllow)+len(roleAllow))
	for _, list := range [][]string{sandboxAllow, roleAllow} {
		for _, name := range list {
			if name == "" || fixedEnvKeys[name] {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			allowed = append(allowed, name)
		}
	}
	slices.Sort(allowed)
	for _, name := range allowed {
		if val, ok := envMap[name]; ok {
			argv = append(argv, "--setenv", name, val)
		}
	}
	return argv
}

func rewritePiSession(argv []string, newPath string) {
	for i := 0; i < len(argv); i++ {
		if argv[i] == "--" {
			return
		}
		if argv[i] == "--session" && i+1 < len(argv) {
			argv[i+1] = newPath
			return
		}
	}
}

func isRelativeUsrTarget(target string) bool {
	if target == "" || filepath.IsAbs(target) || strings.ContainsRune(target, '\x00') {
		return false
	}
	cleaned := filepath.Clean(target)
	return cleaned == "usr" || strings.HasPrefix(cleaned, "usr/")
}

func isWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func pathsOverlap(a, b string) bool {
	return isWithin(a, b) || isWithin(b, a)
}
