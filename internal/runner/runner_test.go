package runner

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/hooks"
	"github.com/mikomiel/subagent-guard/internal/memguard"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
	"github.com/mikomiel/subagent-guard/internal/sandbox"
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

	gotCustom := BuildPiArgv(config.RoleConfig{Backend: "pi", Binary: "/usr/local/share/pi/bin/pi"}, "/tmp/s.jsonl", "hi")
	if gotCustom[0] != "/usr/local/share/pi/bin/pi" {
		t.Fatalf("BuildPiArgv custom binary = %q, want /usr/local/share/pi/bin/pi", gotCustom[0])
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

	stateDir := filepath.Join(t.TempDir(), "state")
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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

func initTestGitRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not in PATH")
	}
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
	runGit("init")
	return repo, runGit
}

func TestDiffWorkspaceDetectsFurtherEditsToDirtyFiles(t *testing.T) {
	t.Parallel()

	t.Run("same-length edit to already-dirty tracked file", func(t *testing.T) {
		t.Parallel()
		repo, runGit := initTestGitRepo(t)
		example := filepath.Join(repo, "example.txt")
		if err := os.WriteFile(example, []byte("base01\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "example.txt")
		runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")

		if err := os.WriteFile(example, []byte("dirty1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := ObserveWorkspace(context.Background(), repo)
		if err := os.WriteFile(example, []byte("dirty2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		after := ObserveWorkspace(context.Background(), repo)
		diff := DiffWorkspace(before, after)

		if !diff.GitRepo || diff.ObservationError != "" {
			t.Fatalf("unexpected diff metadata: %+v", diff)
		}
		if diff.DiffStat == "" {
			t.Fatalf("expected non-empty DiffStat, got %+v", diff)
		}
		if !reflect.DeepEqual(diff.ChangedPaths, []string{"example.txt"}) {
			t.Fatalf("ChangedPaths = %#v, want []string{\"example.txt\"} (DiffStat=%q)", diff.ChangedPaths, diff.DiffStat)
		}
		rawJSON, err := json.Marshal(diff)
		if err != nil {
			t.Fatalf("json.Marshal(diff): %v", err)
		}
		if strings.Contains(string(rawJSON), "fingerprint") {
			t.Fatalf("WorkspaceDiff JSON leaked fingerprints: %s", string(rawJSON))
		}
	})

	t.Run("tracks dirty edits staging reverts and excludes unchanged dirty files", func(t *testing.T) {
		t.Parallel()
		repo, runGit := initTestGitRepo(t)
		files := map[string]string{
			"example.txt":         "base01\n",
			"unchanged-dirty.txt": "keep-a\n",
			"stage-me.txt":        "stage1\n",
			"revert-me.txt":       "rev-v1\n",
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		runGit("add", ".")
		runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")

		dirtyBefore := map[string]string{
			"example.txt":             "dirty1\n",
			"unchanged-dirty.txt":     "keep-b\n",
			"unchanged-untracked.txt": "stay\n",
			"dirty-untracked.txt":     "ut1\n",
			"stage-me.txt":            "stage2\n",
			"revert-me.txt":           "rev-v2\n",
		}
		for name, body := range dirtyBefore {
			if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		before := ObserveWorkspace(context.Background(), repo)
		if before.ObservationError != "" {
			t.Fatalf("before ObservationError = %q", before.ObservationError)
		}

		if err := os.WriteFile(filepath.Join(repo, "example.txt"), []byte("dirty2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "dirty-untracked.txt"), []byte("ut2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "new-untracked.txt"), []byte("new\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "new-staged.txt"), []byte("staged\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "stage-me.txt", "new-staged.txt")
		runGit("checkout", "--", "revert-me.txt")

		after := ObserveWorkspace(context.Background(), repo)
		diff := DiffWorkspace(before, after)
		want := []string{
			"dirty-untracked.txt",
			"example.txt",
			"new-staged.txt",
			"new-untracked.txt",
			"revert-me.txt",
			"stage-me.txt",
		}
		if !diff.GitRepo || diff.ObservationError != "" {
			t.Fatalf("unexpected diff metadata: %+v", diff)
		}
		if !reflect.DeepEqual(diff.ChangedPaths, want) {
			t.Fatalf("ChangedPaths = %#v, want %#v", diff.ChangedPaths, want)
		}
	})

	t.Run("subdirectory workdir mode change and fallback", func(t *testing.T) {
		t.Parallel()
		repo, runGit := initTestGitRepo(t)
		sub := filepath.Join(repo, "sub", "dir")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		inside := filepath.Join(sub, "inside.txt")
		outside := filepath.Join(repo, "outside.txt")
		modeFile := filepath.Join(repo, "mode.sh")
		if err := os.WriteFile(inside, []byte("in-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, []byte("out-1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(modeFile, []byte("#!/bin/sh\necho ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".")
		runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")

		if err := os.WriteFile(inside, []byte("in-v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, []byte("out-2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := ObserveWorkspace(context.Background(), sub)

		if err := os.WriteFile(inside, []byte("in-v3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, []byte("out-3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(modeFile, 0o755); err != nil {
			t.Fatal(err)
		}
		after := ObserveWorkspace(context.Background(), sub)
		diff := DiffWorkspace(before, after)
		want := []string{"mode.sh", "outside.txt", "sub/dir/inside.txt"}
		if !diff.GitRepo || diff.ObservationError != "" || !reflect.DeepEqual(diff.ChangedPaths, want) {
			t.Fatalf("subdir diff = %+v, want paths %#v", diff, want)
		}

		// Direct struct construction without fingerprints preserves path-set fallback.
		fb := DiffWorkspace(
			WorkspaceDiff{GitRepo: true, ChangedPaths: []string{"a.txt"}},
			WorkspaceDiff{GitRepo: true, ChangedPaths: []string{"a.txt", "b.txt"}},
		)
		if !reflect.DeepEqual(fb.ChangedPaths, []string{"b.txt"}) {
			t.Fatalf("fallback ChangedPaths = %#v, want []string{\"b.txt\"}", fb.ChangedPaths)
		}
	})

	t.Run("unborn HEAD staged and unstaged changes", func(t *testing.T) {
		t.Parallel()
		repo, runGit := initTestGitRepo(t)
		staged := filepath.Join(repo, "staged.txt")
		untracked := filepath.Join(repo, "untracked.txt")
		if err := os.WriteFile(staged, []byte("s-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(untracked, []byte("u-v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "staged.txt")

		before := ObserveWorkspace(context.Background(), repo)
		if !before.GitRepo || before.ObservationError != "" {
			t.Fatalf("unborn before = %+v", before)
		}

		if err := os.WriteFile(staged, []byte("s-v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", "staged.txt")
		if err := os.WriteFile(untracked, []byte("u-v2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		after := ObserveWorkspace(context.Background(), repo)
		diff := DiffWorkspace(before, after)
		want := []string{"staged.txt", "untracked.txt"}
		if !diff.GitRepo || diff.ObservationError != "" || !reflect.DeepEqual(diff.ChangedPaths, want) {
			t.Fatalf("unborn diff = %+v, want paths %#v", diff, want)
		}
	})

	t.Run("symlinks special files untrusted textconv and sparse budget", func(t *testing.T) {
		t.Parallel()
		repo, runGit := initTestGitRepo(t)
		extDir := t.TempDir()
		extFile := filepath.Join(extDir, "outside.txt")
		if err := os.WriteFile(extFile, []byte("ext-1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(extDir, "textconv-ran")
		textconvHook := filepath.Join(extDir, "textconv.sh")
		if err := os.WriteFile(textconvHook, []byte("#!/bin/sh\ntouch "+marker+"\ncat \"$1\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt diff=evil\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "old.txt"), []byte("move-1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/workspace/example/missing-a", filepath.Join(repo, "dangling")); err != nil {
			t.Fatal(err)
		}
		runGit("add", ".gitattributes", "old.txt", "dangling")
		runGit("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-m", "init")
		runGit("config", "diff.evil.textconv", textconvHook)
		runGit("config", "diff.renames", "true")

		if err := os.Symlink(extFile, filepath.Join(repo, "extlink")); err != nil {
			t.Fatal(err)
		}
		runGit("mv", "old.txt", "new.txt")
		if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("move-2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(repo, "pipe.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		before := ObserveWorkspace(context.Background(), repo)
		if before.ObservationError != "" {
			t.Fatalf("before ObservationError = %q", before.ObservationError)
		}
		// Modifying an external symlink target must not be followed or reported.
		if err := os.WriteFile(extFile, []byte("ext-2-longer\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("move-3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(repo, "dangling")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/workspace/example/missing-b", filepath.Join(repo, "dangling")); err != nil {
			t.Fatal(err)
		}
		after := ObserveWorkspace(context.Background(), repo)
		diff := DiffWorkspace(before, after)
		want := []string{"dangling", "new.txt"}
		if !diff.GitRepo || diff.ObservationError != "" || !reflect.DeepEqual(diff.ChangedPaths, want) {
			t.Fatalf("symlink/rename diff = %+v, want paths %#v", diff, want)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("untrusted textconv ran (marker err=%v)", err)
		}

		// Sparse file exceeding per-file byte cap uses bounded head+metadata fallback.
		sparse := filepath.Join(repo, "big.bin")
		f, err := os.Create(sparse)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("head-1")); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Truncate(9 << 20); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		bigBefore := ObserveWorkspace(context.Background(), repo)
		if bigBefore.ObservationError == "" {
			t.Fatal("expected ObservationError noting fingerprint byte budget exceeded")
		}
		f, err = os.OpenFile(sparse, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("head-2"), 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		bigAfter := ObserveWorkspace(context.Background(), repo)
		bigDiff := DiffWorkspace(bigBefore, bigAfter)
		if !slices.Contains(bigDiff.ChangedPaths, "big.bin") {
			t.Fatalf("expected big.bin in ChangedPaths, got %+v", bigDiff)
		}
	})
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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
		StateDir:       filepath.Join(t.TempDir(), "state"),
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

	stateDir := filepath.Join(t.TempDir(), "state")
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

type fakeFSInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeFSInfo) Name() string       { return f.name }
func (f fakeFSInfo) Size() int64        { return 0 }
func (f fakeFSInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFSInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFSInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFSInfo) Sys() any           { return nil }

func TestManagerSandboxCgroupOrderingAndWriterLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	// 1. Sandbox enabled + cgroup_memory_max: systemd-run must wrap bwrap on the outside.
	fakePlanner := &sandbox.Planner{
		TargetOS: "linux",
		LookPath: func(name string) (string, error) {
			if name == "bwrap" {
				return "/usr/bin/bwrap", nil
			}
			return "", errors.New("missing")
		},
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/usr" {
				return fakeFSInfo{name: "usr", mode: fs.ModeDir | 0o755}, nil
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

	var capturedArgv []string
	var capturedEnv []string
	var stageDirSeen string
	cfg := config.Config{
		MaxConcurrent:   2,
		MinAvailableMB:  64,
		MaxOutputBytes:  4096,
		GracePeriodMS:   500,
		StateDir:        filepath.Join(t.TempDir(), "state"),
		CgroupMemoryMax: true,
		Sandbox: config.SandboxConfig{
			Enabled:      true,
			Fallback:     "fail",
			AllowNetwork: false,
			EnvAllowlist: []string{"TEST_CGROUP_ALLOW"},
		},
		Roles: map[string]config.RoleConfig{
			"writer": {Backend: "command", Command: []string{"/bin/true"}, Readonly: false, MaxHeapMB: 256, TimeoutS: 10},
		},
	}
	mgr, err := NewManager(Options{
		Config:         cfg,
		Guard:          &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		SandboxPlanner: fakePlanner,
		BaseEnv: map[string]string{
			"TEST_CGROUP_ALLOW": "cgroup-allow-val",
			"TEST_CGROUP_DROP":  "cgroup-drop-val",
		},
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			capturedArgv = slices.Clone(spec.Argv)
			capturedEnv = slices.Clone(spec.Env)
			stageDirSeen = filepath.Join(spec.RunDir, "stage")
			// Replace outer argv so unit test never runs real bwrap or systemd-run.
			spec.Argv = []string{"/bin/sh", "-c", "true"}
			return spec, nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "writer", Workdir: t.TempDir()})
	if err != nil || snap.State != StateCompleted {
		t.Fatalf("RunSync error=%v snap=%+v", err, snap)
	}
	if len(capturedArgv) == 0 || capturedArgv[0] != "systemd-run" || !slices.Contains(capturedArgv, "--scope") || !slices.Contains(capturedArgv, "/usr/bin/bwrap") {
		t.Fatalf("expected systemd-run --scope wrapping /usr/bin/bwrap, got %v", capturedArgv)
	}
	for _, forbidden := range []string{"--clearenv", "TEST_CGROUP_ALLOW", "cgroup-allow-val"} {
		if slices.Contains(capturedArgv, forbidden) {
			t.Fatalf("unexpected %q in cgroup+bwrap argv: %v", forbidden, capturedArgv)
		}
	}
	for _, wantEnv := range []string{
		"TEST_CGROUP_ALLOW=cgroup-allow-val",
		"HOME=" + sandbox.ContainerHome,
		"TMPDIR=/tmp",
	} {
		if !slices.Contains(capturedEnv, wantEnv) {
			t.Fatalf("missing %q in cgroup+bwrap env: %v", wantEnv, capturedEnv)
		}
	}
	if slices.Contains(capturedEnv, "TEST_CGROUP_DROP=cgroup-drop-val") {
		t.Fatalf("unlisted env leaked into cgroup+bwrap env: %v", capturedEnv)
	}
	if !snap.Sandbox.Enabled || snap.Sandbox.Confinement != "bwrap" || snap.Sandbox.AllowNetwork {
		t.Fatalf("unexpected Sandbox diag: %+v", snap.Sandbox)
	}
	if _, err := os.Stat(stageDirSeen); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage dir not cleaned after exit: %v", err)
	}

	// 2. Writer exclusion enforced even when sandbox.enabled == false.
	workDir := t.TempDir()
	mgrNoSB, err := NewManager(Options{
		Config: config.Config{
			MaxConcurrent:  3,
			MinAvailableMB: 64,
			MaxOutputBytes: 4096,
			GracePeriodMS:  500,
			StateDir:       filepath.Join(t.TempDir(), "state"),
			Roles: map[string]config.RoleConfig{
				"writer": {Backend: "command", Command: []string{"/bin/sh", "-c", "sleep 2"}, Readonly: false, MaxHeapMB: 128, TimeoutS: 10},
				"scout":  {Backend: "command", Command: []string{"/bin/sh", "-c", "true"}, Readonly: true, MaxHeapMB: 128, TimeoutS: 10},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgrNoSB.Close() })

	w1, err := mgrNoSB.Spawn(context.Background(), SpawnRequest{Role: "writer", Workdir: workDir})
	if err != nil {
		t.Fatalf("first writer Spawn error = %v", err)
	}
	if _, err := mgrNoSB.Spawn(context.Background(), SpawnRequest{Role: "writer", Workdir: workDir}); !errors.Is(err, sandbox.ErrWriterLockHeld) {
		t.Fatalf("second writer Spawn error = %v, want ErrWriterLockHeld", err)
	}
	if scout, err := mgrNoSB.RunSync(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir}); err != nil || scout.State != StateCompleted {
		t.Fatalf("concurrent scout failed: err=%v snap=%+v", err, scout)
	}
	if _, err := mgrNoSB.Stop(w1.RunID); err != nil {
		t.Fatalf("Stop(w1) error = %v", err)
	}
}

func TestManagerHooksAndUnprovenExitHold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	workDir := t.TempDir()
	hookDir := t.TempDir()
	denyHook := filepath.Join(hookDir, "deny.sh")
	postOK := filepath.Join(hookDir, "post-ok.sh")
	postFail := filepath.Join(hookDir, "post-fail.sh")
	postDump := filepath.Join(hookDir, "post.json")
	if err := os.WriteFile(denyHook, []byte("#!/bin/sh\necho blocked >&2\nexit 23\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(postOK, []byte("#!/bin/sh\ncat > \""+postDump+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(postFail, []byte("#!/bin/sh\necho bad-post >&2\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// pre_start deny prevents launch and cleans up run dir + lock.
	denyState := filepath.Join(t.TempDir(), "state")
	denyMgr, err := NewManager(Options{
		Config: config.Config{
			MaxConcurrent:  1,
			MinAvailableMB: 64,
			MaxOutputBytes: 1024,
			GracePeriodMS:  500,
			StateDir:       denyState,
			Hooks:          config.HooksConfig{PreStart: denyHook, TimeoutS: 5},
			Roles: map[string]config.RoleConfig{
				"w": {Backend: "command", Command: []string{"/bin/sh", "-c", "touch should-not-exist"}, Readonly: false, MaxHeapMB: 64, TimeoutS: 10},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = denyMgr.Close() })
	if _, err := denyMgr.Spawn(context.Background(), SpawnRequest{Role: "w", Workdir: workDir}); !errors.Is(err, hooks.ErrHookFailed) {
		t.Fatalf("expected ErrHookFailed on pre_start deny, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "should-not-exist")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("worker ran despite pre_start denial")
	}
	if runs, _ := denyMgr.List(); len(runs) != 0 {
		t.Fatalf("expected 0 persisted runs after pre_start deny, got %+v", runs)
	}

	// post_exit failure forces StateFailed and TeardownHeld.
	failMgr, err := NewManager(Options{
		Config: config.Config{
			MaxConcurrent:  1,
			MinAvailableMB: 64,
			MaxOutputBytes: 1024,
			GracePeriodMS:  500,
			StateDir:       filepath.Join(t.TempDir(), "state"),
			Hooks:          config.HooksConfig{PostExit: postFail, TimeoutS: 5},
			Roles: map[string]config.RoleConfig{
				"w": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = failMgr.Close() })
	fsnap, ferr := failMgr.RunSync(context.Background(), SpawnRequest{Role: "w", Workdir: workDir})
	if !errors.Is(ferr, hooks.ErrHookFailed) || fsnap.State != StateFailed || !fsnap.Hooks.TeardownHeld || fsnap.Hooks.PostExit != hooks.StatusFailed {
		t.Fatalf("unexpected post_exit fail result: err=%v snap=%+v", ferr, fsnap)
	}

	// ExitUnproven holds writer lock and skips post_exit with held_unproven_exit.
	if runtime.GOOS != "linux" {
		return
	}
	pidFile := filepath.Join(t.TempDir(), "escaped.pid")
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	holdWork := t.TempDir()
	holdState := filepath.Join(t.TempDir(), "state")
	holdCfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 1024,
		GracePeriodMS:  200,
		StateDir:       holdState,
		Hooks:          config.HooksConfig{PostExit: postOK, TimeoutS: 5},
		Roles: map[string]config.RoleConfig{
			"esc": {
				Backend: "command",
				Command: []string{
					"/bin/sh", "-c",
					fmt.Sprintf(`setsid sh -c 'echo $$ >"%s.new"; mv "%s.new" "%s"; exec sleep 60' & while [ ! -e "%s" ]; do sleep 0.01; done; echo ok`, pidFile, pidFile, pidFile, pidFile),
				},
				Readonly:  false,
				MaxHeapMB: 64,
				TimeoutS:  10,
			},
			"ok": {
				Backend:   "command",
				Command:   []string{"/bin/true"},
				Readonly:  false,
				MaxHeapMB: 64,
				TimeoutS:  10,
			},
		},
	}
	holdMgr, err := NewManager(Options{
		Config: holdCfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}

	usnap, _ := holdMgr.RunSync(context.Background(), SpawnRequest{Role: "esc", Workdir: holdWork})
	if usnap.ExitState != procgroup.ExitUnproven || !usnap.Hooks.TeardownHeld || usnap.Hooks.PostExit != hooks.StatusHeldUnprov {
		t.Fatalf("expected held unproven exit, got %+v", usnap)
	}
	if _, err := os.Stat(postDump); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("post_exit hook ran despite unproven exit")
	}
	if _, err := holdMgr.Spawn(context.Background(), SpawnRequest{Role: "esc", Workdir: holdWork}); !errors.Is(err, sandbox.ErrWriterLockHeld) {
		t.Fatalf("expected writer lock still held after unproven exit, got %v", err)
	}
	// Same-Manager ClearHeld releases both held flock and durable .held.json so same Manager admits again.
	if err := holdMgr.ClearHeld(holdWork); err != nil {
		t.Fatalf("same-Manager ClearHeld() error = %v", err)
	}
	sameSnap, sameErr := holdMgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: holdWork})
	if sameErr != nil || sameSnap.State != StateCompleted {
		t.Fatalf("expected same Manager writer after ClearHeld to succeed: err=%v snap=%+v", sameErr, sameSnap)
	}
	// Write a fresh unproven hold (with a clean pidFile), close holdMgr, and verify fresh Manager still refuses writes.
	if raw, err := os.ReadFile(pidFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	_ = os.Remove(pidFile)
	usnap2, _ := holdMgr.RunSync(context.Background(), SpawnRequest{Role: "esc", Workdir: holdWork})
	if usnap2.ExitState != procgroup.ExitUnproven {
		t.Fatalf("expected second unproven exit, got %+v", usnap2)
	}
	if err := holdMgr.Close(); err != nil {
		t.Fatalf("holdMgr.Close() error = %v", err)
	}

	// Fresh Manager with same StateDir must still refuse writes due to durable .held.json.
	holdMgr2, err := NewManager(Options{
		Config: holdCfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holdMgr2.Close() }()
	if _, err := holdMgr2.Spawn(context.Background(), SpawnRequest{Role: "ok", Workdir: holdWork}); !errors.Is(err, sandbox.ErrWriterLockHeld) {
		t.Fatalf("expected durable hold to block fresh Manager, got %v", err)
	}
	if err := sandbox.NewWriterLocker().ClearHeld(holdState, holdWork); err != nil {
		t.Fatalf("ClearHeld() error = %v", err)
	}
	okSnap, okErr := holdMgr2.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: holdWork})
	if okErr != nil || okSnap.State != StateCompleted {
		t.Fatalf("expected writer after ClearHeld to succeed: err=%v snap=%+v", okErr, okSnap)
	}
}

func TestManagerClearHeldAndRoles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux setsid")
	}
	t.Parallel()

	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	cfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 1024,
		GracePeriodMS:  200,
		StateDir:       stateDir,
		Roles: map[string]config.RoleConfig{
			"writer": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "sleep 2"},
				Readonly:  false,
				Tools:     []string{"read"},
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

	roles := mgr.Roles()
	r := roles["writer"]
	r.Tools[0] = "mutated"
	if mgr.Roles()["writer"].Tools[0] != "read" {
		t.Fatal("Manager.Roles() leaked mutable slice")
	}

	active, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "writer", Workdir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearHeld(workDir); !errors.Is(err, sandbox.ErrWriterLockHeld) {
		t.Fatalf("ClearHeld while live writer active: err=%v, want ErrWriterLockHeld", err)
	}
	// Fresh second Manager must also refuse ClearHeld via OS flock check.
	mgr2, err := NewManager(Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })
	if err := mgr2.ClearHeld(workDir); !errors.Is(err, sandbox.ErrWriterLockHeld) {
		t.Fatalf("cross-Manager ClearHeld while live writer active: err=%v, want ErrWriterLockHeld", err)
	}
	if _, err := mgr.Stop(active.RunID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ClearHeld(workDir); err != nil {
		t.Fatalf("ClearHeld after stop error = %v", err)
	}

	// Wait on stale on-disk running run must return ErrRunNotLive.
	staleID := "fedcba9876543210fedcba98"
	staleDir := filepath.Join(stateDir, "runs", staleID)
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMetaAtomic(filepath.Join(staleDir, "meta.json"), JobSnapshot{
		RunID:        staleID,
		Role:         "writer",
		Backend:      "command",
		Workdir:      workDir,
		State:        StateRunning,
		ExitCode:     -1,
		ExitState:    procgroup.ExitUnproven,
		ChangedPaths: []string{},
		StartedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Wait(context.Background(), staleID); !errors.Is(err, ErrRunNotLive) {
		t.Fatalf("Wait(stale running) error = %v, want ErrRunNotLive", err)
	}
}

func TestManagerRejectsUnsafeStateDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission test")
	}
	t.Parallel()

	role := map[string]config.RoleConfig{
		"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
	}
	for _, bad := range []string{"rel/state", "/"} {
		_, err := NewManager(Options{
			Config: config.Config{StateDir: bad, Roles: role},
			Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		})
		if err == nil {
			t.Fatalf("NewManager(state_dir=%q) succeeded, want error", bad)
		}
	}

	base := t.TempDir()
	openState := filepath.Join(base, "open-state")
	if err := os.Mkdir(openState, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openState, 0o755); err != nil {
		t.Fatal(err)
	}
	openMgr, err := NewManager(Options{
		Config: config.Config{StateDir: openState, Roles: role},
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = openMgr.Close() })
	if _, err := openMgr.Spawn(context.Background(), SpawnRequest{Role: "ok", Workdir: t.TempDir()}); err == nil {
		t.Fatal("Spawn with 0755 state_dir succeeded, want error")
	}

	symState := filepath.Join(base, "sym-state")
	if err := os.Symlink(t.TempDir(), symState); err != nil {
		t.Fatal(err)
	}
	symMgr, err := NewManager(Options{
		Config: config.Config{StateDir: symState, Roles: role},
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = symMgr.Close() })
	if _, err := symMgr.Spawn(context.Background(), SpawnRequest{Role: "ok", Workdir: t.TempDir()}); err == nil {
		t.Fatal("Spawn with symlinked state_dir succeeded, want error")
	}
}

func TestManagerScoutBackendLifecycleAndPolicies(t *testing.T) {
	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("scout-observed-content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hookLog := filepath.Join(t.TempDir(), "hooks.jsonl")
	preHook := filepath.Join(t.TempDir(), "pre.sh")
	postHook := filepath.Join(t.TempDir(), "post.sh")
	if err := os.WriteFile(preHook, []byte("#!/bin/sh\ncat >> \""+hookLog+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(postHook, []byte("#!/bin/sh\ncat >> \""+hookLog+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	seenContinueHistory := false
	enteredSlow := make(chan struct{}, 2)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-scout-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodyStr := string(body)
		if strings.Contains(bodyStr, "block-until-stop") {
			select {
			case enteredSlow <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return
		}
		if strings.Contains(bodyStr, "follow-up") && strings.Contains(bodyStr, "first-done:") {
			mu.Lock()
			seenContinueHistory = true
			mu.Unlock()
		}

		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		hasToolMsg := false
		for _, m := range req.Messages {
			if m.Role == "tool" {
				hasToolMsg = true
				break
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if !hasToolMsg && !strings.Contains(bodyStr, "follow-up") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"prompt_tokens":12,"completion_tokens":5,"total_tokens":17}}`))
			return
		}
		if strings.Contains(bodyStr, "follow-up") {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"continued-ok"}}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"first-done: scout-observed-content"}}],"usage":{"prompt_tokens":18,"completion_tokens":6,"total_tokens":24}}`))
	}))
	t.Cleanup(srv.Close)

	baseCfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  500,
		StateDir:       stateDir,
		Sandbox: config.SandboxConfig{
			Enabled:      true,
			AllowNetwork: true,
		},
		Hooks: config.HooksConfig{
			PreStart: preHook,
			PostExit: postHook,
			TimeoutS: 5,
		},
		Roles: map[string]config.RoleConfig{
			"scout": {
				Backend:   "scout",
				APIFamily: "openai",
				BaseURL:   srv.URL + "/v1",
				Model:     "test-model",
				APIKeyEnv: "TEST_SCOUT_API_KEY",
				Readonly:  true,
				Tools:     []string{"read", "ls"},
				MaxHeapMB: 64,
				MaxTurns:  6,
				TimeoutS:  15,
			},
		},
	}

	mgr, err := NewManager(Options{
		Config:  baseCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	// Two parallel read-only scout runs succeed without writer-lock contention.
	r1, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "inspect note 1"})
	if err != nil {
		t.Fatalf("Spawn r1: %v", err)
	}
	r2, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "inspect note 2"})
	if err != nil {
		t.Fatalf("Spawn r2: %v", err)
	}
	s1, err := mgr.Wait(context.Background(), r1.RunID)
	if err != nil {
		t.Fatalf("Wait r1: %v", err)
	}
	s2, err := mgr.Wait(context.Background(), r2.RunID)
	if err != nil {
		t.Fatalf("Wait r2: %v", err)
	}
	for _, s := range []JobSnapshot{s1, s2} {
		if s.Backend != "scout" || s.State != StateCompleted || s.ExitState != procgroup.ExitProven || s.ExitCode != 0 {
			t.Fatalf("unexpected scout snapshot: %+v", s)
		}
		if s.Sandbox != (SandboxDiag{Enabled: true, Confinement: "os.Root", Readonly: true, AllowNetwork: true}) {
			t.Fatalf("unexpected scout sandbox diag: %+v", s.Sandbox)
		}
		if s.Hooks.PreStart != hooks.StatusPassed || s.Hooks.PostExit != hooks.StatusPassed {
			t.Fatalf("unexpected scout hooks diag: %+v", s.Hooks)
		}
		if s.Turns != 2 || s.LastTool != "read" || s.Usage.TotalTokens != 41 {
			t.Fatalf("unexpected scout summary: turns=%d last_tool=%q usage=%+v", s.Turns, s.LastTool, s.Usage)
		}
		if !strings.Contains(s.FinalReply, "first-done: scout-observed-content") {
			t.Fatalf("unexpected final reply: %q", s.FinalReply)
		}
	}

	// Hooks received backend=scout and readonly=true payloads.
	hookBytes, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hookBytes), `"backend":"scout"`) || !strings.Contains(string(hookBytes), `"readonly":true`) {
		t.Fatalf("hook payload missing scout fields: %s", string(hookBytes))
	}

	// Continue resumes from persisted session.jsonl.
	cont, err := mgr.Continue(context.Background(), ContinueRequest{ParentRunID: s1.RunID, Prompt: "follow-up check"})
	if err != nil {
		t.Fatalf("Continue: %v", err)
	}
	cs, err := mgr.Wait(context.Background(), cont.RunID)
	if err != nil || cs.State != StateCompleted || cs.ParentRunID != s1.RunID || cs.FinalReply != "continued-ok" {
		t.Fatalf("unexpected continue result: err=%v snap=%+v", err, cs)
	}
	mu.Lock()
	sawHist := seenContinueHistory
	mu.Unlock()
	if !sawHist {
		t.Fatal("Continue did not transmit prior session history")
	}

	// Stop cancels an in-flight scout HTTP call cleanly as StateStopped / ExitProven.
	slow, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "block-until-stop"})
	if err != nil {
		t.Fatalf("Spawn slow: %v", err)
	}
	select {
	case <-enteredSlow:
	case <-time.After(3 * time.Second):
		t.Fatal("slow scout request never reached test server")
	}
	stopped, err := mgr.Stop(slow.RunID)
	if err != nil || stopped.State != StateStopped || !stopped.Stopped || stopped.ExitState != procgroup.ExitProven {
		t.Fatalf("unexpected Stop result: err=%v snap=%+v", err, stopped)
	}

	// MemAvailable guard refuses scout admission when memory is insufficient.
	lowMgr, err := NewManager(Options{
		Config:  baseCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: func() ([]byte, error) { return []byte("MemAvailable: 1024 kB\n"), nil }},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lowMgr.Close() })
	if _, err := lowMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); !errors.Is(err, memguard.ErrInsufficientMemory) {
		t.Fatalf("expected ErrInsufficientMemory, got %v", err)
	}

	// sandbox.enabled=true with allow_network=false refuses scout.
	noNetCfg := baseCfg
	noNetCfg.Sandbox.AllowNetwork = false
	noNetMgr, err := NewManager(Options{
		Config:  noNetCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = noNetMgr.Close() })
	if _, err := noNetMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected allow_network refusal, got %v", err)
	}

	// Explicit role allow_network=false refuses scout even when sandbox.enabled=false.
	allowFalse := false
	roleNoNetCfg := baseCfg
	roleNoNetCfg.Sandbox.Enabled = false
	roleCopy := roleNoNetCfg.Roles["scout"]
	roleCopy.AllowNetwork = &allowFalse
	roleNoNetCfg.Roles = map[string]config.RoleConfig{"scout": roleCopy}
	roleNoNetMgr, err := NewManager(Options{
		Config:  roleNoNetCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roleNoNetMgr.Close() })
	if _, err := roleNoNetMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "allow_network=false") {
		t.Fatalf("expected role allow_network refusal, got %v", err)
	}

	// Missing api_key_env and empty BaseEnv override fail closed without leaking secrets.
	t.Setenv("TEST_SCOUT_API_KEY", "host-secret-must-not-be-used")
	emptyKeyMgr, err := NewManager(Options{
		Config:  baseCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "   "},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = emptyKeyMgr.Close() })
	if _, err := emptyKeyMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "TEST_SCOUT_API_KEY") || strings.Contains(err.Error(), "host-secret") {
		t.Fatalf("expected empty api_key_env refusal without secret leak, got %v", err)
	}

	unsetCfg := baseCfg
	unsetRole := unsetCfg.Roles["scout"]
	unsetRole.APIKeyEnv = "UNSET_SCOUT_KEY_FOR_TEST"
	unsetCfg.Roles = map[string]config.RoleConfig{"scout": unsetRole}
	unsetKeyMgr, err := NewManager(Options{
		Config: unsetCfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unsetKeyMgr.Close() })
	if _, err := unsetKeyMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "UNSET_SCOUT_KEY_FOR_TEST") {
		t.Fatalf("expected unset api_key_env refusal, got %v", err)
	}

	// Direct struct literal with Readonly=false fails closed.
	rwCfg := baseCfg
	rwRole := rwCfg.Roles["scout"]
	rwRole.Readonly = false
	rwCfg.Roles = map[string]config.RoleConfig{"scout": rwRole}
	rwMgr, err := NewManager(Options{
		Config:  rwCfg,
		Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rwMgr.Close() })
	if _, err := rwMgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("expected readonly refusal, got %v", err)
	}
}

func TestManagerScoutStopMidToolLoopAndContinue(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	chunk := bytes.Repeat([]byte("line of searchable example text\n"), 2048)
	for i := range 32 {
		name := fmt.Sprintf("haystack-%02d.txt", i)
		if err := os.WriteFile(filepath.Join(workDir, name), chunk, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	type oaToolCall struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	calls := make([]oaToolCall, 0, 200)
	for i := range 200 {
		var tc oaToolCall
		tc.ID = fmt.Sprintf("tc-%03d", i)
		tc.Type = "function"
		tc.Function.Name = "grep"
		tc.Function.Arguments = `{"pattern":"never-match-needle-xyz"}`
		calls = append(calls, tc)
	}
	firstResp, err := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"role": "assistant", "content": "", "tool_calls": calls}},
		},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	serverReqs := 0
	var continuedSawAllAnswers bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role       string `json:"role"`
				ToolCallID string `json:"tool_call_id"`
				ToolCalls  []struct {
					ID string `json:"id"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
			return
		}
		// Strict OpenAI tool_call/tool pairing validation.
		pending := make(map[string]bool)
		for _, m := range body.Messages {
			if m.Role == "tool" {
				if !pending[m.ToolCallID] {
					http.Error(w, "unexpected or orphaned tool_call_id "+m.ToolCallID, http.StatusBadRequest)
					return
				}
				delete(pending, m.ToolCallID)
				continue
			}
			if len(pending) > 0 {
				http.Error(w, "unanswered tool_calls before role "+m.Role, http.StatusBadRequest)
				return
			}
			if m.Role == "assistant" {
				for _, tc := range m.ToolCalls {
					pending[tc.ID] = true
				}
			}
		}
		if len(pending) > 0 {
			http.Error(w, "unanswered trailing tool_calls", http.StatusBadRequest)
			return
		}

		mu.Lock()
		serverReqs++
		reqNum := serverReqs
		if reqNum == 2 {
			continuedSawAllAnswers = len(body.Messages) == 1+1+1+200+1 // system, user, assistant, 200 tool, continue user
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if reqNum == 1 {
			_, _ = w.Write(firstResp)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"continued-after-stop-ok"}}],"usage":{"prompt_tokens":8,"completion_tokens":4,"total_tokens":12}}`))
	}))
	t.Cleanup(srv.Close)

	cfg := config.Config{
		MaxConcurrent:  2,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  500,
		StateDir:       stateDir,
		Roles: map[string]config.RoleConfig{
			"scout": {
				Backend:   "scout",
				APIFamily: "openai",
				BaseURL:   srv.URL + "/v1",
				Model:     "test-model",
				Readonly:  true,
				Tools:     []string{"grep"},
				MaxHeapMB: 64,
				MaxTurns:  4,
				TimeoutS:  30,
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

	run, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: workDir, Prompt: "scan files"})
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap, serr := mgr.Status(run.RunID)
		if serr != nil {
			t.Fatalf("Status() error = %v", serr)
		}
		if snap.LastTool == "grep" {
			break
		}
		if snap.State != StateRunning {
			t.Fatalf("scout exited before entering tool loop: %+v", snap)
		}
		if time.Now().After(deadline) {
			t.Fatalf("scout never emitted tool_execution_start: %+v", snap)
		}
		time.Sleep(500 * time.Microsecond)
	}

	stopped, err := mgr.Stop(run.RunID)
	if err != nil || stopped.State != StateStopped || !stopped.Stopped || stopped.ExitState != procgroup.ExitProven {
		t.Fatalf("Stop() = %+v err=%v", stopped, err)
	}
	rawSess, err := os.ReadFile(stopped.SessionPath)
	if err != nil {
		t.Fatalf("read stopped session.jsonl: %v", err)
	}
	if !strings.Contains(string(rawSess), "error: tool execution interrupted before completion") {
		t.Fatalf("expected repaired interrupted tool result in session.jsonl after Stop mid-tool-loop")
	}

	mu.Lock()
	reqsBeforeContinue := serverReqs
	mu.Unlock()
	if reqsBeforeContinue != 1 {
		t.Fatalf("expected Stop mid-tool-loop during turn 1, got %d upstream requests", reqsBeforeContinue)
	}

	cont, err := mgr.Continue(context.Background(), ContinueRequest{ParentRunID: stopped.RunID, Prompt: "continue after stop"})
	if err != nil {
		t.Fatalf("Continue() error = %v", err)
	}
	cs, err := mgr.Wait(context.Background(), cont.RunID)
	if err != nil || cs.State != StateCompleted || cs.ParentRunID != stopped.RunID || cs.FinalReply != "continued-after-stop-ok" {
		t.Fatalf("unexpected Continue result: err=%v snap=%+v", err, cs)
	}
	mu.Lock()
	sawAll := continuedSawAllAnswers
	mu.Unlock()
	if !sawAll {
		t.Fatal("Continue did not transmit all 200 paired tool responses")
	}
}

type stubFileInfo struct {
	name string
	mode fs.FileMode
}

func (f stubFileInfo) Name() string       { return f.name }
func (f stubFileInfo) Size() int64        { return 0 }
func (f stubFileInfo) Mode() fs.FileMode  { return f.mode }
func (f stubFileInfo) ModTime() time.Time { return time.Time{} }
func (f stubFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f stubFileInfo) Sys() any           { return nil }

func TestPiBinaryAndEnvAllowlistAndStagedModels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script test")
	}

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakePi := filepath.Join(tmp, "custom-pi")
	script := "#!/bin/sh\nprintf '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"s=%s r=%s u=%s\"}]}}\\n' \"${TEST_SG_SANDBOX:-}\" \"${TEST_SG_ROLE:-}\" \"${TEST_SG_UNLISTED:-}\"\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_SG_SANDBOX", "sandbox-ok")
	t.Setenv("TEST_SG_ROLE", "role-ok")
	t.Setenv("TEST_SG_UNLISTED", "must-not-leak")

	cfg := config.Config{
		StateDir:       filepath.Join(tmp, "state"),
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  1000,
		Sandbox: config.SandboxConfig{
			Enabled:      false,
			EnvAllowlist: []string{"TEST_SG_SANDBOX", "NODE_OPTIONS", "BAD=KEY", ""},
		},
		Roles: map[string]config.RoleConfig{
			"custom": {
				Backend:      "pi",
				Binary:       fakePi,
				EnvAllowlist: []string{"TEST_SG_ROLE"},
				MaxHeapMB:    128,
				TimeoutS:     30,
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

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "custom", Workdir: workDir, Prompt: "hello"})
	if err != nil {
		t.Fatalf("RunSync() error = %v", err)
	}
	if snap.State != StateCompleted {
		t.Fatalf("State = %q, want completed (error=%q)", snap.State, snap.Error)
	}
	if snap.FinalReply != "s=sandbox-ok r=role-ok u=" {
		t.Fatalf("FinalReply = %q, want allowlisted vars only", snap.FinalReply)
	}

	// Sandbox-enabled pi role fails closed before launch when pi_models_path is missing.
	sbCfg := cfg
	sbCfg.StateDir = filepath.Join(tmp, "state-sb")
	sbCfg.Sandbox = config.SandboxConfig{
		Enabled:      true,
		Fallback:     "fail",
		PiModelsPath: filepath.Join(tmp, "missing-models.json"),
	}
	sbMgr, err := NewManager(Options{
		Config: sbCfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sbMgr.Close() })
	if _, err := sbMgr.Spawn(context.Background(), SpawnRequest{Role: "custom", Workdir: workDir, Prompt: "hello"}); err == nil || !strings.Contains(err.Error(), "pi_models_path") {
		t.Fatalf("expected pi_models_path failure before launch, got %v", err)
	}

	// Enabled-sandbox planner validation and staged models.json lifecycle (no real bwrap exec).
	canonTmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	piTree := filepath.Join(canonTmp, "pi-tree")
	if err := os.Mkdir(piTree, 0o700); err != nil {
		t.Fatal(err)
	}
	treePi := filepath.Join(piTree, "pi")
	if err := os.WriteFile(treePi, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	modelsPath := filepath.Join(canonTmp, "models.json")
	modelsJSON := `{"providers":{"example":{"baseUrl":"https://api.example.test/v1"}}}` + "\n"
	if err := os.WriteFile(modelsPath, []byte(modelsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	canonWork := filepath.Join(canonTmp, "work")
	fakePlanner := &sandbox.Planner{
		TargetOS: "linux",
		LookPath: func(string) (string, error) { return "/usr/bin/bwrap", nil },
		Lstat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/bin":
				return stubFileInfo{name: "bin", mode: os.ModeSymlink | 0o777}, nil
			case "/sbin", "/lib", "/lib64":
				return nil, os.ErrNotExist
			default:
				return os.Lstat(path)
			}
		},
		Stat: func(path string) (os.FileInfo, error) {
			switch path {
			case "/usr":
				return stubFileInfo{name: "usr", mode: os.ModeDir | 0o755}, nil
			case "/usr/local", "/etc/ssl", "/etc/ca-certificates", "/etc/pki":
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
	}

	unboundCfg := cfg
	unboundCfg.StateDir = filepath.Join(canonTmp, "state-unbound")
	unboundCfg.Sandbox = config.SandboxConfig{
		Enabled:      true,
		Fallback:     "fail",
		PiModelsPath: modelsPath,
	}
	unboundCfg.Roles = map[string]config.RoleConfig{
		"custom": {Backend: "pi", Binary: treePi, MaxHeapMB: 128, TimeoutS: 30},
	}
	unboundMgr, err := NewManager(Options{
		Config:         unboundCfg,
		Guard:          &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		SandboxPlanner: fakePlanner,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unboundMgr.Close() })
	if _, err := unboundMgr.Spawn(context.Background(), SpawnRequest{Role: "custom", Workdir: canonWork, Prompt: "hello"}); !errors.Is(err, sandbox.ErrSandboxUnavailable) || !strings.Contains(err.Error(), "sandbox.read_only_binds") {
		t.Fatalf("expected ErrSandboxUnavailable mentioning sandbox.read_only_binds for unbound custom binary, got %v", err)
	}

	boundCfg := unboundCfg
	boundCfg.StateDir = filepath.Join(canonTmp, "state-bound")
	boundCfg.Sandbox.ReadOnlyBinds = []string{piTree}
	boundCfg.Sandbox.EnvAllowlist = []string{"TEST_SG_SANDBOX"}
	boundCfg.Roles = map[string]config.RoleConfig{
		"custom": {
			Backend:      "pi",
			Binary:       treePi,
			EnvAllowlist: []string{"TEST_SG_ROLE"},
			MaxHeapMB:    128,
			TimeoutS:     30,
		},
	}
	var inspectedStageDir string
	boundMgr, err := NewManager(Options{
		Config:         boundCfg,
		Guard:          &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		SandboxPlanner: fakePlanner,
		WrapCommand: func(_ context.Context, spec LaunchSpec) (LaunchSpec, func() error, error) {
			stageDir := filepath.Join(spec.RunDir, "stage")
			inspectedStageDir = stageDir
			hasSeq := func(seq ...string) bool {
				for i := 0; i <= len(spec.Argv)-len(seq); i++ {
					if slices.Equal(spec.Argv[i:i+len(seq)], seq) {
						return true
					}
				}
				return false
			}
			if !hasSeq("--ro-bind", piTree, piTree) {
				return LaunchSpec{}, nil, fmt.Errorf("missing piTree ro-bind in %v", spec.Argv)
			}
			tmpfsIdx := func(target string) int {
				for i := 0; i <= len(spec.Argv)-2; i++ {
					if spec.Argv[i] == "--tmpfs" && spec.Argv[i+1] == target {
						return i
					}
				}
				return -1
			}
			rolePath := filepath.Join(stageDir, "role.json")
			modelsPath := filepath.Join(stageDir, "models.json")
			targetRole := filepath.Join(sandbox.ContainerAgentDir, "role.json")
			targetModels := filepath.Join(sandbox.ContainerAgentDir, "models.json")
			tIdx := tmpfsIdx(sandbox.ContainerAgentDir)
			if tIdx < 0 || !hasSeq("--ro-bind", rolePath, targetRole) || !hasSeq("--ro-bind", modelsPath, targetModels) {
				return LaunchSpec{}, nil, fmt.Errorf("missing tmpfs/staged Pi binds in %v", spec.Argv)
			}
			if hasSeq("--ro-bind", stageDir, sandbox.ContainerAgentDir) {
				return LaunchSpec{}, nil, fmt.Errorf("unexpected whole-stage ro-bind for pi role in %v", spec.Argv)
			}
			if !hasSeq("--", treePi) {
				return LaunchSpec{}, nil, fmt.Errorf("missing custom binary inner argv in %v", spec.Argv)
			}
			for _, forbidden := range []string{"TEST_SG_SANDBOX", "sandbox-ok", "TEST_SG_ROLE", "role-ok"} {
				if slices.Contains(spec.Argv, forbidden) {
					return LaunchSpec{}, nil, fmt.Errorf("allowlisted env %q leaked into argv: %v", forbidden, spec.Argv)
				}
			}
			for _, wantEnv := range []string{
				"TEST_SG_SANDBOX=sandbox-ok",
				"TEST_SG_ROLE=role-ok",
				"HOME=" + sandbox.ContainerHome,
				"PI_CODING_AGENT_DIR=" + sandbox.ContainerAgentDir,
			} {
				if !slices.Contains(spec.Env, wantEnv) {
					return LaunchSpec{}, nil, fmt.Errorf("missing %q in spec.Env: %v", wantEnv, spec.Env)
				}
			}
			for _, entry := range spec.Env {
				if strings.HasPrefix(entry, "TEST_SG_UNLISTED=") {
					return LaunchSpec{}, nil, fmt.Errorf("unlisted env leaked into spec.Env: %q", entry)
				}
			}
			modelsFile := filepath.Join(stageDir, "models.json")
			fi, serr := os.Stat(modelsFile)
			if serr != nil || fi.Mode().Perm() != 0o600 {
				return LaunchSpec{}, nil, fmt.Errorf("staged models.json stat=%v err=%v", fi, serr)
			}
			got, rerr := os.ReadFile(modelsFile)
			if rerr != nil || string(got) != modelsJSON {
				return LaunchSpec{}, nil, fmt.Errorf("staged models.json=%q err=%v", string(got), rerr)
			}
			spec.Argv = []string{treePi}
			return spec, func() error { return nil }, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = boundMgr.Close() })
	boundSnap, err := boundMgr.RunSync(context.Background(), SpawnRequest{Role: "custom", Workdir: canonWork, Prompt: "hello"})
	if err != nil {
		t.Fatalf("bound RunSync() error = %v", err)
	}
	if boundSnap.State != StateCompleted {
		t.Fatalf("bound State = %q, want completed (error=%q)", boundSnap.State, boundSnap.Error)
	}
	if inspectedStageDir == "" {
		t.Fatal("WrapCommand did not run")
	}
	if _, err := os.Stat(inspectedStageDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage dir %q still exists after teardown: err=%v", inspectedStageDir, err)
	}
}

func TestManagerTimeoutStateClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	newPostExitHook := func(t *testing.T) (string, string) {
		t.Helper()
		dir := t.TempDir()
		dumpPath := filepath.Join(dir, "post-exit.json")
		hookPath := filepath.Join(dir, "post-exit.sh")
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\ncat > \""+dumpPath+"\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return hookPath, dumpPath
	}

	readPostExitEvent := func(t *testing.T, dumpPath string) hooks.PostExitEvent {
		t.Helper()
		data, err := os.ReadFile(dumpPath)
		if err != nil {
			t.Fatalf("read post_exit payload: %v", err)
		}
		var ev hooks.PostExitEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("decode post_exit payload %q: %v", string(data), err)
		}
		return ev
	}

	t.Run("command_timeout", func(t *testing.T) {
		t.Parallel()
		hookPath, dumpPath := newPostExitHook(t)
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:  1,
				MinAvailableMB: 64,
				MaxOutputBytes: 4096,
				GracePeriodMS:  500,
				StateDir:       filepath.Join(t.TempDir(), "state"),
				Hooks:          config.HooksConfig{PostExit: hookPath, TimeoutS: 5},
				Roles: map[string]config.RoleConfig{
					"sleeper": {
						Backend:   "command",
						Command:   []string{"/bin/sh", "-c", "sleep 5"},
						Readonly:  true,
						MaxHeapMB: 64,
						TimeoutS:  1,
					},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "sleeper", Workdir: t.TempDir()})
		if err != nil {
			t.Fatalf("RunSync error = %v", err)
		}
		if snap.State != StateFailed || snap.Stopped || snap.ExitState != procgroup.ExitProven {
			t.Fatalf("command timeout snapshot = state=%q stopped=%t exit_state=%q exit_code=%d error=%q; want failed/false/proven",
				snap.State, snap.Stopped, snap.ExitState, snap.ExitCode, snap.Error)
		}
		if !strings.Contains(snap.Error, "timed out after 1s") || !strings.Contains(snap.Error, context.DeadlineExceeded.Error()) {
			t.Fatalf("command timeout error = %q, want timeout + deadline exceeded", snap.Error)
		}
		ev := readPostExitEvent(t, dumpPath)
		if ev.State != StateFailed || ev.Stopped || ev.ExitState != procgroup.ExitProven {
			t.Fatalf("command timeout post_exit event = state=%q stopped=%t exit_state=%q; want failed/false/proven",
				ev.State, ev.Stopped, ev.ExitState)
		}
	})

	t.Run("command_timeout_traps_term_exits_zero", func(t *testing.T) {
		t.Parallel()
		hookPath, dumpPath := newPostExitHook(t)
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:  1,
				MinAvailableMB: 64,
				MaxOutputBytes: 4096,
				GracePeriodMS:  500,
				StateDir:       filepath.Join(t.TempDir(), "state"),
				Hooks:          config.HooksConfig{PostExit: hookPath, TimeoutS: 5},
				Roles: map[string]config.RoleConfig{
					"trapper": {
						Backend:   "command",
						Command:   []string{"/bin/sh", "-c", "trap 'exit 0' TERM; sleep 5 & wait"},
						Readonly:  true,
						MaxHeapMB: 64,
						TimeoutS:  1,
					},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "trapper", Workdir: t.TempDir()})
		if err != nil {
			t.Fatalf("RunSync error = %v", err)
		}
		if snap.ExitCode != 0 {
			t.Fatalf("expected trapped TERM child to exit 0, got exit_code=%d state=%q stopped=%t error=%q",
				snap.ExitCode, snap.State, snap.Stopped, snap.Error)
		}
		if snap.State != StateFailed || snap.Stopped || snap.ExitState != procgroup.ExitProven {
			t.Fatalf("trapped timeout snapshot = state=%q stopped=%t exit_state=%q exit_code=%d error=%q; want failed/false/proven",
				snap.State, snap.Stopped, snap.ExitState, snap.ExitCode, snap.Error)
		}
		if !strings.Contains(snap.Error, "timed out after 1s") || !strings.Contains(snap.Error, context.DeadlineExceeded.Error()) {
			t.Fatalf("trapped timeout error = %q, want timeout + deadline exceeded", snap.Error)
		}
		ev := readPostExitEvent(t, dumpPath)
		if ev.State != StateFailed || ev.Stopped || ev.ExitState != procgroup.ExitProven {
			t.Fatalf("trapped timeout post_exit event = state=%q stopped=%t exit_state=%q; want failed/false/proven",
				ev.State, ev.Stopped, ev.ExitState)
		}
	})

	t.Run("scout_timeout", func(t *testing.T) {
		t.Parallel()
		hookPath, dumpPath := newPostExitHook(t)
		entered := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:  1,
				MinAvailableMB: 64,
				MaxOutputBytes: 4096,
				GracePeriodMS:  500,
				StateDir:       filepath.Join(t.TempDir(), "state"),
				Sandbox:        config.SandboxConfig{Enabled: true, AllowNetwork: true},
				Hooks:          config.HooksConfig{PostExit: hookPath, TimeoutS: 5},
				Roles: map[string]config.RoleConfig{
					"scout": {
						Backend:   "scout",
						APIFamily: "openai",
						BaseURL:   srv.URL + "/v1",
						Model:     "test-model",
						APIKeyEnv: "TEST_SCOUT_API_KEY",
						Readonly:  true,
						Tools:     []string{"read"},
						MaxHeapMB: 64,
						MaxTurns:  4,
						TimeoutS:  1,
					},
				},
			},
			Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "scout", Workdir: t.TempDir(), Prompt: "block-until-timeout"})
		if err != nil {
			t.Fatalf("RunSync error = %v", err)
		}
		select {
		case <-entered:
		default:
			t.Fatal("scout timeout request never reached loopback server")
		}
		if snap.State != StateFailed || snap.Stopped || snap.ExitState != procgroup.ExitProven {
			t.Fatalf("scout timeout snapshot = state=%q stopped=%t exit_state=%q exit_code=%d error=%q; want failed/false/proven",
				snap.State, snap.Stopped, snap.ExitState, snap.ExitCode, snap.Error)
		}
		if !strings.Contains(snap.Error, "timed out after 1s") || !strings.Contains(snap.Error, context.DeadlineExceeded.Error()) {
			t.Fatalf("scout timeout error = %q (state=%q stopped=%t exit_state=%q), want timeout + deadline exceeded",
				snap.Error, snap.State, snap.Stopped, snap.ExitState)
		}
		ev := readPostExitEvent(t, dumpPath)
		if ev.State != StateFailed || ev.Stopped || ev.ExitState != procgroup.ExitProven {
			t.Fatalf("scout timeout post_exit event = state=%q stopped=%t exit_state=%q; want failed/false/proven",
				ev.State, ev.Stopped, ev.ExitState)
		}
	})

	t.Run("command_explicit_stop", func(t *testing.T) {
		t.Parallel()
		hookPath, dumpPath := newPostExitHook(t)
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:  1,
				MinAvailableMB: 64,
				MaxOutputBytes: 4096,
				GracePeriodMS:  500,
				StateDir:       filepath.Join(t.TempDir(), "state"),
				Hooks:          config.HooksConfig{PostExit: hookPath, TimeoutS: 5},
				Roles: map[string]config.RoleConfig{
					"sleeper": {
						Backend:   "command",
						Command:   []string{"/bin/sh", "-c", "sleep 10"},
						Readonly:  true,
						MaxHeapMB: 64,
						TimeoutS:  15,
					},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		run, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "sleeper", Workdir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		stopped, err := mgr.Stop(run.RunID)
		if err != nil || stopped.State != StateStopped || !stopped.Stopped || stopped.ExitState != procgroup.ExitProven {
			t.Fatalf("Stop() = %+v err=%v", stopped, err)
		}
		ev := readPostExitEvent(t, dumpPath)
		if ev.State != StateStopped || !ev.Stopped || ev.ExitState != procgroup.ExitProven {
			t.Fatalf("explicit stop post_exit event = state=%q stopped=%t exit_state=%q; want stopped/true/proven",
				ev.State, ev.Stopped, ev.ExitState)
		}
	})

	t.Run("close_stops_command_and_scout", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case entered <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:  2,
				MinAvailableMB: 64,
				MaxOutputBytes: 4096,
				GracePeriodMS:  500,
				StateDir:       filepath.Join(t.TempDir(), "state"),
				Roles: map[string]config.RoleConfig{
					"sleeper": {
						Backend:   "command",
						Command:   []string{"/bin/sh", "-c", "sleep 10"},
						Readonly:  true,
						MaxHeapMB: 64,
						TimeoutS:  15,
					},
					"scout": {
						Backend:   "scout",
						APIFamily: "openai",
						BaseURL:   srv.URL + "/v1",
						Model:     "test-model",
						APIKeyEnv: "TEST_SCOUT_API_KEY",
						Readonly:  true,
						Tools:     []string{"read"},
						MaxHeapMB: 64,
						MaxTurns:  4,
						TimeoutS:  15,
					},
				},
			},
			Guard:   &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			BaseEnv: map[string]string{"TEST_SCOUT_API_KEY": "test-scout-key"},
		})
		if err != nil {
			t.Fatal(err)
		}

		cmdRun, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "sleeper", Workdir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		scoutRun, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "scout", Workdir: t.TempDir(), Prompt: "block-until-close"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("scout close request never reached loopback server")
		}
		if err := mgr.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		for _, tc := range []struct {
			name  string
			runID string
		}{
			{name: "command", runID: cmdRun.RunID},
			{name: "scout", runID: scoutRun.RunID},
		} {
			got, err := mgr.Status(tc.runID)
			if err != nil || got.State != StateStopped || !got.Stopped || got.ExitState != procgroup.ExitProven {
				t.Fatalf("Close() %s status = state=%q stopped=%t exit_state=%q err=%v; want stopped/true/proven",
					tc.name, got.State, got.Stopped, got.ExitState, err)
			}
		}
	})
}

func TestManagerBoundedRunRetention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	writeSyntheticRun := func(t *testing.T, stateDir string, snap JobSnapshot) string {
		t.Helper()
		runsDir := filepath.Join(stateDir, "runs")
		runDir := filepath.Join(runsDir, snap.RunID)
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{stateDir, runsDir, runDir} {
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeMetaAtomic(filepath.Join(runDir, "meta.json"), snap); err != nil {
			t.Fatal(err)
		}
		return runDir
	}

	t.Run("in_memory_cap_preserves_disk_status_and_continue", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		curTime := baseTime
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     2,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   200,
				RunRetentionHours: 168,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				curTime = curTime.Add(time.Second)
				return curTime
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		var oldestID string
		for i := range 67 {
			snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
			if err != nil {
				t.Fatalf("run %d error = %v", i, err)
			}
			if i == 0 {
				oldestID = snap.RunID
			}
		}

		mgr.mu.Lock()
		inMem := len(mgr.runs)
		_, oldestInMem := mgr.runs[oldestID]
		mgr.mu.Unlock()
		if inMem != maxInMemoryFinishedRuns {
			t.Fatalf("len(mgr.runs) = %d, want %d", inMem, maxInMemoryFinishedRuns)
		}
		if oldestInMem {
			t.Fatalf("oldest run %s should have been evicted from memory", oldestID)
		}

		entries, err := os.ReadDir(filepath.Join(stateDir, "runs"))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 67 {
			t.Fatalf("disk runs = %d, want 67", len(entries))
		}
		loaded, err := mgr.Status(oldestID)
		if err != nil || loaded.RunID != oldestID || loaded.State != StateCompleted {
			t.Fatalf("Status(oldest) = %+v err=%v", loaded, err)
		}
		cont, err := mgr.Continue(context.Background(), ContinueRequest{ParentRunID: oldestID})
		if err != nil {
			t.Fatalf("Continue(oldest) error = %v", err)
		}
		cont, err = mgr.Wait(context.Background(), cont.RunID)
		if err != nil || cont.State != StateCompleted || cont.ParentRunID != oldestID {
			t.Fatalf("Wait(continued) = %+v err=%v", cont, err)
		}
	})

	t.Run("disk_count_and_age_limits", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		curTime := baseTime
		advance := func(d time.Duration) {
			mu.Lock()
			curTime = curTime.Add(d)
			mu.Unlock()
		}

		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     1,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   3,
				RunRetentionHours: 24,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				curTime = curTime.Add(time.Second)
				return curTime
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		ids := make([]string, 0, 5)
		for i := range 5 {
			snap, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
			if err != nil {
				t.Fatalf("run %d error = %v", i, err)
			}
			ids = append(ids, snap.RunID)
		}
		for _, oldID := range ids[:2] {
			if _, err := os.Stat(filepath.Join(stateDir, "runs", oldID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("excess old run %s still on disk: err=%v", oldID, err)
			}
		}
		for _, keptID := range ids[2:] {
			if _, err := os.Stat(filepath.Join(stateDir, "runs", keptID)); err != nil {
				t.Fatalf("recent run %s missing from disk: err=%v", keptID, err)
			}
		}

		// Advance past RunRetentionHours (24h); all 3 previously kept runs must expire.
		advance(25 * time.Hour)
		fresh, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if err != nil {
			t.Fatalf("fresh run error = %v", err)
		}
		for _, expiredID := range ids[2:] {
			if _, err := os.Stat(filepath.Join(stateDir, "runs", expiredID)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expired run %s still on disk: err=%v", expiredID, err)
			}
		}
		if _, err := os.Stat(filepath.Join(stateDir, "runs", fresh.RunID)); err != nil {
			t.Fatalf("fresh run %s missing from disk: err=%v", fresh.RunID, err)
		}
		mgr.mu.Lock()
		inMem := len(mgr.runs)
		mgr.mu.Unlock()
		if inMem != 1 {
			t.Fatalf("len(mgr.runs) after age pruning = %d, want 1", inMem)
		}
	})

	t.Run("protects_active_held_unproven_running_symlinks_and_unrelated", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		outsideDir := t.TempDir()
		keepFile := filepath.Join(outsideDir, "keep.txt")
		if err := os.WriteFile(keepFile, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		baseTime := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		oldFinished := baseTime.Add(time.Minute)
		var mu sync.Mutex
		curTime := baseTime
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     2,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   1,
				RunRetentionHours: 1,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok":      {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
					"sleeper": {Backend: "command", Command: []string{"/bin/sh", "-c", "sleep 10"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 20},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				curTime = curTime.Add(time.Second)
				return curTime
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		runningID := "100000000000000000000001"
		unprovenID := "100000000000000000000002"
		heldHookID := "100000000000000000000003"
		heldMarkerID := "100000000000000000000004"
		badMetaID := "100000000000000000000005"
		symlinkID := "100000000000000000000006"

		writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: runningID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateRunning, ExitCode: -1, ExitState: procgroup.ExitUnproven,
			ChangedPaths: []string{}, StartedAt: baseTime,
		})
		writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: unprovenID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateUnproven, ExitCode: -1, ExitState: procgroup.ExitUnproven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: heldHookID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateFailed, ExitCode: 0, ExitState: procgroup.ExitProven,
			Hooks:        HookDiag{PostExit: hooks.StatusFailed, TeardownHeld: true},
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: heldMarkerID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateCompleted, ExitCode: 0, ExitState: procgroup.ExitProven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})

		locksDir := filepath.Join(stateDir, "locks")
		if err := os.MkdirAll(locksDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locksDir, 0o700); err != nil {
			t.Fatal(err)
		}
		markerBody := fmt.Sprintf(`{"run_id":%q,"workdir":%q,"held_at":"2026-03-01T00:01:00Z","reason":"unproven_exit"}`+"\n", heldMarkerID, workDir)
		if err := os.WriteFile(filepath.Join(locksDir, "abc123.held.json"), []byte(markerBody), 0o600); err != nil {
			t.Fatal(err)
		}

		badMetaDir := filepath.Join(stateDir, "runs", badMetaID)
		if err := os.MkdirAll(badMetaDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badMetaDir, "meta.json"), []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		unrelatedFile := filepath.Join(stateDir, "runs", "README.txt")
		if err := os.WriteFile(unrelatedFile, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		unrelatedDir := filepath.Join(stateDir, "runs", "not-a-run!")
		if err := os.Mkdir(unrelatedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkPath := filepath.Join(stateDir, "runs", symlinkID)
		if err := os.Symlink(outsideDir, symlinkPath); err != nil {
			t.Fatal(err)
		}

		activeRun, err := mgr.Spawn(context.Background(), SpawnRequest{Role: "sleeper", Workdir: workDir})
		if err != nil {
			t.Fatal(err)
		}

		mu.Lock()
		curTime = baseTime.Add(5 * time.Hour)
		mu.Unlock()

		oldDone, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if err != nil {
			t.Fatal(err)
		}
		newDone, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := os.Stat(filepath.Join(stateDir, "runs", oldDone.RunID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("eligible older run %s should be pruned, err=%v", oldDone.RunID, err)
		}
		for _, protectedPath := range []string{
			filepath.Join(stateDir, "runs", newDone.RunID),
			filepath.Join(stateDir, "runs", activeRun.RunID),
			filepath.Join(stateDir, "runs", runningID),
			filepath.Join(stateDir, "runs", unprovenID),
			filepath.Join(stateDir, "runs", heldHookID),
			filepath.Join(stateDir, "runs", heldMarkerID),
			badMetaDir,
			unrelatedFile,
			unrelatedDir,
			symlinkPath,
			keepFile,
		} {
			if _, err := os.Lstat(protectedPath); err != nil {
				t.Fatalf("protected path %s missing: %v", protectedPath, err)
			}
		}
		mgr.mu.Lock()
		_, activeStillInMem := mgr.runs[activeRun.RunID]
		mgr.mu.Unlock()
		if !activeStillInMem {
			t.Fatalf("active run %s was evicted from memory", activeRun.RunID)
		}
		if _, err := mgr.Stop(activeRun.RunID); err != nil {
			t.Fatalf("Stop(activeRun) error = %v", err)
		}
	})

	t.Run("locks_read_error_skips_disk_pruning_fail_safely", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		oldFinished := baseTime.Add(time.Minute)
		oldID := "200000000000000000000001"
		oldDir := writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: oldID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateCompleted, ExitCode: 0, ExitState: procgroup.ExitProven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		// Replace locks/ directory with a regular file so os.ReadDir fails with ENOTDIR even as root.
		if err := os.WriteFile(filepath.Join(stateDir, "locks"), []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     1,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   1,
				RunRetentionHours: 1,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now:   func() time.Time { return baseTime.Add(5 * time.Hour) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		if _, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old run %s was pruned despite locks/ read error: %v", oldID, err)
		}
	})

	t.Run("cross_process_retention_lock_and_missing_parent", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		oldFinished := baseTime.Add(time.Minute)
		parentID := "300000000000000000000001"
		parentDir := writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: parentID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateCompleted, ExitCode: 0, ExitState: procgroup.ExitProven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		parentChild := filepath.Join(parentDir, "child")
		if err := os.Mkdir(parentChild, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parentChild, "session.jsonl"), []byte(`{"role":"assistant","content":"hi"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     1,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   1,
				RunRetentionHours: 1,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now:   func() time.Time { return baseTime.Add(5 * time.Hour) },
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		// While another process holds the shared retention read lock, pruning is skipped.
		releaseRead, err := sandbox.AcquireRetentionReadLock(stateDir)
		if err != nil {
			t.Fatalf("AcquireRetentionReadLock err = %v", err)
		}
		if _, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir}); err != nil {
			releaseRead()
			t.Fatal(err)
		}
		if _, err := os.Stat(parentDir); err != nil {
			releaseRead()
			t.Fatalf("expired parent %s was pruned while retention read lock held: %v", parentID, err)
		}
		releaseRead()

		// Once released, the next completed run prunes the expired parent directory.
		if _, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(parentDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expired parent %s should be pruned after read lock release, err=%v", parentID, err)
		}

		// copyParentSession fails closed with ErrRunNotFound when meta.json is gone.
		dstDir := t.TempDir()
		missingID := "300000000000000000000099"
		missingSession := filepath.Join(stateDir, "runs", missingID, "child", "session.jsonl")
		missingDst := filepath.Join(dstDir, "missing.jsonl")
		if err := copyParentSession(stateDir, missingID, missingSession, missingDst); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("copyParentSession(missing parent) err = %v, want ErrRunNotFound", err)
		}
		if _, err := os.Lstat(missingDst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("copyParentSession(missing parent) created destination file, err=%v", err)
		}

		// When parent meta.json exists without session.jsonl (e.g. command backend), succeed without creating dst.
		noSessID := "300000000000000000000002"
		noSessDir := writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: noSessID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateCompleted, ExitCode: 0, ExitState: procgroup.ExitProven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		noSessDst := filepath.Join(dstDir, "no-sess.jsonl")
		if err := copyParentSession(stateDir, noSessID, filepath.Join(noSessDir, "child", "session.jsonl"), noSessDst); err != nil {
			t.Fatalf("copyParentSession(existing parent without session) err = %v, want nil", err)
		}
		if _, err := os.Lstat(noSessDst); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("copyParentSession(no session) created destination file, err=%v", err)
		}

		// Existing parent with session.jsonl streams cleanly into dst.
		withSessID := "300000000000000000000003"
		withSessContent := []byte(`{"role":"assistant","content":"streamed"}` + "\n")
		withSessDir := writeSyntheticRun(t, stateDir, JobSnapshot{
			RunID: withSessID, Role: "ok", Backend: "command", Workdir: workDir,
			State: StateCompleted, ExitCode: 0, ExitState: procgroup.ExitProven,
			ChangedPaths: []string{}, StartedAt: baseTime, FinishedAt: &oldFinished,
		})
		withSessChild := filepath.Join(withSessDir, "child")
		if err := os.Mkdir(withSessChild, 0o700); err != nil {
			t.Fatal(err)
		}
		withSessSrc := filepath.Join(withSessChild, "session.jsonl")
		if err := os.WriteFile(withSessSrc, withSessContent, 0o600); err != nil {
			t.Fatal(err)
		}
		withSessDst := filepath.Join(dstDir, "streamed.jsonl")
		if err := copyParentSession(stateDir, withSessID, withSessSrc, withSessDst); err != nil {
			t.Fatalf("copyParentSession(streamed) err = %v", err)
		}
		gotBytes, err := os.ReadFile(withSessDst)
		if err != nil || !bytes.Equal(gotBytes, withSessContent) {
			t.Fatalf("streamed session = (%q, %v), want %q", gotBytes, err, withSessContent)
		}
	})

	t.Run("sync_wait_handoff_survives_eviction_and_disk_prune", func(t *testing.T) {
		t.Parallel()
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		curTime := baseTime
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     2,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   1,
				RunRetentionHours: 168,
				StateDir:          stateDir,
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				curTime = curTime.Add(time.Second)
				return curTime
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		// 1. Even after run A finishes, is evicted from mgr.runs, and is pruned from disk
		// by a newer run B, waitOrStopManaged on the live *managedRun still returns A's snapshot.
		mrA, snapA, err := mgr.spawnInternal(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		<-mrA.done
		snapB, err := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if err != nil || snapB.State != StateCompleted {
			t.Fatalf("RunSync(B) = (%+v, %v), want completed", snapB, err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "runs", snapA.RunID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("run A should be pruned from disk under MaxRetainedRuns=1, err=%v", err)
		}
		if _, err := mgr.Status(snapA.RunID); !errors.Is(err, ErrRunNotFound) {
			t.Fatalf("Status(A) err = %v, want ErrRunNotFound", err)
		}
		gotA, err := waitOrStopManaged(context.Background(), mrA)
		if err != nil || gotA.RunID != snapA.RunID || gotA.State != StateCompleted {
			t.Fatalf("waitOrStopManaged(mrA) = (%+v, %v), want completed %s", gotA, err, snapA.RunID)
		}

		// 2. Concurrent ContinueSync and RunSync under MaxRetainedRuns=1 both return completed snapshots.
		type syncRes struct {
			snap JobSnapshot
			err  error
		}
		resCh := make(chan syncRes, 2)
		go func() {
			s, e := mgr.ContinueSync(context.Background(), ContinueRequest{ParentRunID: snapB.RunID})
			resCh <- syncRes{snap: s, err: e}
		}()
		go func() {
			s, e := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
			resCh <- syncRes{snap: s, err: e}
		}()
		for range 2 {
			r := <-resCh
			if r.err != nil || r.snap.RunID == "" || r.snap.State != StateCompleted {
				t.Fatalf("concurrent sync run = (%+v, %v), want non-empty completed snapshot", r.snap, r.err)
			}
		}
	})

	t.Run("evicted_failed_post_exit_preserves_hook_error_on_wait_and_stop", func(t *testing.T) {
		t.Parallel()
		hookDir := t.TempDir()
		failHook := filepath.Join(hookDir, "post-fail.sh")
		if err := os.WriteFile(failHook, []byte("#!/bin/sh\necho post-exit-boom >&2\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(t.TempDir(), "state")
		workDir := t.TempDir()
		baseTime := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		curTime := baseTime
		mgr, err := NewManager(Options{
			Config: config.Config{
				MaxConcurrent:     1,
				MinAvailableMB:    64,
				MaxOutputBytes:    4096,
				GracePeriodMS:     500,
				MaxRetainedRuns:   1,
				RunRetentionHours: 168,
				StateDir:          stateDir,
				Hooks:             config.HooksConfig{PostExit: failHook, TimeoutS: 5},
				Roles: map[string]config.RoleConfig{
					"ok": {Backend: "command", Command: []string{"/bin/true"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
				},
			},
			Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
			Now: func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				curTime = curTime.Add(time.Second)
				return curTime
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })

		first, firstErr := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if !errors.Is(firstErr, hooks.ErrHookFailed) || !first.Hooks.TeardownHeld {
			t.Fatalf("first RunSync = (%+v, %v), want ErrHookFailed + TeardownHeld", first, firstErr)
		}
		second, secondErr := mgr.RunSync(context.Background(), SpawnRequest{Role: "ok", Workdir: workDir})
		if !errors.Is(secondErr, hooks.ErrHookFailed) || !second.Hooks.TeardownHeld {
			t.Fatalf("second RunSync = (%+v, %v), want ErrHookFailed + TeardownHeld", second, secondErr)
		}

		// First run is evicted from memory (keeping RAM bounded) while retained on disk.
		mgr.mu.Lock()
		inMem := len(mgr.runs)
		_, firstInMem := mgr.runs[first.RunID]
		mgr.mu.Unlock()
		if inMem != 1 || firstInMem {
			t.Fatalf("mgr.runs len=%d firstInMem=%t, want len=1 and first evicted", inMem, firstInMem)
		}
		if _, err := os.Stat(filepath.Join(stateDir, "runs", first.RunID, "meta.json")); err != nil {
			t.Fatalf("held first run meta.json missing from disk: %v", err)
		}

		wSnap, wErr := mgr.Wait(context.Background(), first.RunID)
		if !errors.Is(wErr, hooks.ErrHookFailed) || wSnap.State != StateFailed || wSnap.Hooks.PostExit != hooks.StatusFailed || !wSnap.Hooks.TeardownHeld {
			t.Fatalf("Wait(evicted failed post_exit) = (%+v, %v), want ErrHookFailed + failed + StatusFailed + TeardownHeld", wSnap, wErr)
		}
		sSnap, sErr := mgr.Stop(first.RunID)
		if !errors.Is(sErr, hooks.ErrHookFailed) || sSnap.State != StateFailed || sSnap.Hooks.PostExit != hooks.StatusFailed || !sSnap.Hooks.TeardownHeld {
			t.Fatalf("Stop(evicted failed post_exit) = (%+v, %v), want ErrHookFailed + failed + StatusFailed + TeardownHeld", sSnap, sErr)
		}
	})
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

func TestPiAssistantStopReasonClassification(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	cases := []struct {
		name           string
		backend        string
		events         string
		wantState      string
		wantErr        string
		wantStopReason string
		wantAssistErr  string
		wantReply      string
	}{
		{
			name:           "pi error stopReason fails closed",
			backend:        "pi",
			events:         `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"provider error 402"}}` + "\n",
			wantState:      StateFailed,
			wantErr:        "pi assistant message ended with stopReason=error",
			wantStopReason: "error",
			wantAssistErr:  "provider error 402",
			wantReply:      "",
		},
		{
			name:           "pi aborted stopReason fails closed",
			backend:        "pi",
			events:         `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"aborted","errorMessage":"request aborted"}}` + "\n",
			wantState:      StateFailed,
			wantErr:        "pi assistant message ended with stopReason=aborted",
			wantStopReason: "aborted",
			wantAssistErr:  "request aborted",
			wantReply:      "",
		},
		{
			name:    "pi transient error cleared by subsequent stop",
			backend: "pi",
			events: `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"transient 503"}}` + "\n" +
				`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"recovered"}],"stopReason":"stop"}}` + "\n",
			wantState:      StateCompleted,
			wantErr:        "",
			wantStopReason: "stop",
			wantAssistErr:  "",
			wantReply:      "recovered",
		},
		{
			name:           "command backend ignores pi stopReason",
			backend:        "command",
			events:         `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"ignored"}}` + "\n",
			wantState:      StateCompleted,
			wantErr:        "",
			wantStopReason: "error",
			wantAssistErr:  "ignored",
			wantReply:      "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := filepath.Join(t.TempDir(), "worker.sh")
			body := "#!/bin/sh\ncat <<'EOF'\n" + tc.events + "EOF\nexit 0\n"
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatalf("write script: %v", err)
			}
			role := config.RoleConfig{
				Backend:   tc.backend,
				Readonly:  true,
				MaxHeapMB: 128,
				TimeoutS:  10,
			}
			if tc.backend == "pi" {
				role.Binary = script
			} else {
				role.Command = []string{script}
			}
			mgr, err := NewManager(Options{
				Config: config.Config{
					MaxConcurrent:  1,
					MinAvailableMB: 1,
					MaxOutputBytes: 4096,
					GracePeriodMS:  1000,
					StateDir:       filepath.Join(t.TempDir(), "state"),
					Roles:          map[string]config.RoleConfig{"w": role},
				},
				Guard: &memguard.Guard{MinAvailableMB: 1, ReadMeminfo: enoughMem},
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			t.Cleanup(func() { _ = mgr.Close() })
			done, err := mgr.RunSync(t.Context(), SpawnRequest{Role: "w", Workdir: t.TempDir(), Prompt: "check"})
			if err != nil {
				t.Fatalf("RunSync: %v", err)
			}
			if done.State != tc.wantState || done.ExitCode != 0 || done.ExitState != procgroup.ExitProven {
				t.Fatalf("state/exit = (%s, %d, %s), want (%s, 0, proven)", done.State, done.ExitCode, done.ExitState, tc.wantState)
			}
			if done.Error != tc.wantErr {
				t.Fatalf("Error = %q, want %q", done.Error, tc.wantErr)
			}
			if done.AssistantStopReason != tc.wantStopReason || done.AssistantError != tc.wantAssistErr {
				t.Fatalf("assistant = (%q, %q), want (%q, %q)", done.AssistantStopReason, done.AssistantError, tc.wantStopReason, tc.wantAssistErr)
			}
			if done.FinalReply != tc.wantReply {
				t.Fatalf("FinalReply = %q, want %q", done.FinalReply, tc.wantReply)
			}
		})
	}
}
