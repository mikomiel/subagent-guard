package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
)

type fakeInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

func containsSeq(argv []string, seq ...string) bool {
	if len(seq) == 0 || len(seq) > len(argv) {
		return false
	}
	for i := 0; i <= len(argv)-len(seq); i++ {
		if slices.Equal(argv[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

func seqIndex(argv []string, seq ...string) int {
	for i := 0; i <= len(argv)-len(seq); i++ {
		if slices.Equal(argv[i:i+len(seq)], seq) {
			return i
		}
	}
	return -1
}

func TestPlannerScoutAndWriterArgv(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	stateDir := filepath.Join(tmp, "state")
	runDir := filepath.Join(stateDir, "runs", "r1")
	stageDir := filepath.Join(runDir, "stage")
	childDir := filepath.Join(runDir, "child")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatal(err)
	}

	p := &Planner{
		TargetOS: "linux",
		LookPath: func(name string) (string, error) {
			if name == "bwrap" {
				return "/usr/bin/bwrap", nil
			}
			return "", errors.New("not found")
		},
		Lstat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/bin":
				return fakeInfo{name: "bin", mode: fs.ModeSymlink}, nil
			case "/sbin":
				return fakeInfo{name: "sbin", mode: fs.ModeSymlink}, nil
			case "/lib":
				return fakeInfo{name: "lib", mode: fs.ModeDir | 0o755}, nil
			case "/lib64":
				return fakeInfo{name: "lib64", mode: fs.ModeSymlink}, nil
			default:
				return os.Lstat(path)
			}
		},
		Stat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/usr", "/etc/ssl", "/etc/resolv.conf":
				return fakeInfo{name: filepath.Base(path), mode: fs.ModeDir | 0o755}, nil
			case "/usr/local", "/etc/ca-certificates", "/etc/pki", "/etc/hosts":
				return nil, os.ErrNotExist
			default:
				return os.Stat(path)
			}
		},
		Readlink: func(path string) (string, error) {
			switch path {
			case "/bin":
				return "usr/bin", nil
			case "/sbin":
				return "usr/sbin", nil
			case "/lib64":
				return "usr/lib64", nil
			default:
				return "", os.ErrNotExist
			}
		},
	}

	hostEnv := []string{
		"PATH=/usr/bin:/bin",
		"SECRET_TOKEN=xyz",
		"ALLOWED_FLAG=1",
		"API_KEY=synthetic-secret-value",
		"ROLE_KEY=synthetic-role-secret",
		"HOME=/unexpected",
		"NODE_OPTIONS=--require /tmp/untrusted.js",
	}

	// Readonly scout: RO workspace, no network, merged-/usr symlinks, secret stripped,
	// allowlisted values passed via Plan.Env instead of bwrap argv.
	scoutPlan, err := p.Plan(PlanRequest{
		Sandbox: config.SandboxConfig{
			Enabled:      true,
			Fallback:     "fail",
			AllowNetwork: false,
			EnvAllowlist: []string{"ALLOWED_FLAG", "API_KEY", "HOME", "NODE_OPTIONS", "BAD=KEY", ""},
		},
		Role: config.RoleConfig{
			Backend:      "pi",
			Readonly:     true,
			EnvAllowlist: []string{"ROLE_KEY", "API_KEY"},
			MaxHeapMB:    384,
		},
		Workdir:    workDir,
		StateDir:   stateDir,
		RunDir:     runDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"pi", "--mode", "json", "--session", filepath.Join(childDir, "session.jsonl"), "inspect"},
		HostEnv:    hostEnv,
	})
	if err != nil {
		t.Fatalf("scout Plan() error = %v", err)
	}
	if !containsSeq(scoutPlan.Argv, "--die-with-parent", "--new-session", "--unshare-all", "--cap-drop", "ALL") {
		t.Fatalf("missing isolation flags: %v", scoutPlan.Argv)
	}
	if slices.Contains(scoutPlan.Argv, "--clearenv") {
		t.Fatalf("unexpected --clearenv in argv (breaks filtered cmd.Env inheritance): %v", scoutPlan.Argv)
	}
	if containsSeq(scoutPlan.Argv, "--share-net") || containsSeq(scoutPlan.Argv, "--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf") {
		t.Fatalf("network leaked into scout plan: %v", scoutPlan.Argv)
	}
	if !containsSeq(scoutPlan.Argv, "--symlink", "usr/bin", "/bin") || !containsSeq(scoutPlan.Argv, "--ro-bind", "/lib", "/lib") {
		t.Fatalf("missing merged-/usr entries: %v", scoutPlan.Argv)
	}
	if !containsSeq(scoutPlan.Argv, "--ro-bind", workDir, workDir) {
		t.Fatalf("expected RO workspace bind: %v", scoutPlan.Argv)
	}
	if !containsSeq(scoutPlan.Argv, "--setenv", "HOME", ContainerHome) ||
		!containsSeq(scoutPlan.Argv, "--setenv", "TMPDIR", "/tmp") ||
		!containsSeq(scoutPlan.Argv, "--setenv", "PI_CODING_AGENT_DIR", ContainerAgentDir) ||
		!containsSeq(scoutPlan.Argv, "--setenv", "NODE_OPTIONS", "--max-old-space-size=384") {
		t.Fatalf("missing fixed container setenv entries: %v", scoutPlan.Argv)
	}
	if containsSeq(scoutPlan.Argv, "--setenv", "PATH") {
		t.Fatalf("host PATH leaked into argv: %v", scoutPlan.Argv)
	}
	for _, forbidden := range []string{
		"ALLOWED_FLAG", "API_KEY", "synthetic-secret-value",
		"ROLE_KEY", "synthetic-role-secret",
		"SECRET_TOKEN", "xyz", "/tmp/untrusted.js",
	} {
		if slices.Contains(scoutPlan.Argv, forbidden) {
			t.Fatalf("env name or value %q leaked into argv: %v", forbidden, scoutPlan.Argv)
		}
	}
	for _, wantEnv := range []string{
		"HOME=" + ContainerHome,
		"TMPDIR=/tmp",
		"PI_CODING_AGENT_DIR=" + ContainerAgentDir,
		"NODE_OPTIONS=--max-old-space-size=384",
		"PATH=/usr/bin:/bin",
		"ALLOWED_FLAG=1",
		"API_KEY=synthetic-secret-value",
		"ROLE_KEY=synthetic-role-secret",
	} {
		if !slices.Contains(scoutPlan.Env, wantEnv) {
			t.Fatalf("missing %q in Plan.Env: %v", wantEnv, scoutPlan.Env)
		}
	}
	for _, envEntry := range scoutPlan.Env {
		if strings.HasPrefix(envEntry, "SECRET_TOKEN=") || envEntry == "HOME=/unexpected" || strings.Contains(envEntry, "/tmp/untrusted.js") {
			t.Fatalf("unexpected env entry leaked into Plan.Env: %q", envEntry)
		}
	}
	if !containsSeq(scoutPlan.Argv, "--session", ContainerSessionPath) {
		t.Fatalf("pi --session was not rewritten: %v", scoutPlan.Argv)
	}
	roleStage := filepath.Join(stageDir, "role.json")
	modelsStage := filepath.Join(stageDir, "models.json")
	roleTarget := filepath.Join(ContainerAgentDir, "role.json")
	modelsTarget := filepath.Join(ContainerAgentDir, "models.json")
	tmpfsIdx := seqIndex(scoutPlan.Argv, "--tmpfs", ContainerAgentDir)
	roleROIdx := seqIndex(scoutPlan.Argv, "--ro-bind", roleStage, roleTarget)
	if tmpfsIdx < 0 || roleROIdx <= tmpfsIdx ||
		containsSeq(scoutPlan.Argv, "--ro-bind", stageDir, ContainerAgentDir) ||
		containsSeq(scoutPlan.Argv, "--ro-bind", modelsStage, modelsTarget) ||
		!containsSeq(scoutPlan.Argv, "--bind", childDir, ContainerRunDir) {
		t.Fatalf("unexpected pi tmpfs/staged binds (tmpfs=%d roleRO=%d): %v", tmpfsIdx, roleROIdx, scoutPlan.Argv)
	}

	piModelsPlan, err := p.Plan(PlanRequest{
		Sandbox: config.SandboxConfig{
			Enabled:      true,
			Fallback:     "fail",
			PiModelsPath: filepath.Join(tmp, "models.json"),
		},
		Role: config.RoleConfig{
			Backend:   "pi",
			Readonly:  true,
			MaxHeapMB: 384,
		},
		Workdir:    workDir,
		StateDir:   stateDir,
		RunDir:     runDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"pi", "--mode", "json", "inspect"},
		HostEnv:    hostEnv,
	})
	if err != nil {
		t.Fatalf("piModelsPlan Plan() error = %v", err)
	}
	mtIdx := seqIndex(piModelsPlan.Argv, "--tmpfs", ContainerAgentDir)
	mrIdx := seqIndex(piModelsPlan.Argv, "--ro-bind", roleStage, roleTarget)
	mmIdx := seqIndex(piModelsPlan.Argv, "--ro-bind", modelsStage, modelsTarget)
	if mtIdx < 0 || mrIdx <= mtIdx || mmIdx <= mtIdx ||
		containsSeq(piModelsPlan.Argv, "--ro-bind", stageDir, ContainerAgentDir) {
		t.Fatalf("unexpected pi+models binds (tmpfs=%d role=%d models=%d): %v", mtIdx, mrIdx, mmIdx, piModelsPlan.Argv)
	}

	// Writer with network override: RW workspace, .git overlaid RO AFTER --bind.
	netTrue := true
	writerPlan, err := p.Plan(PlanRequest{
		Sandbox: config.SandboxConfig{Enabled: true, Fallback: "fail", AllowNetwork: false},
		Role: config.RoleConfig{
			Backend:      "command",
			Readonly:     false,
			AllowNetwork: &netTrue,
			MaxHeapMB:    512,
		},
		Workdir:    workDir,
		StateDir:   stateDir,
		RunDir:     runDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"/bin/true"},
		HostEnv:    hostEnv,
	})
	if err != nil {
		t.Fatalf("writer Plan() error = %v", err)
	}
	if !containsSeq(writerPlan.Argv, "--ro-bind", stageDir, ContainerAgentDir) {
		t.Fatalf("expected non-pi backend to ro-bind stageDir directly: %v", writerPlan.Argv)
	}
	if !containsSeq(writerPlan.Argv, "--share-net") || !containsSeq(writerPlan.Argv, "--ro-bind", "/etc/resolv.conf", "/etc/resolv.conf") {
		t.Fatalf("expected network enabled for writer override: %v", writerPlan.Argv)
	}
	bindIdx := seqIndex(writerPlan.Argv, "--bind", workDir, workDir)
	gitROIdx := seqIndex(writerPlan.Argv, "--ro-bind", filepath.Join(workDir, ".git"), filepath.Join(workDir, ".git"))
	if bindIdx < 0 || gitROIdx <= bindIdx {
		t.Fatalf("expected .git RO overlay after workspace bind (bind=%d gitRO=%d): %v", bindIdx, gitROIdx, writerPlan.Argv)
	}
}

func TestPlannerLinkedWorktreeAndFailures(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "wt")
	commonDir := filepath.Join(tmp, "repo.git")
	gitDir := filepath.Join(commonDir, "worktrees", "wt")
	stateDir := filepath.Join(tmp, "state")
	for _, d := range []string{workDir, gitDir, filepath.Join(stateDir, "stage"), filepath.Join(stateDir, "child")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(commonDir, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(commonDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := &Planner{
		TargetOS: "linux",
		LookPath: func(string) (string, error) { return "/usr/bin/bwrap", nil },
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr" {
				return fakeInfo{name: "usr", mode: fs.ModeDir | 0o755}, nil
			}
			if strings.HasPrefix(path, "/etc/") || path == "/usr/local" {
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		},
		Lstat: func(path string) (os.FileInfo, error) {
			if path == "/bin" || path == "/sbin" || path == "/lib" || path == "/lib64" {
				return nil, os.ErrNotExist
			}
			return os.Lstat(path)
		},
	}

	plan, err := p.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
		Workdir:    workDir,
		StateDir:   stateDir,
		RunDir:     stateDir,
		StageDir:   filepath.Join(stateDir, "stage"),
		ChildDir:   filepath.Join(stateDir, "child"),
		WorkerArgv: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("linked worktree Plan() error = %v", err)
	}
	for _, ro := range []string{filepath.Join(workDir, ".git"), gitDir, commonDir} {
		if !containsSeq(plan.Argv, "--ro-bind", ro, ro) {
			t.Fatalf("missing RO git path %s in %v", ro, plan.Argv)
		}
	}

	// Missing bwrap fails closed.
	missingBwrap := &Planner{
		TargetOS: "linux",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	}
	if _, err := missingBwrap.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", MaxHeapMB: 128},
		Workdir:    workDir,
		StageDir:   filepath.Join(stateDir, "stage"),
		ChildDir:   filepath.Join(stateDir, "child"),
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable, got %v", err)
	}

	// Non-Linux fails closed.
	nonLinux := &Planner{TargetOS: "darwin"}
	if _, err := nonLinux.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", MaxHeapMB: 128},
		Workdir:    workDir,
		StageDir:   filepath.Join(stateDir, "stage"),
		ChildDir:   filepath.Join(stateDir, "child"),
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable on darwin, got %v", err)
	}

	// Malformed .git pointer fails closed.
	badWork := filepath.Join(tmp, "bad")
	if err := os.Mkdir(badWork, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badWork, ".git"), []byte("not-a-pointer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", MaxHeapMB: 128},
		Workdir:    badWork,
		StateDir:   stateDir,
		StageDir:   filepath.Join(stateDir, "stage"),
		ChildDir:   filepath.Join(stateDir, "child"),
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrInvalidGitPointer) {
		t.Fatalf("expected ErrInvalidGitPointer, got %v", err)
	}

	// Overlapping writable workdir and state dir fails closed.
	if _, err := p.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
		Workdir:    stateDir,
		StateDir:   stateDir,
		StageDir:   filepath.Join(stateDir, "stage"),
		ChildDir:   filepath.Join(stateDir, "child"),
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrInvalidWorkdir) {
		t.Fatalf("expected ErrInvalidWorkdir for overlap, got %v", err)
	}
}

func TestStageRoleConfigAndWriterLocker(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	stageDir, cleanup, err := StageRoleConfig(parent, "scout", config.RoleConfig{
		Backend:   "pi",
		Provider:  "example",
		Model:     "example-model",
		Effort:    "low",
		Readonly:  true,
		Tools:     []string{"read"},
		MaxHeapMB: 256,
		TimeoutS:  60,
	})
	if err != nil {
		t.Fatalf("StageRoleConfig() error = %v", err)
	}
	di, err := os.Stat(stageDir)
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("stage dir mode = %v err=%v, want 0700", di.Mode().Perm(), err)
	}
	fi, err := os.Stat(filepath.Join(stageDir, "role.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("role.json mode = %v err=%v, want 0600", fi.Mode().Perm(), err)
	}
	if err := cleanup(); err != nil {
		t.Fatalf("cleanup() error = %v", err)
	}
	if _, err := os.Stat(stageDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage dir still exists after cleanup: %v", err)
	}

	// Single-writer exclusion, symlink alias, concurrent scouts, and Hold().
	stateDir := filepath.Join(t.TempDir(), "state")
	realWork := filepath.Join(t.TempDir(), "real")
	if err := os.Mkdir(realWork, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasWork := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(realWork, aliasWork); err != nil {
		t.Fatal(err)
	}

	locker := NewWriterLocker()
	defer func() { _ = locker.Close() }()

	// Concurrent scouts do not block each other or writers.
	s1, err := locker.Acquire(stateDir, realWork, true)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := locker.Acquire(stateDir, aliasWork, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s1.Release(); _ = s2.Release() }()

	w1, err := locker.Acquire(stateDir, realWork, false)
	if err != nil {
		t.Fatalf("first writer Acquire() error = %v", err)
	}
	if _, err := locker.Acquire(stateDir, aliasWork, false); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("symlink alias writer Acquire() error = %v, want ErrWriterLockHeld", err)
	}
	// ClearHeld refuses while an active (non-held) writer holds the lock.
	if err := locker.ClearHeld(stateDir, realWork); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("ClearHeld on active same-locker writer: err=%v, want ErrWriterLockHeld", err)
	}
	lockerOther := NewWriterLocker()
	defer func() { _ = lockerOther.Close() }()
	if err := lockerOther.ClearHeld(stateDir, realWork); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("ClearHeld on active cross-locker flock: err=%v, want ErrWriterLockHeld", err)
	}

	// Hold keeps the lock reserved even if Release is called, and survives Close() via .held.json.
	if err := w1.Hold("run-unproven-1"); err != nil {
		t.Fatalf("Hold() error = %v", err)
	}
	if err := w1.Release(); err != nil {
		t.Fatalf("Release after Hold error = %v", err)
	}
	if _, err := locker.Acquire(stateDir, realWork, false); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("held writer lock did not block next writer: %v", err)
	}
	// Same-locker ClearHeld releases held entry AND removes .held.json so same locker admits again.
	if err := locker.ClearHeld(stateDir, realWork); err != nil {
		t.Fatalf("same-locker ClearHeld() error = %v", err)
	}
	wSame, err := locker.Acquire(stateDir, realWork, false)
	if err != nil {
		t.Fatalf("same-locker post-ClearHeld Acquire() error = %v", err)
	}
	// Hold again, close locker, and verify durable hold blocks fresh WriterLocker.
	if err := wSame.Hold("run-unproven-2"); err != nil {
		t.Fatalf("second Hold() error = %v", err)
	}
	if err := locker.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// A fresh WriterLocker still refuses writes until ClearHeld is invoked.
	locker2 := NewWriterLocker()
	defer func() { _ = locker2.Close() }()
	if _, err := locker2.Acquire(stateDir, realWork, false); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("expected durable hold to block fresh WriterLocker, got %v", err)
	}
	if err := locker2.ClearHeld(stateDir, realWork); err != nil {
		t.Fatalf("ClearHeld() error = %v", err)
	}
	// After ClearHeld, a new writer acquires cleanly.
	w2, err := locker2.Acquire(stateDir, realWork, false)
	if err != nil {
		t.Fatalf("post-ClearHeld Acquire() error = %v", err)
	}
	if err := w2.Release(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(GitPaths{}.ExternalROPaths(realWork), []string{}) {
		t.Fatal("expected empty external RO paths")
	}
}

func TestEnsurePrivateDirAndLockHardening(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission test")
	}
	t.Parallel()

	base := t.TempDir()
	// Relative and root paths rejected.
	for _, bad := range []string{"", "   ", "rel/state", "/", filepath.Join(base, "bad\x00dir")} {
		if err := EnsurePrivateDir(bad); err == nil {
			t.Fatalf("EnsurePrivateDir(%q) succeeded, want error", bad)
		}
	}

	// Missing nested directory is created with 0700.
	created := filepath.Join(base, "nested", "state")
	if err := EnsurePrivateDir(created); err != nil {
		t.Fatalf("EnsurePrivateDir(created) error = %v", err)
	}
	if info, err := os.Lstat(created); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("created mode = %v err=%v, want 0700", info.Mode().Perm(), err)
	}

	// Pre-existing 0755 directory is rejected rather than chmodded.
	openDir := filepath.Join(base, "open-dir")
	if err := os.Mkdir(openDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(openDir); err == nil || !strings.Contains(err.Error(), "unsafe permissions") {
		t.Fatalf("EnsurePrivateDir(0755) err = %v, want unsafe permissions error", err)
	}

	// Symlink directory is rejected without following.
	linkDir := filepath.Join(base, "link-dir")
	if err := os.Symlink(created, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(linkDir); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("EnsurePrivateDir(symlink) err = %v, want symlink error", err)
	}

	// Regular file at target is rejected.
	regFile := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(regFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(regFile); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("EnsurePrivateDir(file) err = %v, want not a directory error", err)
	}

	// WriterLocker rejects symlinked locks dir, 0755 locks dir, and symlinked lock/held files.
	work := filepath.Join(base, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	locker := NewWriterLocker()
	defer func() { _ = locker.Close() }()

	if _, err := locker.Acquire(openDir, work, false); err == nil {
		t.Fatal("Acquire with 0755 state_dir succeeded, want error")
	}

	openLocksState := filepath.Join(base, "open-locks-state")
	if err := os.Mkdir(openLocksState, 0o700); err != nil {
		t.Fatal(err)
	}
	openLocksDir := filepath.Join(openLocksState, "locks")
	if err := os.Mkdir(openLocksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openLocksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := locker.Acquire(openLocksState, work, false); err == nil {
		t.Fatal("Acquire with 0755 locks dir succeeded, want error")
	}

	symState := filepath.Join(base, "sym-locks-state")
	if err := os.Mkdir(symState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(created, filepath.Join(symState, "locks")); err != nil {
		t.Fatal(err)
	}
	if _, err := locker.Acquire(symState, work, false); err == nil {
		t.Fatal("Acquire with symlinked locks dir succeeded, want error")
	}
	if err := locker.ClearHeld(symState, work); err == nil {
		t.Fatal("ClearHeld with symlinked locks dir succeeded, want error")
	}

	fileSymState := filepath.Join(base, "file-sym-state")
	if err := EnsurePrivateDir(fileSymState); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(filepath.Join(fileSymState, "locks")); err != nil {
		t.Fatal(err)
	}
	canonWork, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	lockPath, heldPath := lockPaths(fileSymState, filepath.Clean(canonWork))
	decoy := filepath.Join(base, "decoy")
	if err := os.WriteFile(decoy, []byte(`{"run_id":"decoy"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, heldPath); err != nil {
		t.Fatal(err)
	}
	if _, err := locker.Acquire(fileSymState, work, false); err == nil || !strings.Contains(err.Error(), "invalid held lock marker") {
		t.Fatalf("Acquire with symlinked held marker err = %v, want invalid held lock marker", err)
	}
	if err := locker.ClearHeld(fileSymState, work); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("ClearHeld with symlinked held marker err = %v, want symlink error", err)
	}
	if err := os.Remove(heldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, lockPath); err != nil {
		t.Fatal(err)
	}
	if _, err := locker.Acquire(fileSymState, work, false); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Acquire with symlinked lockfile err = %v, want symlink error", err)
	}
	if err := locker.ClearHeld(fileSymState, work); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("ClearHeld with symlinked lockfile err = %v, want symlink error", err)
	}
}

func TestStageRoleConfigWithModels(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	modelsPath := filepath.Join(tmp, "models.json")
	modelsJSON := `{"providers":{"example":{"baseUrl":"https://api.example.test/v1"}}}` + "\n"
	if err := os.WriteFile(modelsPath, []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	parentOK := filepath.Join(tmp, "ok")
	if err := os.Mkdir(parentOK, 0o700); err != nil {
		t.Fatal(err)
	}
	stageDir, cleanup, err := StageRoleConfigWithModels(parentOK, "coder", config.RoleConfig{
		Backend:   "pi",
		Binary:    "/usr/local/share/pi/bin/pi",
		MaxHeapMB: 256,
		TimeoutS:  60,
	}, modelsPath)
	if err != nil {
		t.Fatalf("StageRoleConfigWithModels() error = %v", err)
	}
	roleBytes, err := os.ReadFile(filepath.Join(stageDir, "role.json"))
	if err != nil || !strings.Contains(string(roleBytes), `"binary":"/usr/local/share/pi/bin/pi"`) {
		t.Fatalf("role.json missing binary field: %q err=%v", string(roleBytes), err)
	}
	fi, err := os.Stat(filepath.Join(stageDir, "models.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("models.json mode = %v err=%v, want 0600", fi.Mode().Perm(), err)
	}
	gotModels, err := os.ReadFile(filepath.Join(stageDir, "models.json"))
	if err != nil || string(gotModels) != modelsJSON {
		t.Fatalf("models.json = %q err=%v, want %q", string(gotModels), err, modelsJSON)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stageDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage dir still exists after cleanup: %v", err)
	}

	// Non-pi roles do not stage models.json.
	parentCmd := filepath.Join(tmp, "cmd")
	if err := os.Mkdir(parentCmd, 0o700); err != nil {
		t.Fatal(err)
	}
	cmdStage, cmdCleanup, err := StageRoleConfigWithModels(parentCmd, "cmd", config.RoleConfig{
		Backend:   "command",
		Command:   []string{"/bin/true"},
		MaxHeapMB: 128,
		TimeoutS:  30,
	}, modelsPath)
	if err != nil {
		t.Fatalf("command StageRoleConfigWithModels() error = %v", err)
	}
	defer func() { _ = cmdCleanup() }()
	if _, err := os.Stat(filepath.Join(cmdStage, "models.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no models.json for command backend, got err=%v", err)
	}

	symlinkPath := filepath.Join(tmp, "models-link.json")
	if err := os.Symlink(modelsPath, symlinkPath); err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(tmp, "models-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	oversizedPath := filepath.Join(tmp, "models-big.json")
	if err := os.WriteFile(oversizedPath, []byte(`{"x":"`+strings.Repeat("a", config.MaxConfigBytes)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	badJSONPath := filepath.Join(tmp, "models-bad.json")
	if err := os.WriteFile(badJSONPath, []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}
	arrayJSONPath := filepath.Join(tmp, "models-array.json")
	if err := os.WriteFile(arrayJSONPath, []byte(`[]`), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		path string
		want string
	}{
		{"missing", filepath.Join(tmp, "missing.json"), "lstat pi_models_path"},
		{"symlink", symlinkPath, "must not be a symlink"},
		{"directory", dirPath, "must be a regular file"},
		{"oversized", oversizedPath, "exceeds maximum size"},
		{"invalid json", badJSONPath, "decode pi_models_path"},
		{"non-object json", arrayJSONPath, "JSON object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := filepath.Join(tmp, "fail-"+strings.ReplaceAll(tc.name, " ", "-"))
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, _, err := StageRoleConfigWithModels(parent, "coder", config.RoleConfig{Backend: "pi"}, tc.path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err=%v, want substring %q", tc.name, err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(parent, "stage")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s: stage dir was not cleaned up on failure: err=%v", tc.name, err)
			}
		})
	}
}

func TestPlannerPiBinaryMountValidation(t *testing.T) {
	t.Parallel()

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(tmp, "work")
	stateDir := filepath.Join(tmp, "state")
	stageDir := filepath.Join(stateDir, "stage")
	childDir := filepath.Join(stateDir, "child")
	piTree := filepath.Join(tmp, "pi-tree")
	outsideDir := filepath.Join(tmp, "outside")
	for _, d := range []string{workDir, stageDir, childDir, filepath.Join(piTree, "releases", "1"), filepath.Join(piTree, "current", "bin"), outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	realCLI := filepath.Join(piTree, "releases", "1", "cli.js")
	if err := os.WriteFile(realCLI, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	internalLink := filepath.Join(piTree, "current", "bin", "pi")
	if err := os.Symlink(filepath.Join("..", "..", "releases", "1", "cli.js"), internalLink); err != nil {
		t.Fatal(err)
	}
	outsideCLI := filepath.Join(outsideDir, "cli.js")
	if err := os.WriteFile(outsideCLI, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	escapingLink := filepath.Join(piTree, "current", "bin", "pi-escape")
	if err := os.Symlink(outsideCLI, escapingLink); err != nil {
		t.Fatal(err)
	}

	basePlanner := &Planner{
		TargetOS: "linux",
		LookPath: func(string) (string, error) { return "/usr/bin/bwrap", nil },
		Lstat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/bin":
				return fakeInfo{name: "bin", mode: os.ModeSymlink | 0o777}, nil
			case "/sbin", "/lib", "/lib64":
				return nil, os.ErrNotExist
			default:
				return os.Lstat(path)
			}
		},
		Stat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/usr", "/usr/local":
				return fakeInfo{name: filepath.Base(path), mode: os.ModeDir | 0o755}, nil
			case "/usr/local/bin/pi", "/bin/pi":
				return fakeInfo{name: "pi", mode: 0o755}, nil
			case "/etc/ssl", "/etc/ca-certificates", "/etc/pki":
				return nil, os.ErrNotExist
			default:
				return os.Stat(path)
			}
		},
		Readlink: func(path string) (string, error) {
			if path == "/bin" {
				return "usr/bin", nil
			}
			return os.Readlink(path)
		},
		EvalSymlinks: func(path string) (string, error) {
			switch path {
			case "/usr/local/bin/pi":
				return "/usr/local/bin/pi", nil
			case "/bin/pi":
				return "/usr/bin/pi", nil
			default:
				return filepath.EvalSymlinks(path)
			}
		},
	}

	planWith := func(binary string, roBinds []string) (Plan, error) {
		return basePlanner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail", ReadOnlyBinds: roBinds},
			Role:       config.RoleConfig{Backend: "pi", Binary: binary, Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{binary, "--mode", "json"},
		})
	}

	if _, err := planWith(internalLink, nil); !errors.Is(err, ErrSandboxUnavailable) || !strings.Contains(err.Error(), "sandbox.read_only_binds") {
		t.Fatalf("expected ErrSandboxUnavailable mentioning sandbox.read_only_binds, got %v", err)
	}
	if _, err := planWith(escapingLink, []string{piTree}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable for escaping symlink, got %v", err)
	}
	if _, err := planWith(filepath.Join(tmp, "missing-pi"), []string{piTree}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable for missing binary, got %v", err)
	}
	if _, err := planWith(piTree, []string{piTree}); !errors.Is(err, ErrSandboxUnavailable) {
		t.Fatalf("expected ErrSandboxUnavailable for directory binary, got %v", err)
	}

	planBound, err := planWith(internalLink, []string{piTree})
	if err != nil {
		t.Fatalf("bound internal symlink Plan() error = %v", err)
	}
	if !containsSeq(planBound.Argv, "--ro-bind", piTree, piTree) {
		t.Fatalf("expected --ro-bind %s %s in argv: %v", piTree, piTree, planBound.Argv)
	}
	if !containsSeq(planBound.Argv, "--", internalLink, "--mode", "json") {
		t.Fatalf("expected inner argv starting with %s: %v", internalLink, planBound.Argv)
	}
	if _, err := planWith("/usr/local/bin/pi", nil); err != nil {
		t.Fatalf("/usr/local/bin/pi Plan() error = %v", err)
	}
	if _, err := planWith("/bin/pi", nil); err != nil {
		t.Fatalf("/bin/pi merged-/usr Plan() error = %v", err)
	}
}

func TestPlannerGitPointerSecurityAndInWorkdirOverlay(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	stageDir := filepath.Join(stateDir, "stage")
	childDir := filepath.Join(stateDir, "child")
	nonGitDir := filepath.Join(tmp, "plain-dir")
	for _, d := range []string{stageDir, childDir, nonGitDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p := &Planner{
		TargetOS:    "linux",
		LookPath:    func(string) (string, error) { return "/usr/bin/bwrap", nil },
		UserHomeDir: func() (string, error) { return filepath.Join(tmp, "userhome"), nil },
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr" {
				return fakeInfo{name: "usr", mode: fs.ModeDir | 0o755}, nil
			}
			if strings.HasPrefix(path, "/etc/") || path == "/usr/local" {
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		},
		Lstat: func(path string) (os.FileInfo, error) {
			if path == "/bin" || path == "/sbin" || path == "/lib" || path == "/lib64" {
				return nil, os.ErrNotExist
			}
			return os.Lstat(path)
		},
	}

	// Malicious .git pointers must fail closed with ErrInvalidGitPointer.
	ancestor := filepath.Join(tmp, "anc")
	nestedWork := filepath.Join(ancestor, "sub")
	if err := os.MkdirAll(nestedWork, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		work   string
		target string
	}{
		{name: "root", work: filepath.Join(tmp, "w-root"), target: "/"},
		{name: "state dir", work: filepath.Join(tmp, "w-state"), target: stateDir},
		{name: "non-git dir", work: filepath.Join(tmp, "w-nongit"), target: nonGitDir},
		{name: "ancestor of workdir", work: nestedWork, target: ancestor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(tc.work, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(tc.work, ".git"), []byte("gitdir: "+tc.target+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := p.Plan(PlanRequest{
				Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
				Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
				Workdir:    tc.work,
				StateDir:   stateDir,
				StageDir:   stageDir,
				ChildDir:   childDir,
				WorkerArgv: []string{"/bin/true"},
			})
			if !errors.Is(err, ErrInvalidGitPointer) {
				t.Fatalf("%s: got err=%v, want ErrInvalidGitPointer", tc.name, err)
			}
		})
	}

	// In-workdir gitdir and commondir MUST be overlaid RO after --bind canonWork canonWork.
	inWork := filepath.Join(tmp, "in-work")
	inGitData := filepath.Join(inWork, ".git-data")
	inCommon := filepath.Join(inWork, ".git-common")
	for _, d := range []string{inGitData, filepath.Join(inCommon, "objects")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(inCommon, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inGitData, "HEAD"), []byte("abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inGitData, "commondir"), []byte("../.git-common\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inWork, ".git"), []byte("gitdir: .git-data\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := p.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
		Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
		Workdir:    inWork,
		StateDir:   stateDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("in-workdir gitdir Plan() error = %v", err)
	}
	bindIdx := seqIndex(plan.Argv, "--bind", inWork, inWork)
	for _, ro := range []string{filepath.Join(inWork, ".git"), inGitData, inCommon} {
		idx := seqIndex(plan.Argv, "--ro-bind", ro, ro)
		if idx <= bindIdx {
			t.Fatalf("expected %s RO overlay after workspace bind (bind=%d idx=%d): %v", ro, bindIdx, idx, plan.Argv)
		}
	}
}

func TestPlannerWorkdirSafetyAllowedRootsAndNestedROBinds(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	allowedRoot := filepath.Join(tmp, "allowed")
	insideWork := filepath.Join(allowedRoot, "repo")
	outsideWork := filepath.Join(tmp, "outside")
	stateParent := filepath.Join(tmp, "parent-of-state")
	stateDir := filepath.Join(stateParent, "state")
	stageDir := filepath.Join(stateDir, "stage")
	childDir := filepath.Join(stateDir, "child")
	nestedRO := filepath.Join(insideWork, "locked-sub")
	for _, d := range []string{insideWork, outsideWork, stageDir, childDir, nestedRO} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	p := &Planner{
		TargetOS:    "linux",
		LookPath:    func(string) (string, error) { return "/usr/bin/bwrap", nil },
		UserHomeDir: func() (string, error) { return filepath.Join(tmp, "userhome"), nil },
		Stat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/usr", "/tmp", "/etc":
				return fakeInfo{name: filepath.Base(path), mode: fs.ModeDir | 0o755}, nil
			}
			if strings.HasPrefix(path, "/etc/") || path == "/usr/local" {
				return nil, os.ErrNotExist
			}
			return os.Stat(path)
		},
		Lstat: func(path string) (os.FileInfo, error) {
			if path == "/bin" || path == "/sbin" || path == "/lib" || path == "/lib64" {
				return nil, os.ErrNotExist
			}
			return os.Lstat(path)
		},
	}

	// Readonly role rejects forbidden roots and state overlap (including ancestor of stateDir).
	for _, bad := range []string{"/", "/tmp", "/etc", stateDir, stateParent} {
		_, err := p.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
			Workdir:    bad,
			StateDir:   stateDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/true"},
		})
		if !errors.Is(err, ErrInvalidWorkdir) {
			t.Fatalf("readonly workdir %q: got err=%v, want ErrInvalidWorkdir", bad, err)
		}
	}

	// AllowedWorkdirRoots allows inside and rejects outside.
	sbCfg := config.SandboxConfig{
		Enabled:             true,
		Fallback:            "fail",
		AllowedWorkdirRoots: []string{allowedRoot},
		ReadOnlyBinds:       []string{nestedRO},
	}
	plan, err := p.Plan(PlanRequest{
		Sandbox:    sbCfg,
		Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
		Workdir:    insideWork,
		StateDir:   stateDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"/bin/true"},
	})
	if err != nil {
		t.Fatalf("inside allowed root Plan() error = %v", err)
	}
	bindIdx := seqIndex(plan.Argv, "--bind", insideWork, insideWork)
	nestedIdx := seqIndex(plan.Argv, "--ro-bind", nestedRO, nestedRO)
	if bindIdx < 0 || nestedIdx <= bindIdx {
		t.Fatalf("expected nested read_only_bind after workspace bind (bind=%d nested=%d): %v", bindIdx, nestedIdx, plan.Argv)
	}

	if _, err := p.Plan(PlanRequest{
		Sandbox:    sbCfg,
		Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
		Workdir:    outsideWork,
		StateDir:   stateDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrWorkdirNotAllowed) {
		t.Fatalf("outside allowed root: got err=%v, want ErrWorkdirNotAllowed", err)
	}

	// Ancestor read_only_bind is rejected for writable role.
	if _, err := p.Plan(PlanRequest{
		Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail", ReadOnlyBinds: []string{allowedRoot}},
		Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
		Workdir:    insideWork,
		StateDir:   stateDir,
		StageDir:   stageDir,
		ChildDir:   childDir,
		WorkerArgv: []string{"/bin/true"},
	}); !errors.Is(err, ErrInvalidWorkdir) {
		t.Fatalf("ancestor read_only_bind for writer: got err=%v, want ErrInvalidWorkdir", err)
	}
}

func TestRetentionLocks(t *testing.T) {
	t.Parallel()
	base := t.TempDir()

	// Missing stateDir returns a no-op release without creating it.
	missingState := filepath.Join(base, "missing-state")
	relMissing, err := AcquireRetentionReadLock(missingState)
	if err != nil {
		t.Fatalf("AcquireRetentionReadLock(missing) err = %v", err)
	}
	relMissing()
	if _, err := os.Lstat(missingState); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("AcquireRetentionReadLock created missing stateDir, err=%v", err)
	}

	// Shared read lock blocks exclusive write lock; releasing write lock unblocks read lock.
	stateDir := filepath.Join(base, "state")
	if err := EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	relRead, err := AcquireRetentionReadLock(stateDir)
	if err != nil {
		t.Fatalf("AcquireRetentionReadLock err = %v", err)
	}
	if relWrite, acquired, werr := TryAcquireRetentionWriteLock(stateDir); werr != nil || acquired || relWrite != nil {
		t.Fatalf("TryAcquireRetentionWriteLock while read-locked = (acquired=%t, err=%v), want (false, nil)", acquired, werr)
	}
	relRead()

	relWrite, acquired, err := TryAcquireRetentionWriteLock(stateDir)
	if err != nil || !acquired || relWrite == nil {
		t.Fatalf("TryAcquireRetentionWriteLock after read unlock = (acquired=%t, err=%v), want (true, nil)", acquired, err)
	}
	if relWrite2, acquired2, werr := TryAcquireRetentionWriteLock(stateDir); werr != nil || acquired2 || relWrite2 != nil {
		t.Fatalf("second TryAcquireRetentionWriteLock while write-locked = (acquired=%t, err=%v), want (false, nil)", acquired2, werr)
	}
	relWrite()

	relRead2, err := AcquireRetentionReadLock(stateDir)
	if err != nil {
		t.Fatalf("AcquireRetentionReadLock after write unlock err = %v", err)
	}
	relRead2()

	// Unsafe 0755 locks dir fails closed on both helpers.
	openState := filepath.Join(base, "open-state")
	if err := EnsurePrivateDir(openState); err != nil {
		t.Fatal(err)
	}
	openLocks := filepath.Join(openState, "locks")
	if err := os.Mkdir(openLocks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openLocks, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRetentionReadLock(openState); err == nil {
		t.Fatal("AcquireRetentionReadLock with 0755 locks/ succeeded, want error")
	}
	if _, _, err := TryAcquireRetentionWriteLock(openState); err == nil {
		t.Fatal("TryAcquireRetentionWriteLock with 0755 locks/ succeeded, want error")
	}

	// Symlinked retention.lock fails closed on both helpers.
	symState := filepath.Join(base, "sym-state")
	if err := EnsurePrivateDir(symState); err != nil {
		t.Fatal(err)
	}
	if err := EnsurePrivateDir(filepath.Join(symState, "locks")); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(base, "decoy")
	if err := os.WriteFile(decoy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, filepath.Join(symState, "locks", "retention.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireRetentionReadLock(symState); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("AcquireRetentionReadLock with symlink retention.lock err = %v, want symlink error", err)
	}
	if _, _, err := TryAcquireRetentionWriteLock(symState); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("TryAcquireRetentionWriteLock with symlink retention.lock err = %v, want symlink error", err)
	}
}
