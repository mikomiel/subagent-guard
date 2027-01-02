package mcpserver

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/memguard"
	"github.com/mikomiel/subagent-guard/internal/procgroup"
	"github.com/mikomiel/subagent-guard/internal/runner"
)

func enoughMem() ([]byte, error) {
	return []byte("MemAvailable: 8388608 kB\n"), nil
}

func connectInMemory(t *testing.T, svc service, stderr *bytes.Buffer) *mcp.ClientSession {
	t.Helper()
	server := newServer(&mcp.Implementation{Name: "subagent-guard", Version: "test"}, svc, stderr)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	serverT, clientT := mcp.NewInMemoryTransports()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, serverT)
	}()

	session, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		cancel()
		t.Fatalf("client.Connect() error = %v", err)
	}
	t.Cleanup(func() {
		_ = session.Close()
		cancel()
		<-done
	})
	return session
}

func callText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return ""
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return tc.Text
	}
	return ""
}

func TestListToolsContractAndNoPrivilegedFields(t *testing.T) {
	t.Parallel()

	mgr, err := runner.NewManager(runner.Options{
		Config: config.Config{
			MaxConcurrent:  2,
			MinAvailableMB: 64,
			MaxOutputBytes: 4096,
			GracePeriodMS:  500,
			StateDir:       filepath.Join(t.TempDir(), "state"),
			Roles: map[string]config.RoleConfig{
				"scout": {Backend: "pi", Readonly: true, Tools: []string{"read"}, MaxHeapMB: 256, TimeoutS: 60},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	var stderr bytes.Buffer
	session := connectInMemory(t, mgr, &stderr)

	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	names := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
		schemaBytes, merr := jsonv2.Marshal(tool.InputSchema)
		if merr != nil {
			t.Fatalf("marshal schema for %s: %v", tool.Name, merr)
		}
		schema := string(schemaBytes)
		for _, forbidden := range []string{`"config"`, `"config_path"`, `"command"`, `"bwrap_path"`, `"hooks"`} {
			if strings.Contains(schema, forbidden) {
				t.Fatalf("tool %s schema exposed privileged field %s: %s", tool.Name, forbidden, schema)
			}
		}
	}
	slices.Sort(names)
	want := []string{"subagent_continue", "subagent_spawn", "subagent_status", "subagent_stop", "subagent_wait"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestMCPFanOutWaitContinueStopAndSeparation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	workDir := t.TempDir()
	cfg := config.Config{
		MaxConcurrent:  3,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  500,
		StateDir:       filepath.Join(t.TempDir(), "state"),
		Roles: map[string]config.RoleConfig{
			"scout": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", `echo '{"type":"message_end","message":{"role":"assistant","content":"scout reply"}}'`},
				Readonly:  true,
				Tools:     []string{"read"},
				MaxHeapMB: 128,
				TimeoutS:  10,
			},
			"slow": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "sleep 2"},
				Readonly:  true,
				MaxHeapMB: 128,
				TimeoutS:  10,
			},
			"writer": {
				Backend:   "command",
				Command:   []string{"/bin/sh", "-c", "sleep 2"},
				Readonly:  false,
				MaxHeapMB: 128,
				TimeoutS:  10,
			},
		},
	}

	mgr, err := runner.NewManager(runner.Options{
		Config: cfg,
		Guard:  &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	var stderr bytes.Buffer
	session := connectInMemory(t, mgr, &stderr)

	// Parallel fan-out: spawn 2 scouts (1 fast, 1 slow).
	s1Res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_spawn",
		Arguments: map[string]any{"role": "scout", "workdir": workDir, "prompt": "check"},
	})
	if err != nil || s1Res.IsError {
		t.Fatalf("spawn scout1: err=%v res=%s", err, callText(s1Res))
	}
	var s1Env RunEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(s1Res)), &s1Env); err != nil {
		t.Fatalf("unmarshal s1: %v", err)
	}
	if !s1Env.WorkerOutput.Untrusted {
		t.Fatalf("expected worker_output.untrusted=true: %+v", s1Env)
	}

	s2Res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_spawn",
		Arguments: map[string]any{"role": "slow", "workdir": workDir},
	})
	if err != nil || s2Res.IsError {
		t.Fatalf("spawn slow: err=%v res=%s", err, callText(s2Res))
	}
	var s2Env RunEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(s2Res)), &s2Env); err != nil {
		t.Fatalf("unmarshal s2: %v", err)
	}

	// subagent_wait mode=any returns promptly when scout1 finishes.
	anyRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_wait",
		Arguments: map[string]any{"run_ids": []string{s1Env.RunID, s2Env.RunID}, "mode": "any", "timeout_ms": 5000},
	})
	if err != nil || anyRes.IsError {
		t.Fatalf("wait any: err=%v res=%s", err, callText(anyRes))
	}
	var anyEnv WaitEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(anyRes)), &anyEnv); err != nil {
		t.Fatalf("unmarshal wait any: %v", err)
	}
	if anyEnv.TimedOut || anyEnv.Mode != "any" || len(anyEnv.Runs) != 2 {
		t.Fatalf("unexpected wait any envelope: %+v", anyEnv)
	}
	foundFast := false
	for _, r := range anyEnv.Runs {
		if r.RunID == s1Env.RunID && r.State == runner.StateCompleted && r.WorkerOutput.FinalReply == "scout reply" &&
			r.WorkerOutput.Turns == 1 && r.WorkerOutput.Untrusted && r.SupervisorEvidence.ExitState == procgroup.ExitProven {
			foundFast = true
		}
	}
	if !foundFast {
		t.Fatalf("wait any did not include completed scout1 with separated envelope: %+v", anyEnv.Runs)
	}
	// Verify turns, last_tool, and usage live strictly under worker_output, not supervisor_evidence.
	var rawWait map[string]any
	if err := jsonv2.Unmarshal([]byte(callText(anyRes)), &rawWait); err != nil {
		t.Fatalf("unmarshal raw wait: %v", err)
	}
	for _, item := range rawWait["runs"].([]any) {
		ev := item.(map[string]any)["supervisor_evidence"].(map[string]any)
		for _, forbidden := range []string{"turns", "last_tool", "usage"} {
			if _, exists := ev[forbidden]; exists {
				t.Fatalf("supervisor_evidence must not include untrusted worker field %q: %v", forbidden, ev)
			}
		}
		wo := item.(map[string]any)["worker_output"].(map[string]any)
		for _, required := range []string{"turns", "last_tool", "usage", "untrusted"} {
			if _, exists := wo[required]; !exists {
				t.Fatalf("worker_output missing field %q: %v", required, wo)
			}
		}
	}

	// subagent_wait timeout_ms returns timed_out=true with IsError=false.
	toRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_wait",
		Arguments: map[string]any{"run_id": s2Env.RunID, "mode": "all", "timeout_ms": 50},
	})
	if err != nil || toRes.IsError {
		t.Fatalf("wait timeout: err=%v isErr=%t text=%s", err, toRes.IsError, callText(toRes))
	}
	var toEnv WaitEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(toRes)), &toEnv); err != nil {
		t.Fatalf("unmarshal timeout env: %v", err)
	}
	if !toEnv.TimedOut || len(toEnv.Runs) != 1 || !toEnv.Runs[0].TimedOut {
		t.Fatalf("expected timed_out=true, got %+v", toEnv)
	}

	// subagent_stop settles slow run.
	stopRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_stop",
		Arguments: map[string]any{"run_id": s2Env.RunID},
	})
	if err != nil || stopRes.IsError {
		t.Fatalf("stop slow: err=%v text=%s", err, callText(stopRes))
	}
	var stopEnv RunEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(stopRes)), &stopEnv); err != nil {
		t.Fatalf("unmarshal stop: %v", err)
	}
	if stopEnv.State != runner.StateStopped || stopEnv.SupervisorEvidence.ExitState != procgroup.ExitProven {
		t.Fatalf("unexpected stop envelope: %+v", stopEnv)
	}

	// subagent_continue resumes proven scout1.
	contRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_continue",
		Arguments: map[string]any{"run_id": s1Env.RunID, "prompt": "follow up"},
	})
	if err != nil || contRes.IsError {
		t.Fatalf("continue: err=%v text=%s", err, callText(contRes))
	}
	var contEnv RunEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(contRes)), &contEnv); err != nil {
		t.Fatalf("unmarshal continue: %v", err)
	}
	allRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_wait",
		Arguments: map[string]any{"run_ids": []string{contEnv.RunID}, "mode": "all", "timeout_ms": 5000},
	})
	if err != nil || allRes.IsError {
		t.Fatalf("wait all continue: err=%v text=%s", err, callText(allRes))
	}
	var allEnv WaitEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(allRes)), &allEnv); err != nil {
		t.Fatalf("unmarshal wait all: %v", err)
	}
	if allEnv.TimedOut || allEnv.Runs[0].ParentRunID != s1Env.RunID || allEnv.Runs[0].State != runner.StateCompleted {
		t.Fatalf("unexpected continued wait result: %+v", allEnv)
	}

	// subagent_status (list with roles, and single).
	listRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_status",
		Arguments: map[string]any{},
	})
	if err != nil || listRes.IsError {
		t.Fatalf("status list: err=%v text=%s", err, callText(listRes))
	}
	var listEnv StatusListEnvelope
	if err := jsonv2.Unmarshal([]byte(callText(listRes)), &listEnv); err != nil {
		t.Fatalf("unmarshal status list: %v", err)
	}
	if len(listEnv.Roles) != 3 || len(listEnv.Runs) < 3 {
		t.Fatalf("unexpected status list: roles=%d runs=%d", len(listEnv.Roles), len(listEnv.Runs))
	}

	// Writer lock refusal.
	w1Res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_spawn",
		Arguments: map[string]any{"role": "writer", "workdir": workDir},
	})
	if err != nil || w1Res.IsError {
		t.Fatalf("spawn writer1: err=%v text=%s", err, callText(w1Res))
	}
	var w1Env RunEnvelope
	_ = jsonv2.Unmarshal([]byte(callText(w1Res)), &w1Env)
	w2Res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_spawn",
		Arguments: map[string]any{"role": "writer", "workdir": workDir},
	})
	if err != nil || !w2Res.IsError || !strings.Contains(callText(w2Res), "WRITER_LOCK_HELD") {
		t.Fatalf("expected WRITER_LOCK_HELD, err=%v isErr=%t text=%s", err, w2Res.IsError, callText(w2Res))
	}
	_, _ = session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_stop",
		Arguments: map[string]any{"run_id": w1Env.RunID},
	})

	// Invalid input rejections.
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{name: "unknown field", tool: "subagent_spawn", args: map[string]any{"role": "scout", "workdir": workDir, "command": "/bin/sh"}},
		{name: "wait missing ids", tool: "subagent_wait", args: map[string]any{}},
		{name: "wait bad mode", tool: "subagent_wait", args: map[string]any{"run_id": s1Env.RunID, "mode": "bogus"}},
		{name: "wait bad timeout", tool: "subagent_wait", args: map[string]any{"run_id": s1Env.RunID, "timeout_ms": 5}},
		{name: "wait float timeout", tool: "subagent_wait", args: map[string]any{"run_id": s1Env.RunID, "timeout_ms": 100.5}},
		{name: "stop missing run_id", tool: "subagent_stop", args: map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, callErr := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			if callErr != nil || !res.IsError || !strings.Contains(callText(res), "INPUT_INVALID") {
				t.Fatalf("%s: err=%v isErr=%t text=%s", tc.name, callErr, res.IsError, callText(res))
			}
		})
	}
}

func TestMCPMaxConcurrencyRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell")
	}
	t.Parallel()

	workDir := t.TempDir()
	mgr, err := runner.NewManager(runner.Options{
		Config: config.Config{
			MaxConcurrent:  1,
			MinAvailableMB: 64,
			MaxOutputBytes: 1024,
			GracePeriodMS:  300,
			StateDir:       filepath.Join(t.TempDir(), "state"),
			Roles: map[string]config.RoleConfig{
				"s": {Backend: "command", Command: []string{"/bin/sh", "-c", "sleep 2"}, Readonly: true, MaxHeapMB: 64, TimeoutS: 10},
			},
		},
		Guard: &memguard.Guard{MinAvailableMB: 64, ReadMeminfo: enoughMem},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	var stderr bytes.Buffer
	session := connectInMemory(t, mgr, &stderr)

	r1, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "subagent_spawn", Arguments: map[string]any{"role": "s", "workdir": workDir}})
	if err != nil || r1.IsError {
		t.Fatalf("first spawn failed: err=%v text=%s", err, callText(r1))
	}
	var env RunEnvelope
	_ = jsonv2.Unmarshal([]byte(callText(r1)), &env)

	r2, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "subagent_spawn", Arguments: map[string]any{"role": "s", "workdir": workDir}})
	if err != nil || !r2.IsError || !strings.Contains(callText(r2), "MAX_CONCURRENT") {
		t.Fatalf("expected MAX_CONCURRENT, err=%v isErr=%t text=%s", err, r2.IsError, callText(r2))
	}
	_, _ = session.CallTool(t.Context(), &mcp.CallToolParams{Name: "subagent_stop", Arguments: map[string]any{"run_id": env.RunID}})
}

type panickingService struct{}

func (panickingService) Spawn(context.Context, runner.SpawnRequest) (runner.JobSnapshot, error) {
	panic("synthetic spawn boom")
}
func (panickingService) Continue(context.Context, runner.ContinueRequest) (runner.JobSnapshot, error) {
	return runner.JobSnapshot{}, errors.New("unused")
}
func (panickingService) Status(string) (runner.JobSnapshot, error) {
	return runner.JobSnapshot{
		RunID:        "abc123",
		Role:         "scout",
		Backend:      "command",
		Workdir:      filepath.Clean("/workspace/example"),
		State:        runner.StateCompleted,
		ExitState:    procgroup.ExitProven,
		StartedAt:    time.Now().UTC(),
		ChangedPaths: []string{},
	}, nil
}
func (panickingService) List() ([]runner.JobSnapshot, error) { return []runner.JobSnapshot{}, nil }
func (panickingService) Wait(context.Context, string) (runner.JobSnapshot, error) {
	panic("synthetic wait boom")
}
func (panickingService) Stop(string) (runner.JobSnapshot, error) { return runner.JobSnapshot{}, nil }
func (panickingService) Roles() map[string]config.RoleConfig     { return map[string]config.RoleConfig{} }

type staleService struct{ panickingService }

func (staleService) Wait(_ context.Context, id string) (runner.JobSnapshot, error) {
	return runner.JobSnapshot{RunID: id, State: runner.StateRunning, ChangedPaths: []string{}}, runner.ErrRunNotLive
}

func TestMCPPanicRecoveryAndStaleWait(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer
	session := connectInMemory(t, panickingService{}, &stderr)

	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_spawn",
		Arguments: map[string]any{"role": "scout", "workdir": os.TempDir()},
	})
	if err != nil || !res.IsError || !strings.Contains(callText(res), "INTERNAL_ERROR") {
		t.Fatalf("expected recovered INTERNAL_ERROR, err=%v isErr=%t text=%s", err, res.IsError, callText(res))
	}
	if !strings.Contains(stderr.String(), "mcp tool panic") {
		t.Fatalf("expected panic logged to stderr, got %q", stderr.String())
	}

	// Panic inside waitForRuns goroutine must also recover and keep the session alive.
	waitRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_wait",
		Arguments: map[string]any{"run_id": "abc123", "timeout_ms": 1000},
	})
	if err != nil || !waitRes.IsError || !strings.Contains(callText(waitRes), "INTERNAL_ERROR") {
		t.Fatalf("expected recovered wait INTERNAL_ERROR, err=%v isErr=%t text=%s", err, waitRes.IsError, callText(waitRes))
	}
	if !strings.Contains(stderr.String(), "mcp wait goroutine panic") {
		t.Fatalf("expected wait panic logged to stderr, got %q", stderr.String())
	}

	// Session remains usable after both panics.
	okRes, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_status",
		Arguments: map[string]any{"run_id": "abc123"},
	})
	if err != nil || okRes.IsError {
		t.Fatalf("session dead after panic recovery: err=%v text=%s", err, callText(okRes))
	}

	// Stale on-disk running run fails closed with RUN_NOT_LIVE.
	staleSession := connectInMemory(t, staleService{}, &stderr)
	staleRes, err := staleSession.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "subagent_wait",
		Arguments: map[string]any{"run_id": "stale123", "timeout_ms": 1000},
	})
	if err != nil || !staleRes.IsError || !strings.Contains(callText(staleRes), "RUN_NOT_LIVE") {
		t.Fatalf("expected RUN_NOT_LIVE, err=%v isErr=%t text=%s", err, staleRes.IsError, callText(staleRes))
	}
}

func TestWorkerOutputIsolatesAssistantError(t *testing.T) {
	t.Parallel()

	snap := runner.JobSnapshot{
		RunID:               "err123",
		Role:                "researcher",
		Backend:             "pi",
		Workdir:             "/tmp/synthetic",
		State:               runner.StateFailed,
		ExitCode:            0,
		ExitState:           procgroup.ExitProven,
		Error:               "pi assistant message ended with stopReason=error",
		AssistantStopReason: "error",
		AssistantError:      "untrusted provider message",
	}
	env := toRunEnvelope(snap, false)
	if env.SupervisorEvidence.Error != "pi assistant message ended with stopReason=error" {
		t.Fatalf("unexpected supervisor error: %q", env.SupervisorEvidence.Error)
	}
	if strings.Contains(env.SupervisorEvidence.Error, "untrusted provider message") {
		t.Fatalf("untrusted assistant error leaked into supervisor_evidence: %+v", env.SupervisorEvidence)
	}
	if !env.WorkerOutput.Untrusted || env.WorkerOutput.AssistantStopReason != "error" || env.WorkerOutput.AssistantError != "untrusted provider message" {
		t.Fatalf("unexpected worker_output: %+v", env.WorkerOutput)
	}

	clean := toRunEnvelope(runner.JobSnapshot{RunID: "ok123", State: runner.StateCompleted}, false)
	encoded, err := jsonv2.Marshal(clean)
	if err != nil {
		t.Fatalf("marshal clean envelope: %v", err)
	}
	if strings.Contains(string(encoded), "assistant_stop_reason") || strings.Contains(string(encoded), "assistant_error") {
		t.Fatalf("expected empty assistant error fields omitted: %s", encoded)
	}
}
