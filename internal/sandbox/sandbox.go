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
	// ErrWorkdirNotAllowed indicates the workspace is outside sandbox.allowed_workdir_roots.
	ErrWorkdirNotAllowed = errors.New("workdir is outside allowed_workdir_roots")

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
	UserHomeDir  func() (string, error)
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

// Plan holds the computed Bubblewrap command line, filtered child environment,
// and resolved metadata.
type Plan struct {
	Argv         []string
	Env          []string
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

func (p *Planner) userHomeDir() (string, error) {
	if p != nil && p.UserHomeDir != nil {
		return p.UserHomeDir()
	}
	return os.UserHomeDir()
}

func (p *Planner) checkSafeDirectory(path string) error {
	clean := filepath.Clean(path)
	if config.IsUnsafeWorkdirPath(clean) {
		return fmt.Errorf("path %q is a forbidden root or system directory", clean)
	}
	if home, err := p.userHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		cleanHome := filepath.Clean(home)
		if clean == cleanHome {
			return fmt.Errorf("path %q must not be the user home directory", clean)
		}
		if resolvedHome, rerr := p.evalSymlinks(cleanHome); rerr == nil && clean == filepath.Clean(resolvedHome) {
			return fmt.Errorf("path %q must not be the user home directory", clean)
		}
	}
	return nil
}

// ValidateWorkdir enforces the sandbox workdir safety bounds (root/system/home,
// protected-path overlap, and allowed_workdir_roots) without requiring bwrap.
func (p *Planner) ValidateWorkdir(workdir, stateDir, stageDir, childDir string, allowedRoots []string) (string, error) {
	canonWork, _, err := p.validateWorkdirAndProtected(workdir, stateDir, stageDir, childDir, allowedRoots)
	return canonWork, err
}

func (p *Planner) validateWorkdirAndProtected(workdir, stateDir, stageDir, childDir string, allowedRoots []string) (string, []string, error) {
	canonWork, err := p.resolveWorkdir(workdir)
	if err != nil {
		return "", nil, err
	}
	canonState, err := p.canonicalizeMaybeMissing(stateDir)
	if err != nil {
		return "", nil, fmt.Errorf("%w: state dir: %v", ErrInvalidWorkdir, err)
	}
	canonStage, err := p.canonicalizeMaybeMissing(stageDir)
	if err != nil {
		return "", nil, fmt.Errorf("%w: stage dir: %v", ErrInvalidWorkdir, err)
	}
	canonChild, err := p.canonicalizeMaybeMissing(childDir)
	if err != nil {
		return "", nil, fmt.Errorf("%w: child dir: %v", ErrInvalidWorkdir, err)
	}

	if err := p.checkSafeDirectory(canonWork); err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalidWorkdir, err)
	}
	protected := []string{canonState, canonStage, canonChild}
	for _, prot := range protected {
		if prot != "" && pathsOverlap(canonWork, prot) {
			return "", nil, fmt.Errorf("%w: workdir %q overlaps protected path %q", ErrInvalidWorkdir, canonWork, prot)
		}
	}
	if err := p.checkAllowedWorkdirRoots(canonWork, allowedRoots); err != nil {
		return "", nil, err
	}
	return canonWork, protected, nil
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

	canonWork, protected, err := p.validateWorkdirAndProtected(
		req.Workdir, req.StateDir, req.StageDir, req.ChildDir, req.Sandbox.AllowedWorkdirRoots,
	)
	if err != nil {
		return Plan{}, err
	}
	canonStage := protected[1]
	canonChild := protected[2]

	gitPaths, err := resolveGitPaths(canonWork, protected, p)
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
	argv = append(argv, "--cap-drop", "ALL")

	env, fixedArgs := buildSandboxEnv(req.HostEnv, req.Sandbox.EnvAllowlist, req.Role.EnvAllowlist, req.Role.MaxHeapMB)
	argv = append(argv, fixedArgs...)

	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")

	usrInfo, err := p.stat("/usr")
	if err != nil || !usrInfo.IsDir() {
		return Plan{}, fmt.Errorf("%w: mandatory /usr directory is unavailable", ErrSandboxUnavailable)
	}
	argv = append(argv, "--ro-bind", "/usr", "/usr")
	mountedRO := []string{"/usr"}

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
			mountedRO = append(mountedRO, entry)
			continue
		}
		if info.IsDir() {
			argv = append(argv, "--ro-bind", entry, entry)
			mountedRO = append(mountedRO, entry)
			continue
		}
		return Plan{}, fmt.Errorf("%w: %s is neither a symlink nor a directory", ErrSandboxUnavailable, entry)
	}

	for _, entry := range optionalROBinds {
		if _, serr := p.stat(entry); serr == nil {
			argv = append(argv, "--ro-bind", entry, entry)
			mountedRO = append(mountedRO, entry)
		}
	}
	if allowNet {
		for _, entry := range networkROBinds {
			if _, serr := p.stat(entry); serr == nil {
				argv = append(argv, "--ro-bind", entry, entry)
			}
		}
	}

	preBinds, nestedBinds, err := p.partitionReadOnlyBinds(req.Sandbox.ReadOnlyBinds, canonWork, protected, req.Role.Readonly)
	if err != nil {
		return Plan{}, err
	}
	for _, resolved := range preBinds {
		argv = append(argv, "--ro-bind", resolved, resolved)
		mountedRO = append(mountedRO, resolved)
	}
	mountedRO = append(mountedRO, nestedBinds...)

	if req.Role.Backend == "pi" && req.Role.Binary != "" {
		if err := p.validatePiBinaryMount(req.Role.Binary, mountedRO); err != nil {
			return Plan{}, err
		}
	}

	if req.Role.Backend == "pi" {
		argv = append(
			argv,
			"--tmpfs", ContainerAgentDir,
			"--ro-bind", filepath.Join(canonStage, "role.json"), filepath.Join(ContainerAgentDir, "role.json"),
		)
		if req.Sandbox.PiModelsPath != "" {
			argv = append(
				argv,
				"--ro-bind", filepath.Join(canonStage, "models.json"), filepath.Join(ContainerAgentDir, "models.json"),
			)
		}
		argv = append(argv, "--bind", canonChild, ContainerRunDir)
	} else {
		argv = append(
			argv,
			"--ro-bind", canonStage, ContainerAgentDir,
			"--bind", canonChild, ContainerRunDir,
		)
	}

	if req.Role.Readonly {
		argv = append(argv, "--ro-bind", canonWork, canonWork)
		for _, gp := range gitPaths.ExternalROPaths(canonWork) {
			argv = append(argv, "--ro-bind", gp, gp)
		}
	} else {
		argv = append(argv, "--bind", canonWork, canonWork)
		seenRO := make(map[string]struct{})
		if gitPaths.DotGitPath != "" {
			seenRO[gitPaths.DotGitPath] = struct{}{}
			argv = append(argv, "--ro-bind", gitPaths.DotGitPath, gitPaths.DotGitPath)
		}
		for _, gp := range gitPaths.AllROPaths() {
			if _, dup := seenRO[gp]; dup {
				continue
			}
			seenRO[gp] = struct{}{}
			argv = append(argv, "--ro-bind", gp, gp)
		}
		for _, resolved := range nestedBinds {
			argv = append(argv, "--ro-bind", resolved, resolved)
		}
	}

	innerArgv := slices.Clone(req.WorkerArgv)
	if req.Role.Backend == "pi" {
		rewritePiSession(innerArgv, ContainerSessionPath)
	}
	argv = append(argv, "--chdir", canonWork, "--")
	argv = append(argv, innerArgv...)

	return Plan{
		Argv:         argv,
		Env:          env,
		Workdir:      canonWork,
		AllowNetwork: allowNet,
		Readonly:     req.Role.Readonly,
		BwrapPath:    bwrapBin,
		GitPaths:     gitPaths,
	}, nil
}

func (p *Planner) checkAllowedWorkdirRoots(canonWork string, roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			return fmt.Errorf("%w: allowed_workdir_root %q must be absolute", ErrInvalidWorkdir, root)
		}
		resolved, err := resolveExistingDir(root, p)
		if err != nil {
			return fmt.Errorf("%w: allowed_workdir_root %q: %v", ErrInvalidWorkdir, root, err)
		}
		if err := p.checkSafeDirectory(resolved); err != nil {
			return fmt.Errorf("%w: allowed_workdir_root %q: %v", ErrInvalidWorkdir, resolved, err)
		}
		if isWithin(canonWork, resolved) {
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrWorkdirNotAllowed, canonWork)
}

func (p *Planner) partitionReadOnlyBinds(binds []string, canonWork string, protected []string, readonly bool) (preBinds, nestedBinds []string, err error) {
	seen := make(map[string]struct{}, len(binds))
	for _, bind := range binds {
		if !filepath.IsAbs(bind) {
			return nil, nil, fmt.Errorf("%w: read_only_bind %q must be absolute", ErrInvalidWorkdir, bind)
		}
		if _, serr := p.stat(bind); serr != nil {
			return nil, nil, fmt.Errorf("%w: read_only_bind %q: %v", ErrSandboxUnavailable, bind, serr)
		}
		resolved, eerr := p.evalSymlinks(bind)
		if eerr != nil {
			return nil, nil, fmt.Errorf("%w: resolve read_only_bind %q: %v", ErrSandboxUnavailable, bind, eerr)
		}
		resolved = filepath.Clean(resolved)
		if resolved == "/" {
			return nil, nil, fmt.Errorf("%w: read_only_bind %q must not be \"/\"", ErrInvalidWorkdir, resolved)
		}
		for _, prot := range protected {
			if prot != "" && pathsOverlap(resolved, prot) {
				return nil, nil, fmt.Errorf("%w: read_only_bind %q overlaps protected path %q", ErrInvalidWorkdir, resolved, prot)
			}
		}
		if !readonly && isWithin(canonWork, resolved) {
			return nil, nil, fmt.Errorf("%w: read_only_bind %q must not equal or contain writable workdir %q", ErrInvalidWorkdir, resolved, canonWork)
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		if isWithin(resolved, canonWork) && resolved != canonWork {
			nestedBinds = append(nestedBinds, resolved)
		} else {
			preBinds = append(preBinds, resolved)
		}
	}
	return preBinds, nestedBinds, nil
}

func (p *Planner) validatePiBinaryMount(binary string, mountedRO []string) error {
	binPath := filepath.Clean(binary)
	if !filepath.IsAbs(binPath) || binPath == "/" {
		return fmt.Errorf("%w: role binary %q must be an absolute non-root path", ErrSandboxUnavailable, binary)
	}
	info, err := p.stat(binPath)
	if err != nil {
		return fmt.Errorf("%w: role binary %q: %v", ErrSandboxUnavailable, binPath, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return fmt.Errorf("%w: role binary %q must be a regular file", ErrSandboxUnavailable, binPath)
	}
	resolvedBin, err := p.evalSymlinks(binPath)
	if err != nil {
		return fmt.Errorf("%w: resolve role binary %q: %v", ErrSandboxUnavailable, binPath, err)
	}
	resolvedBin = filepath.Clean(resolvedBin)

	if !isCoveredByAny(binPath, mountedRO) || !isCoveredByAny(resolvedBin, mountedRO) {
		return fmt.Errorf(
			"%w: role binary %q (resolved %q) is not inside any read-only sandbox mount; add its directory to sandbox.read_only_binds",
			ErrSandboxUnavailable,
			binPath,
			resolvedBin,
		)
	}
	return nil
}

func isCoveredByAny(path string, roots []string) bool {
	for _, root := range roots {
		if isWithin(path, root) {
			return true
		}
	}
	return false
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

func buildSandboxEnv(hostEnv, sandboxAllow, roleAllow []string, maxHeapMB int) (env []string, fixedArgs []string) {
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

	// Keep only fixed non-secret container constants in argv so they survive
	// AT_SECURE if bwrap is setuid-root, while keeping all host and allowlisted
	// values strictly in cmd.Env (never in /proc/<pid>/cmdline).
	fixedArgs = []string{
		"--setenv", "HOME", ContainerHome,
		"--setenv", "TMPDIR", "/tmp",
		"--setenv", "PI_CODING_AGENT_DIR", ContainerAgentDir,
	}
	env = []string{
		"HOME=" + ContainerHome,
		"PATH=" + pathVal,
		"PI_CODING_AGENT_DIR=" + ContainerAgentDir,
		"TMPDIR=/tmp",
	}
	if nodeVal != "" {
		fixedArgs = append(fixedArgs, "--setenv", "NODE_OPTIONS", nodeVal)
		env = append(env, "NODE_OPTIONS="+nodeVal)
	}

	seen := make(map[string]struct{}, len(sandboxAllow)+len(roleAllow))
	allowed := make([]string, 0, len(sandboxAllow)+len(roleAllow))
	for _, list := range [][]string{sandboxAllow, roleAllow} {
		for _, name := range list {
			if name == "" || strings.ContainsAny(name, "=\x00") || fixedEnvKeys[name] {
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
			env = append(env, name+"="+val)
		}
	}
	slices.Sort(env)
	return env, fixedArgs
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
