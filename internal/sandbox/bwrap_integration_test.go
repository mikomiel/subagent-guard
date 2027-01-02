package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
		cmd.Env = plan.Env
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
		cmd := exec.CommandContext(t.Context(), plan.Argv[0], plan.Argv[1:]...)
		cmd.Env = plan.Env
		if err := cmd.Run(); err != nil {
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
		writerCmd := exec.CommandContext(t.Context(), writerPlan.Argv[0], writerPlan.Argv[1:]...)
		writerCmd.Env = writerPlan.Env
		if err := writerCmd.Run(); err != nil {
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
		scoutCmd := exec.CommandContext(t.Context(), scoutPlan.Argv[0], scoutPlan.Argv[1:]...)
		scoutCmd.Env = scoutPlan.Env
		out, runErr := scoutCmd.CombinedOutput()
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
		cmd.Env = plan.Env
		res, _ := procgroup.Run(cmd, 200*time.Millisecond)
		if !res.Stopped || res.ExitState != procgroup.ExitProven {
			t.Fatalf("expected stopped proven exit, got %+v", res)
		}
	})

	t.Run("allowlisted env reaches worker without appearing in bwrap argv", func(t *testing.T) {
		plan, err := planner.Plan(PlanRequest{
			Sandbox: config.SandboxConfig{
				Enabled:      true,
				Fallback:     "fail",
				EnvAllowlist: []string{"ALLOWED_SECRET"},
			},
			Role:       config.RoleConfig{Backend: "command", Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     runDir,
			StageDir:   stageDir,
			ChildDir:   childDir,
			WorkerArgv: []string{"/bin/sh", "-c", `printf 'a=%s u=%s h=%s t=%s' "${ALLOWED_SECRET:-}" "${UNLISTED_SECRET:-}" "${HOME:-}" "${TMPDIR:-}"`},
			HostEnv: []string{
				"PATH=/usr/bin:/bin",
				"ALLOWED_SECRET=synthetic-bwrap-val",
				"UNLISTED_SECRET=must-not-leak",
				"HOME=/unexpected",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(plan.Argv, "ALLOWED_SECRET") || slices.Contains(plan.Argv, "synthetic-bwrap-val") {
			t.Fatalf("allowlisted env leaked into bwrap argv: %v", plan.Argv)
		}
		cmd := exec.CommandContext(t.Context(), plan.Argv[0], plan.Argv[1:]...)
		cmd.Env = plan.Env
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("sandbox command failed: err=%v out=%q", runErr, string(out))
		}
		want := "a=synthetic-bwrap-val u= h=" + ContainerHome + " t=/tmp"
		if string(out) != want {
			t.Fatalf("worker env output = %q, want %q", string(out), want)
		}
	})

	t.Run("pi agent dir tmpfs allows auth.json lock while keeping staged files immutable", func(t *testing.T) {
		piRunDir := filepath.Join(stateDir, "runs", "live-pi")
		piChildDir := filepath.Join(piRunDir, "child")
		if err := os.MkdirAll(piChildDir, 0o700); err != nil {
			t.Fatal(err)
		}
		modelsPath := filepath.Join(tmp, "models.json")
		const modelsBody = "{\"providers\":{}}\n"
		if err := os.WriteFile(modelsPath, []byte(modelsBody), 0o600); err != nil {
			t.Fatal(err)
		}
		piStageDir, piCleanup, err := StageRoleConfigWithModels(
			piRunDir,
			"pi-role",
			config.RoleConfig{Backend: "pi", Binary: "/bin/sh", MaxHeapMB: 128, TimeoutS: 10},
			modelsPath,
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = piCleanup() }()

		origRole, err := os.ReadFile(filepath.Join(piStageDir, "role.json"))
		if err != nil {
			t.Fatal(err)
		}
		origModels, err := os.ReadFile(filepath.Join(piStageDir, "models.json"))
		if err != nil {
			t.Fatal(err)
		}

		script := strings.Join([]string{
			`set -eu`,
			`printf '{}' > "$PI_CODING_AGENT_DIR/auth.json"`,
			`mkdir "$PI_CODING_AGENT_DIR/auth.json.lock"`,
			`test -s "$PI_CODING_AGENT_DIR/role.json"`,
			`test -s "$PI_CODING_AGENT_DIR/models.json"`,
			`if (echo x > "$PI_CODING_AGENT_DIR/models.json") 2>/dev/null; then exit 1; fi`,
			`if (echo x > "$PI_CODING_AGENT_DIR/role.json") 2>/dev/null; then exit 1; fi`,
			`if rm -f "$PI_CODING_AGENT_DIR/models.json" 2>/dev/null; then exit 1; fi`,
			`if rm -f "$PI_CODING_AGENT_DIR/role.json" 2>/dev/null; then exit 1; fi`,
			`echo ok`,
		}, "; ")
		plan, err := planner.Plan(PlanRequest{
			Sandbox:    config.SandboxConfig{Enabled: true, Fallback: "fail", PiModelsPath: modelsPath},
			Role:       config.RoleConfig{Backend: "pi", Binary: "/bin/sh", Readonly: true, MaxHeapMB: 128},
			Workdir:    workDir,
			StateDir:   stateDir,
			RunDir:     piRunDir,
			StageDir:   piStageDir,
			ChildDir:   piChildDir,
			WorkerArgv: []string{"/bin/sh", "-c", script},
		})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), plan.Argv[0], plan.Argv[1:]...)
		cmd.Env = plan.Env
		out, runErr := cmd.CombinedOutput()
		if runErr != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Fatalf("pi tmpfs check failed: err=%v out=%q", runErr, string(out))
		}
		if _, err := os.Lstat(filepath.Join(piStageDir, "auth.json")); !os.IsNotExist(err) {
			t.Fatalf("auth.json leaked onto host stage dir: err=%v", err)
		}
		afterRole, err := os.ReadFile(filepath.Join(piStageDir, "role.json"))
		if err != nil || string(afterRole) != string(origRole) {
			t.Fatalf("role.json changed on host: err=%v", err)
		}
		afterModels, err := os.ReadFile(filepath.Join(piStageDir, "models.json"))
		if err != nil || string(afterModels) != string(origModels) {
			t.Fatalf("models.json changed on host: err=%v", err)
		}
	})
}
