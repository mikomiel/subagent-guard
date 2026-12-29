package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
)

func requireLiveBwrap(t *testing.T) {
	t.Helper()
	if os.Getenv("SUBAGENT_GUARD_LIVE_BWRAP_TESTS") != "1" {
		t.Skip("set SUBAGENT_GUARD_LIVE_BWRAP_TESTS=1 in a disposable VM to run live bwrap tests")
	}
}

func TestLiveBwrapConfinement(t *testing.T) {
	requireLiveBwrap(t)

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	stateDir := filepath.Join(tmp, "state")
	secretFile := filepath.Join(tmp, "host-secret.txt")
	if err := os.MkdirAll(filepath.Join(workDir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretFile, []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(stateDir, "runs", "live")
	childDir := filepath.Join(runDir, "child")
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stageDir, cleanup, err := StageRoleConfig(runDir, "writer", config.RoleConfig{Backend: "command", MaxHeapMB: 128, TimeoutS: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()

	planner := &Planner{}

	t.Run("git dir write fails EROFS", func(t *testing.T) {
		plan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", "touch .git/blocked"},
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), plan.Argv[0], plan.Argv[1:]...)
		out, runErr := cmd.CombinedOutput()
		if runErr == nil || !strings.Contains(strings.ToLower(string(out)), "read-only") {
			t.Fatalf("expected EROFS writing .git, err=%v out=%q", runErr, string(out))
		}
	})

	t.Run("unlisted host path is ENOENT", func(t *testing.T) {
		plan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", "test ! -e " + secretFile},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.CommandContext(t.Context(), plan.Argv[0], plan.Argv[1:]...).Run(); err != nil {
			t.Fatalf("expected unlisted host file absent inside sandbox: %v", err)
		}
	})

	t.Run("writer edits worktree while scout gets EROFS", func(t *testing.T) {
		writerPlan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: false, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", "echo ok > edit.txt"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := exec.CommandContext(t.Context(), writerPlan.Argv[0], writerPlan.Argv[1:]...).Run(); err != nil {
			t.Fatalf("writer failed: %v", err)
		}

		scoutPlan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", "echo no > scout.txt"},
		})
		if err != nil {
			t.Fatal(err)
		}
		out, runErr := exec.CommandContext(t.Context(), scoutPlan.Argv[0], scoutPlan.Argv[1:]...).CombinedOutput()
		if runErr == nil || !strings.Contains(strings.ToLower(string(out)), "read-only") {
			t.Fatalf("expected scout EROFS, err=%v out=%q", runErr, string(out))
		}
	})

	t.Run("stop reaps sandbox descendants", func(t *testing.T) {
		plan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail"},
			Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", "sleep 60 & wait"},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, plan.Argv[0], plan.Argv[1:]...)
		res, _ := procgroup.Run(cmd, 200*time.Millisecond)
		if !res.Stopped || res.ExitState != procgroup.ExitProven {
			t.Fatalf("expected stopped proven exit, got %+v", res)
		}
	})
}
