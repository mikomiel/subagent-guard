package config

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestShippedExamplesAreValid(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "examples")

	cfg, err := LoadFile(filepath.Join(root, "subagent-guard.json"))
	if err != nil {
		t.Fatalf("LoadFile(examples/subagent-guard.json) = %v", err)
	}
	if len(cfg.Roles) != 2 {
		t.Fatalf("expected 2 example roles, got %d", len(cfg.Roles))
	}
	if scout, ok := cfg.Roles["scout"]; !ok || !scout.Readonly || scout.Backend != "pi" {
		t.Fatalf("unexpected scout example role: %+v", scout)
	}
	if impl, ok := cfg.Roles["implementer"]; !ok || impl.Readonly || impl.Backend != "pi" {
		t.Fatalf("unexpected implementer example role: %+v", impl)
	}

	hook := filepath.Join(root, "hooks", "pre-start.sh")
	info, err := os.Stat(hook)
	if err != nil {
		t.Fatalf("stat example hook: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("example hook is not executable: %v", info.Mode())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "sh", "-n", hook).CombinedOutput(); err != nil {
		t.Fatalf("example hook failed shell syntax check: %v (%s)", err, out)
	}

	raw, err := os.ReadFile(filepath.Join(root, "mcp-client.json"))
	if err != nil {
		t.Fatalf("read mcp-client.json: %v", err)
	}
	var client struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &client); err != nil {
		t.Fatalf("parse mcp-client.json: %v", err)
	}
	entry, ok := client.MCPServers["subagent-guard"]
	if !ok || entry.Command != "subagent-guard" || len(entry.Args) == 0 || entry.Args[0] != "mcp" {
		t.Fatalf("unexpected mcp-client.json entry: %+v", entry)
	}

	for _, name := range []string{"worker.sh", "run.sh"} {
		if _, err := os.Stat(filepath.Join(root, "demo", name)); err != nil {
			t.Fatalf("stat demo %s: %v", name, err)
		}
	}
}
