package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/memguard"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

func enoughMem() ([]byte, error) {
	return []byte("MemAvailable: 8388608 kB\n"), nil
}

func TestBuildPiArgv(t *testing.T) {
	t.Parallel()

	role := config.RoleConfig{
		Backend:  "pi",
		Provider: "example",
		Model:    "example-model",
		Effort:   "medium",
		Tools:    []string{"read", "grep"},
	}
	got := BuildPiArgv(role, "/tmp/session.jsonl", "summarize changes")
	want := []string{
		"pi", "--mode", "json", "-p",
		"--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-context-files", "--no-approve",
		"--provider", "example", "--model", "example-model", "--thinking", "medium",
		"--tools", "read,grep", "--session", "/tmp/session.jsonl",
		"summarize changes",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildPiArgv() = %#v, want %#v", got, want)
	}

	gotDash := BuildPiArgv(config.RoleConfig{Backend: "pi"}, "/tmp/s.jsonl", "--evil")
	if gotDash[len(gotDash)-2] != "--" || gotDash[len(gotDash)-1] != "--evil" {
		t.Fatalf("leading dash prompt not guarded: %#v", gotDash)
	}
}

func TestStreamReducerMultiMiBAndOversizedLine(t *testing.T) {
	t.Parallel()

	var spill bytes.Buffer
	r := NewStreamReducer(ReducerOptions{
		MaxLineBytes:   65536,
		MaxOutputBytes: 32,
		Spill:          &spill,
		MaxSpillBytes:  1024,
	})

	oversized := append(bytes.Repeat([]byte("a"), 128<<10), '\n')
	if _, err := r.Write(oversized); err != nil {
		t.Fatalf("Write oversized error = %v", err)
	}
	line := `{"type":"tool_execution_start","toolName":"read"}` + "\n"
	for range 45000 {
		if _, err := r.Write([]byte(line)); err != nil {
			t.Fatalf("Write loop error = %v", err)
		}
	}
	final := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"héllo wörld 🌍 repeated text beyond cap"}],"usage":{"input":10,"output":20,"cacheRead":3,"cacheWrite":4,"totalTokens":37}}}` + "\n"
	if _, err := r.Write([]byte(final)); err != nil {
		t.Fatalf("Write final error = %v", err)
	}
	r.Finish()

	sum := r.Summary()
	if sum.Bytes <= 2<<20 {
		t.Fatalf("expected >2 MiB processed, got %d", sum.Bytes)
	}
	if sum.OversizedLines != 1 {
		t.Fatalf("OversizedLines = %d, want 1", sum.OversizedLines)
	}
	if sum.LastTool != "read" {
		t.Fatalf("LastTool = %q, want read", sum.LastTool)
	}
	if sum.Turns != 1 {
		t.Fatalf("Turns = %d, want 1", sum.Turns)
	}
	if sum.Usage != (Usage{Input: 10, Output: 20, CacheRead: 3, CacheWrite: 4, TotalTokens: 37}) {
		t.Fatalf("unexpected Usage: %+v", sum.Usage)
	}
	if !sum.ReplyTruncated || len(sum.FinalReply) > 32 || !utf8.ValidString(sum.FinalReply) {
		t.Fatalf("unexpected FinalReply truncation: len=%d valid=%t trunc=%t val=%q",
			len(sum.FinalReply), utf8.ValidString(sum.FinalReply), sum.ReplyTruncated, sum.FinalReply)
	}
	if !sum.SpillTruncated || sum.SpillBytes != 1024 || spill.Len() != 1024 {
		t.Fatalf("unexpected spill state: bytes=%d len=%d trunc=%t", sum.SpillBytes, spill.Len(), sum.SpillTruncated)
	}

	plain := NewStreamReducer(ReducerOptions{MaxLineBytes: 1024, MaxOutputBytes: 5})
	if _, err := plain.Write([]byte("abcd🌍\n")); err != nil {
		t.Fatalf("Write plain utf8 error = %v", err)
	}
	plain.Finish()
	ps := plain.Summary()
	if !ps.ReplyTruncated || ps.FinalReply != "abcd" || !utf8.ValidString(ps.FinalReply) {
		t.Fatalf("plain utf8 truncation = %+v, want abcd (truncated)", ps)
	}
}

func TestManagerEndToEndAndContinue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	stateDir := t.TempDir()
	workDir := t.TempDir()
	script := filepath.Join(t.TempDir(), "worker.sh")
	body := `#!/bin/sh
set -eu
sess="$1"
if [ -f "$sess" ]; then
  echo '{"type":"tool_execution_start","toolName":"resume_check"}'
  printf 'resumed\n' >> "$sess"
  echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"continued ok"}],"usage":{"input":5,"output":6,"totalTokens":11}}}'
  exit 0
fi
printf 'started:%s\n' "${NODE_OPTIONS:-}" > "$sess"
echo '{"type":"tool_execution_start","toolName":"grep"}'
echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"first done"}],"usage":{"input":12,"output":8,"cache_read":2,"cache_write":1,"total_tokens":23}}}'
echo '{"type":"turn_end"}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write worker script: %v", err)
	}

	cfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  1000,
		StateDir:       stateDir,
		Roles: map[string]config.RoleConfig{
			"scout": {
				Backend:   "command",
				Command:   []string{script},
				Readonly:  true,
				MaxHeapMB: 384,
				TimeoutS:  10,
			},
		},
	}

	var capturedSession string
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			capturedSession = spec.SessionPath
			spec.Argv = append(spec.Argv, spec.SessionPath)
			return spec, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	first, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir})
	if err != nil {
		t.Fatalf("RunSync first error = %v", err)
	}
	if first.State != StateCompleted || first.ExitState != procgroup.ExitProven || first.ExitCode != 0 {
		t.Fatalf("unexpected first snapshot: %+v", first)
	}
	if first.Turns != 1 || first.LastTool != "grep" || first.FinalReply != "first done" {
		t.Fatalf("unexpected first summary: %+v", first)
	}
	if first.Usage != (Usage{Input: 12, Output: 8, CacheRead: 2, CacheWrite: 1, TotalTokens: 23}) {
		t.Fatalf("unexpected first usage: %+v", first.Usage)
	}
	if first.ChangedPaths == nil {
		t.Fatal("ChangedPaths must be non-nil")
	}
	sessBytes, err := os.ReadFile(capturedSession)
	if err != nil {
		t.Fatalf("read session.jsonl: %v", err)
	}
	if !strings.Contains(string(sessBytes), "--max-old-space-size=384") {
		t.Fatalf("expected NODE_OPTIONS heap cap in session, got %q", string(sessBytes))
	}

	// Verify fresh Manager reads persisted metadata and continues cleanly.
	mgr2, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			spec.Argv = append(spec.Argv, spec.SessionPath)
			return spec, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager 2 error = %v", err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })

	loaded, err := mgr2.Status(first.RunID)
	if err != nil || loaded.RunID != first.RunID {
		t.Fatalf("Status() = %+v, err=%v", loaded, err)
	}
	second, err := mgr2.Continue(context.Background(), ContinueRequest{ParentRunID: first.RunID})
	if err != nil {
		t.Fatalf("Continue() error = %v", err)
	}
	second, err = mgr2.Wait(context.Background(), second.RunID)
	if err != nil {
		t.Fatalf("Wait(second) error = %v", err)
	}
	if second.State != StateCompleted || second.ParentRunID != first.RunID ||
		second.LastTool != "resume_check" || second.FinalReply != "continued ok" {
		t.Fatalf("unexpected continued snapshot: %+v", second)
	}
	childSess, err := os.ReadFile(second.SessionPath)
	if err != nil {
		t.Fatalf("read child session: %v", err)
	}
	if !strings.Contains(string(childSess), "started:") || !strings.Contains(string(childSess), "resumed") {
		t.Fatalf("child session missing copied history: %q", string(childSess))
	}
}

func TestManagerConcurrencyAndMemRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	workDir := t.TempDir()
	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 1024,
		MaxOutputBytes: 4096,
		GracePeriodMS:  300,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"sleeper": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "sleep 2"},
				MaxHeapMB: 256,
				TimeoutS:  10,
			},
		},
	}

	lowMgr, err := NewManager(Options{
		Config: cfg,
		Guard: &memguard.Guard{
			MinAvailableMB: 1024,
			ReadMeminfo:    func() ([]byte, error) { return []byte("MemAvailable: 524288 kB\n"), nil },
		},
	})
	if err != nil {
		t.Fatalf("NewManager low error = %v", err)
	}
	if _, err := lowMgr.Spawn(context.Background(), SpawnRequest{Role: "sleeper", Workdir: workDir}); !errors.Is(err, memguard.ErrInsufficientMemory) {
		t.Fatalf("expected ErrInsufficientMemory, got %v", err)
	}

	var wrapCalls int
	var wrapMu sync.Mutex
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 1024, ReadMeminfo: enoughMem},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			wrapMu.Lock()
			wrapCalls++
			wrapMu.Unlock()
			return spec, nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager error = %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	started := make(chan JobSnapshot, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "sleeper", Workdir: workDir})
			if err != nil {
				errs <- err
				return
			}
			started <- snap
		}()
	}
	wg.Wait()
	close(errs)
	close(started)

	if len(started) != 1 {
		t.Fatalf("expected exactly 1 admitted run, got %d", len(started))
	}
	wrapMu.Lock()
	gotWrapCalls := wrapCalls
	wrapMu.Unlock()
	if gotWrapCalls != 1 {
		t.Fatalf("WrapCommand called %d times, want 1", gotWrapCalls)
	}
	runs, err := mgr.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("List() returned %d runs (phantom orphan?), want 1: %+v", len(runs), runs)
	}
	for err := range errs {
		if !errors.Is(err, ErrMaxConcurrent) {
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	first := <-started
	if _, err := mgr.Continue(context.Background(), ContinueRequest{ParentRunID: first.RunID}); !errors.Is(err, ErrRunNotResumable) {
		t.Fatalf("expected ErrRunNotResumable while running, got %v", err)
	}
	stopped, err := mgr.Stop(first.RunID)
	if err != nil || stopped.State != StateStopped || stopped.ExitState != procgroup.ExitProven {
		t.Fatalf("unexpected stopped snapshot: %+v err=%v", stopped, err)
	}
}

func TestManagerStopReapsChildAndGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	pidFile := filepath.Join(t.TempDir(), "grand.pid")
	workDir := t.TempDir()
	cfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  250,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"tree": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", fmt.Sprintf(`(trap '' TERM; echo $$ >"%s.new"; mv "%s.new" "%s"; exec sleep 60) & wait`, pidFile, pidFile, pidFile)},
				MaxHeapMB: 128,
				TimeoutS:  30,
			},
		},
	}

	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatalf("NewManager error = %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "tree", Workdir: workDir})
	if err != nil {
		t.Fatalf("Spawn error = %v", err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(pidFile); err == nil {
			break
		}
	}
	stopped, err := mgr.Stop(snap.RunID)
	if err != nil || stopped.State != StateStopped || stopped.ExitState != procgroup.ExitProven {
		t.Fatalf("Stop() = %+v err=%v", stopped, err)
	}
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatalf("parse grandchild pid: %v", err)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		if runtime.GOOS == "linux" {
			if stat, readErr := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); readErr == nil {
				if idx := bytes.LastIndexByte(stat, ')'); idx >= 0 && idx+2 < len(stat) && stat[idx+2] == 'Z' {
					return
				}
			}
		}
		t.Fatalf("grandchild pid %d still alive: kill(0)=%v", pid, err)
	}
}

func TestManagerObserveGitChangedPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	t.Parallel()

	repo := t.TempDir()
	home := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "HOME="+home)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = repo
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "preexisting.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("init")
	runGit("add", "base.txt")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")

	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  1000,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"writer": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "printf 'new\\n' > created.txt"},
				MaxHeapMB: 128,
				TimeoutS:  10,
			},
		},
	}
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatalf("NewManager error = %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "writer", Workdir: repo})
	if err != nil {
		t.Fatalf("RunSync error = %v", err)
	}
	if !snap.GitRepo {
		t.Fatal("expected GitRepo == true")
	}
	if !reflect.DeepEqual(snap.ChangedPaths, []string{"created.txt"}) {
		t.Fatalf("ChangedPaths = %#v, want []string{\"created.txt\"}", snap.ChangedPaths)
	}
}

func TestObserveWorkspaceDisablesUntrustedGitCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	t.Parallel()

	repo := t.TempDir()
	home := t.TempDir()
	markerDir := t.TempDir()
	fsMarker := filepath.Join(markerDir, "fsmonitor-ran")
	diffMarker := filepath.Join(markerDir, "diff-ran")
	fsHook := filepath.Join(markerDir, "fsmonitor.sh")
	diffHook := filepath.Join(markerDir, "diff.sh")
	if err := os.WriteFile(fsHook, []byte("#!/bin/sh\ntouch "+fsMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(diffHook, []byte("#!/bin/sh\ntouch "+diffMarker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "HOME="+home)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = repo
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("init")
	runGit("add", "tracked.txt")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
	runGit("config", "core.fsmonitor", fsHook)
	runGit("config", "diff.external", diffHook)
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	obs := ObserveWorkspace(context.Background(), repo)
	if !obs.GitRepo || !reflect.DeepEqual(obs.ChangedPaths, []string{"tracked.txt"}) || obs.ObservationError != "" {
		t.Fatalf("unexpected ObserveWorkspace result: %+v", obs)
	}
	for _, marker := range []string{fsMarker, diffMarker} {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("untrusted git command ran (marker %s stat err=%v)", marker, err)
		}
	}
}

func TestManagerInvalidUTF8PersistsAndResumes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 128,
		GracePeriodMS:  1000,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"raw": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", `printf 'ok\377\376end\n'`},
				MaxHeapMB: 64,
				TimeoutS:  10,
			},
		},
	}
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	first, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "raw", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("RunSync error = %v", err)
	}
	if first.State != StateCompleted || !utf8.ValidString(first.FinalReply) || !strings.Contains(first.FinalReply, "\uFFFD") {
		t.Fatalf("unexpected snapshot: %+v", first)
	}
	loaded, err := mgr.Status(first.RunID)
	if err != nil || loaded.State != StateCompleted || !utf8.ValidString(loaded.FinalReply) {
		t.Fatalf("Status() = %+v err=%v", loaded, err)
	}
	cont, err := mgr.Continue(context.Background(), ContinueRequest{ParentRunID: first.RunID})
	if err != nil {
		t.Fatalf("Continue() error = %v", err)
	}
	cont, err = mgr.Wait(context.Background(), cont.RunID)
	if err != nil || cont.State != StateCompleted {
		t.Fatalf("Wait(cont) = %+v err=%v", cont, err)
	}
}

func TestManagerMetaWriteFailureSurfacesError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 1024,
		GracePeriodMS:  1000,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"ok": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "true"},
				MaxHeapMB: 64,
				TimeoutS:  10,
			},
		},
	}
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			return spec, func() error {
				metaPath := filepath.Join(spec.RunDir, "meta.json")
				if err := os.Remove(metaPath); err != nil {
					return err
				}
				// Replacing meta.json with a directory makes os.Rename fail even as root.
				return os.Mkdir(metaPath, 0o700)
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "persist metadata") {
		t.Fatalf("RunSync error = %v, want persist metadata error", err)
	}
	if !strings.Contains(snap.Error, "persist metadata") {
		t.Fatalf("snap.Error = %q, want persist metadata error", snap.Error)
	}
	statusSnap, statusErr := mgr.Status(snap.RunID)
	if statusErr != nil || !strings.Contains(statusSnap.Error, "persist metadata") {
		t.Fatalf("Status() = %+v err=%v, want persist metadata in Error", statusSnap, statusErr)
	}
}

func TestManagerPostRunGitRemovalSurfacesObservationError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
	t.Parallel()

	repo := t.TempDir()
	home := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "HOME="+home)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command(gitPath, args...)
		cmd.Dir = repo
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("init")
	runGit("add", "file.txt")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")

	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 1024,
		GracePeriodMS:  1000,
		StateDir:       t.TempDir(),
		Roles: map[string]config.RoleConfig{
			"rmgit": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "rm -rf .git"},
				MaxHeapMB: 64,
				TimeoutS:  10,
			},
		},
	}
	mgr, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "rmgit", Workdir: repo})
	if err != nil {
		t.Fatalf("RunSync error = %v", err)
	}
	if !snap.GitRepo || snap.ObservationError == "" {
		t.Fatalf("expected GitRepo=true and non-empty ObservationError, got %+v", snap)
	}
}

func TestManagerStopStaleDiskRunAndWrapCleanupOnError(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	staleID := "0123456789abcdef01234567"
	staleDir := filepath.Join(stateDir, "runs", staleID)
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	staleSnap := JobSnapshot{
		RunID:        staleID,
		Role:         "worker",
		Backend:      "command",
		Workdir:      t.TempDir(),
		State:        StateRunning,
		ExitCode:     -1,
		ExitState:    procgroup.ExitUnproven,
		ChangedPaths: []string{},
		StartedAt:    time.Now().UTC(),
	}
	if err := writeMetaAtomic(filepath.Join(staleDir, "meta.json"), staleSnap); err != nil {
		t.Fatal(err)
	}

	cleaned := false
	mgr, err := NewManager(Options{
		Config: config.Config{
			MaxConcurrent:  1,
			MinAvailableMB: 64,
			MaxOutputBytes: 1024,
			GracePeriodMS:  500,
			StateDir:       stateDir,
			Roles: map[string]config.RoleConfig{
				"worker": {Backend: "command", Command: []string{"/bin/true"}, MaxHeapMB: 64, TimeoutS: 10},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			return spec, func() error {
				cleaned = true
				return nil
			}, errors.New("wrap boom")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if _, err := mgr.Stop(staleID); !errors.Is(err, ErrRunNotLive) {
		t.Fatalf("Stop(stale running) error = %v, want ErrRunNotLive", err)
	}
	if _, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "worker", Workdir: t.TempDir()}); err == nil || !cleaned {
		t.Fatalf("Spawn with failing WrapCommand: err=%v cleaned=%t", err, cleaned)
	}
}

func FuzzStreamReducer(f *testing.F) {
	f.Add([]byte(`{"type":"message_end","message":{"role":"assistant","content":"hi"}}` + "\n"))
	f.Add([]byte(`{"type":"tool_execution_start","tool":"grep"}` + "\n"))
	f.Add([]byte("plain text line\n"))
	f.Add(bytes.Repeat([]byte("z"), 70000))
	f.Add([]byte{0xff, 0xfe, '{', '\n'})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := NewStreamReducer(ReducerOptions{
			MaxLineBytes:   1024,
			MaxOutputBytes: 128,
			MaxSpillBytes:  256,
		})
		mid := len(data) / 2
		if _, err := r.Write(data[:mid]); err != nil {
			t.Fatalf("Write first half: %v", err)
		}
		if _, err := r.Write(data[mid:]); err != nil {
			t.Fatalf("Write second half: %v", err)
		}
		r.Finish()
		sum := r.Summary()
		if sum.Bytes != int64(len(data)) {
			t.Fatalf("Bytes = %d, want %d", sum.Bytes, len(data))
		}
		if sum.Lines < 0 {
			t.Fatalf("negative Lines: %d", sum.Lines)
		}
		if len(sum.FinalReply) > 128 {
			t.Fatalf("FinalReply exceeded cap: %d", len(sum.FinalReply))
		}
	})
}
