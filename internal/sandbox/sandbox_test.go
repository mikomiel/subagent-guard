package sandbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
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
		"HOME=/unexpected",
		"NODE_OPTIONS=--require /tmp/untrusted.js",
	}

	// Readonly scout: RO workspace, no network, merged-/usr symlinks, secret stripped.
	scoutPlan, err := p.Plan(PlanRequest{
		Sandbox: config.SandboxConfig{
			Enabled:      true,
			Fallback:     "fail",
			AllowNetwork: false,
			EnvAllowlist: []string{"ALLOWED_FLAG", "HOME", "NODE_OPTIONS"},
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
		WorkerArgv: []string{"pi", "--mode", "json", "--session", filepath.Join(childDir, "session.jsonl"), "inspect"},
		HostEnv:    hostEnv,
	})
	if err != nil {
		t.Fatalf("scout Plan() error = %v", err)
	}
	if !containsSeq(scoutPlan.Argv, "--die-with-parent", "--new-session", "--unshare-all", "--cap-drop", "ALL", "--clearenv") {
		t.Fatalf("missing isolation flags: %v", scoutPlan.Argv)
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
		!containsSeq(scoutPlan.Argv, "--setenv", "NODE_OPTIONS", "--max-old-space-size=384") ||
		!containsSeq(scoutPlan.Argv, "--setenv", "ALLOWED_FLAG", "1") {
		t.Fatalf("unexpected setenv allowlist: %v", scoutPlan.Argv)
	}
	if slices.Contains(scoutPlan.Argv, "SECRET_TOKEN") || slices.Contains(scoutPlan.Argv, "xyz") || slices.Contains(scoutPlan.Argv, "/tmp/untrusted.js") {
		t.Fatalf("secret or untrusted NODE_OPTIONS leaked into argv: %v", scoutPlan.Argv)
	}
	if !containsSeq(scoutPlan.Argv, "--session", ContainerSessionPath) {
		t.Fatalf("pi --session was not rewritten: %v", scoutPlan.Argv)
	}
	if !containsSeq(scoutPlan.Argv, "--ro-bind", stageDir, ContainerAgentDir) ||
		!containsSeq(scoutPlan.Argv, "--bind", childDir, ContainerRunDir) {
		t.Fatalf("missing isolated stage/child binds: %v", scoutPlan.Argv)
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
	stateDir := t.TempDir()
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
	// Hold keeps the lock reserved even if Release is called.
	w1.Hold()
	if err := w1.Release(); err != nil {
		t.Fatalf("Release after Hold error = %v", err)
	}
	if _, err := locker.Acquire(stateDir, realWork, false); !errors.Is(err, ErrWriterLockHeld) {
		t.Fatalf("held writer lock did not block next writer: %v", err)
	}
	if err := locker.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// After Close, a new writer acquires cleanly.
	w2, err := locker.Acquire(stateDir, realWork, false)
	if err != nil {
		t.Fatalf("post-Close Acquire() error = %v", err)
	}
	if err := w2.Release(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(GitPaths{}.ExternalROPaths(realWork), []string{}) {
		t.Fatal("expected empty external RO paths")
	}
}
