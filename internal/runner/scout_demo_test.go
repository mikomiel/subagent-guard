package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/subagent-guard/internal/config"
	"github.com/mikomiel/subagent-guard/internal/memguard"
)

// TestScoutDemoEndToEnd runs the pure-Go scout backend against a loopback
// OpenAI-compatible stub. It needs no model provider, external network, or Pi
// installation and is exercised by the demo workflow.
func TestScoutDemoEndToEnd(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("demo scout note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(body), `"role":"tool"`) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"note.txt\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}`))
			return
		}
		if !strings.Contains(string(body), "demo scout note") {
			http.Error(w, "tool result did not contain the synthetic note", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"demo scout read note.txt"}}],"usage":{"prompt_tokens":18,"completion_tokens":5,"total_tokens":23}}`))
	}))
	t.Cleanup(srv.Close)

	cfg := config.Config{
		MaxConcurrent:  1,
		MinAvailableMB: 64,
		MaxOutputBytes: 4096,
		GracePeriodMS:  500,
		StateDir:       filepath.Join(t.TempDir(), "state"),
		Roles: map[string]config.RoleConfig{
			"scout": {
				Backend:   "scout",
				APIFamily: "openai",
				BaseURL:   srv.URL + "/v1",
				Model:     "example-model",
				Readonly:  true,
				Tools:     []string{"read"},
				MaxHeapMB: 64,
				MaxTurns:  4,
				TimeoutS:  15,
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
	defer func() { _ = mgr.Close() }()

	snap, err := mgr.RunSync(context.Background(), SpawnRequest{
		Role:    "scout",
		Workdir: workDir,
		Prompt:  "Read note.txt and summarize it.",
	})
	if err != nil {
		t.Fatalf("RunSync() error = %v", err)
	}
	if snap.State != StateCompleted || snap.ExitState != "proven" {
		t.Fatalf("unexpected scout snapshot: %+v", snap)
	}
	if snap.FinalReply != "demo scout read note.txt" {
		t.Fatalf("FinalReply = %q", snap.FinalReply)
	}
	if snap.Turns != 2 || snap.LastTool != "read" {
		t.Fatalf("unexpected turns=%d last_tool=%q", snap.Turns, snap.LastTool)
	}
	if snap.Sandbox.Confinement != "os.Root" || !snap.Sandbox.Readonly {
		t.Fatalf("unexpected sandbox diag: %+v", snap.Sandbox)
	}
}
