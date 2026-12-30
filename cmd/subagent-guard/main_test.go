package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikomiel/subagent-guard/internal/buildinfo"
	"github.com/mikomiel/subagent-guard/internal/preflight"
	"github.com/mikomiel/subagent-guard/internal/runner"
	"github.com/mikomiel/subagent-guard/internal/sandbox"
)

func TestRun(t *testing.T) {
	t.Parallel()

	wantVersion := buildinfo.Version()

	tests := []struct {
		name        string
		args        []string
		wantCode    int
		wantVersion bool
		wantHelpOut bool
		wantErrOut  bool
	}{
		{
			name:        "double dash version flag",
			args:        []string{"--version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "single dash version flag",
			args:        []string{"-version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "version subcommand",
			args:        []string{"version"},
			wantCode:    0,
			wantVersion: true,
		},
		{
			name:        "double dash help flag",
			args:        []string{"--help"},
			wantCode:    0,
			wantHelpOut: true,
		},
		{
			name:        "short help flag",
			args:        []string{"-h"},
			wantCode:    0,
			wantHelpOut: true,
		},
		{
			name:       "no arguments",
			args:       nil,
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "unknown flag",
			args:       []string{"--unknown"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "unknown subcommand",
			args:       []string{"nope"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "version flag with extra args",
			args:       []string{"--version", "extra"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "version subcommand with extra args",
			args:       []string{"version", "extra"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "run missing required flags",
			args:       []string{"run"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "continue missing required flags",
			args:       []string{"continue", "--config", "x.json"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "status missing required flags",
			args:       []string{"status"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "unlock missing required flags",
			args:       []string{"unlock"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "check missing config",
			args:       []string{"check"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "doctor missing config",
			args:       []string{"doctor"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "status missing config",
			args:       []string{"status", "--all"},
			wantCode:   2,
			wantErrOut: true,
		},
		{
			name:       "mcp missing config and env",
			args:       []string{"mcp"},
			wantCode:   2,
			wantErrOut: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			got := run(context.Background(), tc.args, &stdout, &stderr)
			if got != tc.wantCode {
				t.Fatalf("run(%v) = %d, want %d (stdout=%q stderr=%q)",
					tc.args, got, tc.wantCode, stdout.String(), stderr.String())
			}

			if tc.wantVersion {
				if stderr.Len() != 0 {
					t.Fatalf("expected empty stderr, got %q", stderr.String())
				}
				raw := stdout.String()
				if strings.Count(raw, "\n") != 1 || !strings.HasSuffix(raw, "\n") {
					t.Fatalf("expected single-line JSON output, got %q", raw)
				}
				var parsed versionOutput
				if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
					t.Fatalf("invalid JSON %q: %v", raw, err)
				}
				if parsed.Name != "subagent-guard" || parsed.Version != wantVersion {
					t.Fatalf("parsed = %+v, want name=subagent-guard version=%q", parsed, wantVersion)
				}
				return
			}

			if tc.wantHelpOut {
				if stderr.Len() != 0 {
					t.Fatalf("expected empty stderr, got %q", stderr.String())
				}
				if !strings.Contains(stdout.String(), "Usage: subagent-guard") {
					t.Fatalf("expected usage on stdout, got %q", stdout.String())
				}
				return
			}

			if tc.wantErrOut {
				if stdout.Len() != 0 {
					t.Fatalf("expected empty stdout, got %q", stdout.String())
				}
				if stderr.Len() == 0 {
					t.Fatal("expected diagnostic message on stderr")
				}
			}
		})
	}
}

func TestRunStatusContinueCLI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux /proc/meminfo and POSIX shell")
	}
	t.Parallel()

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	workDir := filepath.Join(tmp, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	cfgJSON := fmt.Sprintf(`{
		"max_concurrent": 1,
		"min_available_mb": 64,
		"max_output_bytes": 4096,
		"grace_period_ms": 500,
		"state_dir": %q,
		"roles": {
			"echo": {
				"backend": "command",
				"command": ["/bin/sh", "-c", "echo '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":\"hello cli\"}}'"],
				"max_heap_mb": 64,
				"timeout_s": 10
			},
			"fail": {
				"backend": "command",
				"command": ["/bin/sh", "-c", "exit 3"],
				"max_heap_mb": 64,
				"timeout_s": 10
			}
		}
	}`, stateDir)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	code := run(context.Background(), []string{
		"run", "--config", cfgPath, "--role", "echo", "--workdir", workDir,
	}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("run echo = %d, stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	var first runner.JobSnapshot
	if err := json.Unmarshal(out.Bytes(), &first); err != nil {
		t.Fatalf("unmarshal run output: %v (%q)", err, out.String())
	}
	if first.State != runner.StateCompleted || first.FinalReply != "hello cli" || first.ChangedPaths == nil {
		t.Fatalf("unexpected run snapshot: %+v", first)
	}

	out.Reset()
	errBuf.Reset()
	code = run(context.Background(), []string{"status", "--config", cfgPath, "--run-id", first.RunID}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("status = %d, stderr=%q", code, errBuf.String())
	}
	var statusSnap runner.JobSnapshot
	if err := json.Unmarshal(out.Bytes(), &statusSnap); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if statusSnap.RunID != first.RunID || statusSnap.State != runner.StateCompleted {
		t.Fatalf("unexpected status snapshot: %+v", statusSnap)
	}

	out.Reset()
	errBuf.Reset()
	code = run(context.Background(), []string{"continue", "--config", cfgPath, "--run-id", first.RunID}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("continue = %d, stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	var contSnap runner.JobSnapshot
	if err := json.Unmarshal(out.Bytes(), &contSnap); err != nil {
		t.Fatalf("unmarshal continue: %v", err)
	}
	if contSnap.ParentRunID != first.RunID || contSnap.State != runner.StateCompleted {
		t.Fatalf("unexpected continue snapshot: %+v", contSnap)
	}

	out.Reset()
	errBuf.Reset()
	code = run(context.Background(), []string{"run", "--config", cfgPath, "--role", "fail", "--workdir", workDir}, &out, &errBuf)
	if code != 1 {
		t.Fatalf("run fail = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = run(context.Background(), []string{"status", "--config", cfgPath, "--run-id", "missing"}, &out, &errBuf)
	if code != 1 || errBuf.Len() == 0 {
		t.Fatalf("status missing = %d, stderr=%q", code, errBuf.String())
	}
}

func TestRunCancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var stdout, stderr bytes.Buffer
	got := run(ctx, []string{"--version"}, &stdout, &stderr)
	if got != 1 {
		t.Fatalf("run(cancelled) = %d, want 1", got)
	}
	if stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("unexpected streams stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestUnlockAndMCPCLI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux /proc/meminfo and POSIX shell")
	}
	t.Parallel()

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	workDir := filepath.Join(tmp, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	cfgJSON := fmt.Sprintf(`{
		"max_concurrent": 1,
		"min_available_mb": 64,
		"max_output_bytes": 4096,
		"grace_period_ms": 500,
		"state_dir": %q,
		"roles": {
			"echo": {
				"backend": "command",
				"command": ["/bin/sh", "-c", "echo '{\"type\":\"message_end\",\"message\":{\"role\":\"assistant\",\"content\":\"hi mcp\"}}'"],
				"readonly": true,
				"max_heap_mb": 64,
				"timeout_s": 10
			}
		}
	}`, stateDir)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Active cross-process flock must make subagent-guard unlock fail closed.
	activeLocker := sandbox.NewWriterLocker()
	activeHandle, err := activeLocker.Acquire(stateDir, workDir, false)
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := run(context.Background(), []string{"unlock", "--config", cfgPath, "--workdir", workDir}, &out, &errBuf); code != 1 {
		_ = activeHandle.Release()
		_ = activeLocker.Close()
		t.Fatalf("unlock during active flock = %d, want 1 (stderr=%q)", code, errBuf.String())
	}
	if err := activeHandle.Hold("run-stuck"); err != nil {
		_ = activeLocker.Close()
		t.Fatal(err)
	}
	if err := activeLocker.Close(); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"unlock", "--config", cfgPath, "--workdir", workDir}, &out, &errBuf); code != 0 {
		t.Fatalf("unlock = %d stderr=%q", code, errBuf.String())
	}
	var unlocked unlockOutput
	if err := json.Unmarshal(out.Bytes(), &unlocked); err != nil || !unlocked.Cleared {
		t.Fatalf("unexpected unlock output %q err=%v", out.String(), err)
	}

	// Verify runMCPWithTransport serves tools over in-memory transport.
	serverT, clientT := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errBuf.Reset()
	done := make(chan error, 1)
	go func() {
		done <- runMCPWithTransport(ctx, cfgPath, serverT, &errBuf)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "cli-test", Version: "0.0.1"}, nil)
	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		cancel()
		t.Fatalf("client.Connect() error = %v", err)
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 5 {
		_ = session.Close()
		cancel()
		t.Fatalf("ListTools() len=%d err=%v", len(tools.Tools), err)
	}
	_ = session.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runMCPWithTransport() error = %v", err)
	}
}

func TestCheckDoctorAndStatusAllCLI(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("doctor requires Linux /proc/meminfo")
	}
	t.Parallel()

	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	workDir := filepath.Join(tmp, "work")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hookPath := filepath.Join(tmp, "pre-start.sh")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "config.json")
	cfgJSON := fmt.Sprintf(`{
		"max_concurrent": 1,
		"min_available_mb": 64,
		"state_dir": %q,
		"hooks": {"pre_start": %q, "timeout_s": 5},
		"roles": {
			"echo": {
				"backend": "command",
				"command": ["/bin/sh", "-c", "echo '{''type'':''message_end'',''message'':{''role'':''assistant'',''content'':''ok''}}'"],
				"readonly": true,
				"max_heap_mb": 64,
				"timeout_s": 10
			}
		}
	}`, stateDir, hookPath)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := run(context.Background(), []string{"check", "--config", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	var checkReport preflight.Report
	if err := json.Unmarshal(out.Bytes(), &checkReport); err != nil {
		t.Fatalf("unmarshal check report: %v", err)
	}
	if !checkReport.OK || checkReport.Mode != preflight.ModeCheck {
		t.Fatalf("unexpected check report: %+v", checkReport)
	}
	if errBuf.Len() != 0 {
		t.Fatalf("check wrote stderr: %q", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"doctor", "--config", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	var doctorReport preflight.Report
	if err := json.Unmarshal(out.Bytes(), &doctorReport); err != nil {
		t.Fatalf("unmarshal doctor report: %v", err)
	}
	if !doctorReport.OK || doctorReport.Mode != preflight.ModeDoctor {
		t.Fatalf("unexpected doctor report: %+v", doctorReport)
	}

	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"run", "--config", cfgPath, "--role", "echo", "--workdir", workDir}, &out, &errBuf); code != 0 {
		t.Fatalf("run = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"status", "--config", cfgPath, "--all"}, &out, &errBuf); code != 0 {
		t.Fatalf("status --all = %d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	var list statusListOutput
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal status list: %v (out=%q)", err, out.String())
	}
	if len(list.Runs) != 1 || list.Runs[0].State != runner.StateCompleted {
		t.Fatalf("unexpected runs: %+v", list.Runs)
	}
	if len(list.Roles) != 1 || list.Roles[0].Name != "echo" || list.Roles[0].Tools == nil {
		t.Fatalf("unexpected roles: %+v", list.Roles)
	}

	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"status", "--config", cfgPath}, &out, &errBuf); code != 0 {
		t.Fatalf("status without --run-id = %d stderr=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"status", "--config", cfgPath, "--run-id", list.Runs[0].RunID, "--all"}, &out, &errBuf); code != 2 {
		t.Fatalf("status with --run-id and --all = %d, want 2", code)
	}

	missingHookCfg := filepath.Join(tmp, "missing-hook.json")
	if err := os.WriteFile(missingHookCfg, []byte(fmt.Sprintf(`{
		"min_available_mb": 64,
		"state_dir": %q,
		"hooks": {"pre_start": %q},
		"roles": {"echo": {"backend": "command", "command": ["/bin/sh", "-c", "true"], "max_heap_mb": 64}}
	}`, stateDir, filepath.Join(tmp, "absent-hook"))), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := run(context.Background(), []string{"check", "--config", missingHookCfg}, &out, &errBuf); code != 1 {
		t.Fatalf("check missing hook = %d, want 1 (stdout=%q stderr=%q)", code, out.String(), errBuf.String())
	}
	var failed preflight.Report
	if err := json.Unmarshal(out.Bytes(), &failed); err != nil {
		t.Fatalf("unmarshal failed check report: %v", err)
	}
	if failed.OK {
		t.Fatalf("failed report marked OK: %+v", failed)
	}
	found := false
	for _, c := range failed.Checks {
		if c.Name == "hooks.pre_start" && !c.OK {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing hooks.pre_start failure: %+v", failed.Checks)
	}
}
